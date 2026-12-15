package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

func connectRDP(ctx context.Context, config, target string) error {
	return runRDP(ctx, config, target, func(ctx context.Context, file string) error {
		cmd := exec.CommandContext(ctx, "/usr/bin/open", "-b", "com.microsoft.rdc.macos", file)
		cmd.Stderr = os.Stderr
		return cmd.Run()
	})
}

func runRDP(ctx context.Context, config, target string, open func(context.Context, string) error) error {
	dir, err := os.MkdirTemp("", "frp-rdp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return runWorker(ctx, config, func(g *generation) error {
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
