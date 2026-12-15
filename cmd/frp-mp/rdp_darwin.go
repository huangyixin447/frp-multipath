package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func rdpAddress(g *generation, target string) (string, error) {
	var address string
	for _, entry := range g.targets {
		t := entry.config
		if t.Role != "ingress" || (target != "" && t.Name != target) {
			continue
		}
		if address != "" {
			return "", errors.New("有多个访问目标，请使用 -target 选择")
		}
		address = t.Local
	}
	if address == "" {
		if target != "" {
			return "", fmt.Errorf("未找到访问目标 %q", target)
		}
		return "", errors.New("配置中没有访问目标")
	}
	return address, nil
}

func selectIngressTarget(cfg releaseConfig, target string) (targetConfig, error) {
	resolved, err := resolveLayout(cfg, executableRole())
	if err != nil {
		return targetConfig{}, err
	}
	var names []string
	var matched []targetConfig
	for _, t := range resolved.Targets {
		if t.Role != "ingress" {
			continue
		}
		names = append(names, t.Name)
		if target == "" || t.Name == target {
			matched = append(matched, t)
		}
	}
	if len(matched) == 0 {
		if target != "" {
			return targetConfig{}, fmt.Errorf("未找到访问目标 %q", target)
		}
		return targetConfig{}, errors.New("配置中没有访问目标")
	}
	if len(matched) > 1 {
		return targetConfig{}, fmt.Errorf("有多个访问目标（%s），请使用 -target 选择", strings.Join(names, ", "))
	}
	return matched[0], nil
}

func connectTarget(ctx context.Context, config, target string, utunFD int) error {
	cfg, _, err := readPanelConfig(config)
	if err != nil {
		return err
	}
	selected, err := selectIngressTarget(cfg, target)
	if err != nil {
		return err
	}
	if selected.Mode == modeMacScreen {
		return connectMacScreen(ctx, config, cfg, selected, utunFD)
	}
	if utunFD > 0 {
		return fmt.Errorf("目标 %q 不是 mac-screen 模式", selected.Name)
	}
	return runRDPWithOptions(ctx, config, selected.Name, workerOptions{onlyTarget: selected.Name}, openWindowsApp)
}

func connectMacScreen(ctx context.Context, config string, cfg releaseConfig, selected targetConfig, utunFD int) error {
	miniIP, _, err := parseIPv4HostPort(selected.Local)
	if err != nil {
		return err
	}
	bookIP, err := screenPeerIP(miniIP)
	if err != nil {
		return err
	}
	if utunFD <= 0 {
		if _, err := prepareConfigWithOptions(ctx, config, cfg, workerOptions{onlyTarget: selected.Name}); err != nil {
			return err
		}
		if isLocalIPv4(miniIP) || isLocalIPv4(bookIP) {
			return fmt.Errorf("屏幕共享专用地址 %s 已被占用，请先退出另一个连接", miniIP)
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		fmt.Printf("创建仅用于 %s 的临时接口，实际转发使用普通用户权限。\n", miniIP)
		fmt.Println("请输入 MacBook 本机管理员密码，输入时终端不会显示字符。")
		cmd := exec.CommandContext(ctx, "/usr/bin/sudo", "--", exe, "screen-utun",
			"-local", miniIP.String(),
			"-peer", bookIP.String(),
			"-config", config,
			"-target", selected.Name,
		)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return cmd.Run()
	}
	opts := workerOptions{onlyTarget: selected.Name, utunFD: utunFD}
	return runWorkerWithOptions(ctx, config, opts, func(g *generation) error {
		if len(g.targets) == 0 {
			return errors.New("未启动 mac-screen 目标")
		}
		t := g.targets[0]
		ready := waitReadyPaths(ctx, t.paths, 3*time.Second)
		if len(ready) > 0 {
			fmt.Printf("已就绪中继分支（%s）：%s\n", selected.Name, strings.Join(ready, ", "))
		} else {
			fmt.Printf("mac-screen 本地接口已就绪（%s），中继仍在连接中。\n", selected.Name)
		}
		fmt.Printf("请在原生「屏幕共享」连接 %s，选择「高性能」。保持此窗口打开，按 Control+C 退出。\n", miniIP)
		openScreenSharing(miniIP)
		return nil
	})
}

func waitReadyPaths(ctx context.Context, client interface{ Ready() []string }, timeout time.Duration) []string {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if ready := client.Ready(); len(ready) > 0 {
			return ready
		}
		select {
		case <-ctx.Done():
			return nil
		case <-deadline.C:
			return nil
		case <-tick.C:
		}
	}
}

func openWindowsApp(ctx context.Context, file string) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/open", "-b", "com.microsoft.rdc.macos", file)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func connectRDP(ctx context.Context, config, target string) error {
	return runRDP(ctx, config, target, openWindowsApp)
}

func runRDP(ctx context.Context, config, target string, open func(context.Context, string) error) error {
	return runRDPWithOptions(ctx, config, target, workerOptions{}, open)
}

func runRDPWithOptions(ctx context.Context, config, target string, opts workerOptions, open func(context.Context, string) error) error {
	dir, err := os.MkdirTemp("", "frp-rdp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return runWorkerWithOptions(ctx, config, opts, func(g *generation) error {
		address, err := rdpAddress(g, target)
		if err != nil {
			return err
		}
		file := filepath.Join(dir, "Connection.rdp")
		if err := os.WriteFile(file, []byte("full address:s:"+address+"\r\n"), 0600); err != nil {
			return err
		}
		if err := open(ctx, file); err != nil {
			return fmt.Errorf("无法启动 Windows App（%s）：%w", address, err)
		}
		fmt.Printf("Windows App 已打开 %s。请保持本窗口，按 Control+C 结束转发。\n", address)
		return nil
	})
}
