package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"time"
)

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
	return connectBackgroundRDP(ctx, config, selected.Name, openWindowsApp)
}

func connectMacScreen(ctx context.Context, config string, cfg releaseConfig, selected targetConfig, utunFD int) error {
	miniIP, port, err := parseIPv4HostPort(selected.Local)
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
		address := netip.AddrPortFrom(miniIP, uint16(port))
		fmt.Printf("请在原生「屏幕共享」连接 %s，选择「高性能」。保持此窗口打开，按 Control+C 退出。\n", address)
		openScreenSharing(ctx, address)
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
