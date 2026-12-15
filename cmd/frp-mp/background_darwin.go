//go:build darwin

package main

import (
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type rdpAgent struct {
	config string
	domain string
	label  string
}

func newRDPAgent(config string) (rdpAgent, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(config))
	if err != nil {
		return rdpAgent{}, err
	}
	config = filepath.Join(dir, filepath.Base(config))
	id := sha256.Sum256([]byte(config))
	return rdpAgent{
		config: config,
		domain: fmt.Sprintf("gui/%d", os.Geteuid()),
		label:  fmt.Sprintf("org.frpmultipath.rdp.%x", id[:16]),
	}, nil
}

func (a rdpAgent) service() string { return a.domain + "/" + a.label }

func (a rdpAgent) lock() (func(), error) {
	return exclusiveLock(filepath.Join(filepath.Dir(a.config), ".frpc-rdp-control.lock"))
}

func (a rdpAgent) rdpFile() string {
	return filepath.Join(filepath.Dir(a.config), "."+a.label+".rdp")
}

func (a rdpAgent) loaded(ctx context.Context) bool {
	return exec.CommandContext(ctx, "/bin/launchctl", "print", a.service()).Run() == nil
}

func (a rdpAgent) stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/bin/launchctl", "bootout", a.service()).CombinedOutput()
	if err != nil {
		return fmt.Errorf("无法停止后台转发：%w (%s)", err, strings.TrimSpace(string(output)))
	}

	// bootout can return while launchd is still tearing down the job.
	retry := time.NewTicker(40 * time.Millisecond)
	defer retry.Stop()
	for ctx.Err() == nil {
		if !a.loaded(ctx) {
			unlock, err := workerLock(a.config)
			switch {
			case err == nil:
				unlock()
				return ctx.Err()
			case !errors.Is(err, errAlreadyRunning):
				return err
			}
		}
		select {
		case <-ctx.Done():
		case <-retry.C:
		}
	}
	return fmt.Errorf("等待后台转发退出：%w", ctx.Err())
}

func (a rdpAgent) removeRDPFile() error {
	err := os.Remove(a.rdpFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func stopRDP(ctx context.Context, config string) error {
	agent, err := newRDPAgent(config)
	if err != nil {
		return err
	}
	unlock, err := agent.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if agent.loaded(ctx) {
		if err := agent.stop(ctx); err != nil {
			return err
		}
		fmt.Println("后台转发已停止。")
	} else {
		if err := ctx.Err(); err != nil {
			return err
		}
		fmt.Println("该配置没有后台转发进程。")
	}
	return agent.removeRDPFile()
}

func runRDPWorker(ctx context.Context, config, target string) error {
	if target == "" {
		return errors.New("后台转发需要指定 Windows RDP 访问目标")
	}
	return runWorkerWithOptions(ctx, config, workerOptions{onlyTarget: target, rdpBackground: true}, nil)
}

func (a rdpAgent) waitForTarget(ctx context.Context, target string, limit time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	retry := time.NewTicker(40 * time.Millisecond)
	defer retry.Stop()
	for {
		var status struct {
			BackgroundConfig string
			Error            string
			Targets          []targetConfig
		}
		req, finish := context.WithTimeout(ctx, 200*time.Millisecond)
		err := readStatus(req, a.config, &status)
		finish()
		if err == nil {
			if status.BackgroundConfig == a.config {
				if status.Error != "" {
					return "", errors.New(status.Error)
				}
				for _, active := range status.Targets {
					if active.Name == target && active.Role == "ingress" && active.Mode == "" {
						return active.Local, nil
					}
				}
				if len(status.Targets) > 0 {
					return "", fmt.Errorf("该配置已为目标 %q 后台转发，请先执行 stop 再切换目标", status.Targets[0].Name)
				}
			} else if len(status.Targets) > 0 || status.Error != "" {
				return "", errAlreadyRunning
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-retry.C:
		}
	}
}

func (a rdpAgent) load(ctx context.Context, target string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var plist strings.Builder
	plist.WriteString(xml.Header + `<plist version="1.0"><dict><key>Label</key>`)
	writeString := func(value string) {
		plist.WriteString("<string>")
		_ = xml.EscapeText(&plist, []byte(value))
		plist.WriteString("</string>")
	}
	writeString(a.label)
	plist.WriteString("<key>ProgramArguments</key><array>")
	for _, value := range []string{exe, "rdp-worker", "-c", a.config, "-target", target} {
		writeString(value)
	}
	plist.WriteString("</array><key>RunAtLoad</key><true/></dict></plist>")

	job, err := os.CreateTemp(filepath.Dir(a.config), ".frpc-rdp-*.plist")
	if err != nil {
		return err
	}
	defer os.Remove(job.Name())
	_, writeErr := job.WriteString(plist.String())
	if err := errors.Join(writeErr, job.Close()); err != nil {
		return err
	}
	output, err := exec.CommandContext(ctx, "/bin/launchctl", "bootstrap", a.domain, job.Name()).CombinedOutput()
	if err != nil {
		return fmt.Errorf("无法启动用户后台转发：%w (%s)", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func connectBackgroundRDP(ctx context.Context, config, target string, open func(context.Context, string) error) error {
	agent, err := newRDPAgent(config)
	if err != nil {
		return err
	}
	unlock, err := agent.lock()
	if err != nil {
		return err
	}
	defer unlock()

	address, started, err := agent.start(ctx, target)
	if err != nil {
		return err
	}
	if err := agent.openRDP(ctx, address, open); err != nil {
		if started {
			err = agent.rollback(ctx, err)
		}
		return err
	}
	fmt.Printf("Windows App 已打开 %s。转发在后台运行，可用 stop 停止。\n", address)
	return nil
}

func (a rdpAgent) start(ctx context.Context, target string) (address string, started bool, err error) {
	loaded := a.loaded(ctx)
	if loaded {
		address, err = a.waitForTarget(ctx, target, time.Second)
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return address, false, err
		}
	}
	// A foreground worker shares the status socket and local listener.
	unlock, err := workerLock(a.config)
	if err != nil {
		if errors.Is(err, errAlreadyRunning) {
			return "", false, fmt.Errorf("%w，请先结束该进程再启动后台转发", err)
		}
		return "", false, err
	}
	unlock()
	if loaded {
		if err := a.stop(ctx); err != nil {
			return "", false, err
		}
	}
	if err := a.load(ctx, target); err != nil {
		return "", false, a.rollback(ctx, err)
	}
	address, err = a.waitForTarget(ctx, target, 6*time.Second)
	if err != nil {
		err = a.rollback(ctx, fmt.Errorf("后台转发未就绪：%w", err))
	}
	return address, true, err
}

func (a rdpAgent) rollback(ctx context.Context, cause error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if a.loaded(cleanup) {
		if err := a.stop(cleanup); err != nil {
			return errors.Join(cause, err)
		}
	}
	return errors.Join(cause, a.removeRDPFile())
}

func (a rdpAgent) openRDP(ctx context.Context, address string, open func(context.Context, string) error) error {
	file, err := os.CreateTemp(filepath.Dir(a.config), ".frpc-rdp-*.rdp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := fmt.Fprintf(file, "full address:s:%s\r\n", address)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	// Launch Services can read the file after its caller has returned.
	if err := os.Rename(file.Name(), a.rdpFile()); err != nil {
		return err
	}
	if err := open(ctx, a.rdpFile()); err != nil {
		return fmt.Errorf("无法启动 Windows App（%s）：%w", address, err)
	}
	return nil
}
