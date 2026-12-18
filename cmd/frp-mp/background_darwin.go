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

type launchAgent struct {
	config string
	domain string
	label  string
}

func newLaunchAgent(config string) (launchAgent, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(config))
	if err != nil {
		return launchAgent{}, err
	}
	config = filepath.Join(dir, filepath.Base(config))
	id := sha256.Sum256([]byte(config))
	return launchAgent{
		config: config,
		domain: fmt.Sprintf("gui/%d", os.Geteuid()),
		label:  fmt.Sprintf("org.frpmultipath.proxy.%x", id[:16]),
	}, nil
}

func platformCommand(ctx context.Context, command, file string) error {
	switch command {
	case "launchd-worker":
		return runWorker(ctx, file, workerOptions{background: true})
	case "start", "stop":
	default:
		return errors.New("commands: run, start, stop, status, check, migrate, version")
	}

	a, err := newLaunchAgent(file)
	if err != nil {
		return err
	}
	// Serialize job changes separately from the lock held by a running worker.
	unlock, err := exclusiveLock(filepath.Join(filepath.Dir(a.config), ".frpc-control.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if command == "stop" {
		if !a.loaded(ctx) {
			return ctx.Err()
		}
		return a.stop(ctx)
	}

	targets, err := a.start(ctx)
	if err != nil {
		return err
	}
	for _, target := range targets {
		reportTarget(target)
	}
	return nil
}

func (a launchAgent) service() string { return a.domain + "/" + a.label }

func (a launchAgent) loaded(ctx context.Context) bool {
	return exec.CommandContext(ctx, "/bin/launchctl", "print", a.service()).Run() == nil
}

func (a launchAgent) stop(ctx context.Context) error {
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

func (a launchAgent) waitReady(ctx context.Context, limit time.Duration) ([]targetConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	retry := time.NewTicker(40 * time.Millisecond)
	defer retry.Stop()
	for {
		var status struct {
			Background bool
			Error      string
			Targets    []targetConfig
		}
		req, finish := context.WithTimeout(ctx, 200*time.Millisecond)
		err := readStatus(req, a.config, &status)
		finish()
		if err == nil && (len(status.Targets) != 0 || status.Error != "") {
			if !status.Background {
				return nil, errAlreadyRunning
			}
			if status.Error != "" {
				return nil, errors.New(status.Error)
			}
			return status.Targets, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-retry.C:
		}
	}
}

func (a launchAgent) load(ctx context.Context) error {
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
	for _, value := range []string{exe, "launchd-worker", "-c", a.config} {
		writeString(value)
	}
	plist.WriteString("</array><key>RunAtLoad</key><true/></dict></plist>")

	job, err := os.CreateTemp(filepath.Dir(a.config), ".frpc-*.plist")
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

func (a launchAgent) start(ctx context.Context) ([]targetConfig, error) {
	loaded := a.loaded(ctx)
	if loaded {
		targets, err := a.waitReady(ctx, time.Second)
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return targets, err
		}
	}
	// Never replace an active worker, even if a stale launchd job remains.
	unlock, err := workerLock(a.config)
	if err != nil {
		return nil, err
	}
	unlock()
	if loaded {
		if err := a.stop(ctx); err != nil {
			return nil, err
		}
	}
	err = a.load(ctx)
	if err == nil {
		var targets []targetConfig
		targets, err = a.waitReady(ctx, 6*time.Second)
		if err == nil {
			return targets, nil
		}
	}
	// Only roll back a new job if the proxy itself failed to start.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if a.loaded(cleanup) {
		err = errors.Join(err, a.stop(cleanup))
	}
	return nil, fmt.Errorf("后台转发未就绪：%w", err)
}
