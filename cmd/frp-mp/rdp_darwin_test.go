package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "rdp-worker" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestRDPFileSurvivesOpener(t *testing.T) {
	agent, err := newRDPAgent(filepath.Join(t.TempDir(), "access.toml"))
	if err != nil {
		t.Fatal(err)
	}
	const addr = "[::1]:16389"
	err = agent.openRDP(context.Background(), addr, func(_ context.Context, path string) error {
		if path != agent.rdpFile() {
			return fmt.Errorf("unexpected RDP path %q", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(agent.rdpFile())
	if err != nil || string(data) != "full address:s:"+addr+"\r\n" {
		t.Fatalf("RDP file after opener returned: %q, %v", data, err)
	}
}

func TestRDPBackgroundLifecycle(t *testing.T) {
	if os.Getenv("FRP_TEST_LAUNCHD") != "1" {
		t.Skip("set FRP_TEST_LAUNCHD=1 to test a launchd job in the macOS login session")
	}
	dir := t.TempDir()
	dir = filepath.Join(dir, "profile with spaces & apostrophe's")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "access.toml")
	data := fmt.Sprintf("[[relays]]\nendpoint = \"127.0.0.1:46500\"\n[[targets]]\nname = \"desktop\"\nrole = \"ingress\"\nlocal = %q\ncredential = %q\n", address, testHexCredential(t))
	if err := os.WriteFile(profile, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := stopRDP(ctx, profile); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	agent, err := newRDPAgent(profile)
	if err != nil {
		t.Fatal(err)
	}
	openFailed := errors.New("Windows App launch failed")
	failedOpener := func(context.Context, string) error { return openFailed }
	if err := connectBackgroundRDP(ctx, profile, "desktop", failedOpener); !errors.Is(err, openFailed) {
		t.Fatalf("unexpected opener failure: %v", err)
	}
	if agent.loaded(ctx) {
		t.Fatal("failed first connect left its launchd job registered")
	}
	if _, err := os.Stat(agent.rdpFile()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed first connect left its .rdp file: %v", err)
	}

	opener := func(_ context.Context, file string) error {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if string(data) != "full address:s:"+address+"\r\n" {
			return fmt.Errorf("unexpected RDP profile %q", data)
		}
		ln, err := net.Listen("tcp4", address)
		if err == nil {
			ln.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("TCP listener was not bound: %v", err)
		}
		pc, err := net.ListenPacket("udp4", address)
		if err == nil {
			pc.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("UDP listener was not bound: %v", err)
		}
		return nil
	}

	caller, closeCaller := context.WithCancel(ctx)
	err = connectBackgroundRDP(caller, profile, "desktop", opener)
	closeCaller()
	if err != nil {
		t.Fatal(err)
	}
	workerPID := func() int {
		t.Helper()
		var status struct {
			PID int
		}
		if err := readStatus(ctx, profile, &status); err != nil {
			t.Fatal(err)
		}
		if status.PID == 0 || status.PID == os.Getpid() {
			t.Fatalf("invalid background PID %d", status.PID)
		}
		return status.PID
	}
	pid := workerPID()
	if err := connectBackgroundRDP(ctx, profile, "desktop", opener); err != nil {
		t.Fatal(err)
	}
	if got := workerPID(); got != pid {
		t.Fatalf("connect restarted the worker: PID %d -> %d", pid, got)
	}
	if err := connectBackgroundRDP(ctx, profile, "desktop", failedOpener); !errors.Is(err, openFailed) {
		t.Fatalf("unexpected failure on reuse: %v", err)
	}
	if got := workerPID(); got != pid {
		t.Fatalf("opener failure affected the existing worker: PID %d -> %d", pid, got)
	}
	if err := connectBackgroundRDP(ctx, profile, "other", opener); err == nil || !strings.Contains(err.Error(), "desktop") {
		t.Fatalf("unexpected target conflict result: %v", err)
	}
	if err := stopRDP(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if agent.loaded(ctx) {
		t.Fatal("stop left the launchd job registered")
	}
	if _, err := os.Stat(agent.rdpFile()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary profile survived shutdown: %v", err)
	}
	ln, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatalf("TCP port remained occupied after stop: %v", err)
	}
	defer ln.Close()
	pc, err := net.ListenPacket("udp4", address)
	if err != nil {
		t.Fatalf("UDP port remained occupied after stop: %v", err)
	}
	defer pc.Close()
}
