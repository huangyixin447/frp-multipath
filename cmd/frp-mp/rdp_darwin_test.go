package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRDPAddress(t *testing.T) {
	g := &generation{targets: []liveTarget{
		{config: targetConfig{Name: "alpha", Role: "ingress", Local: "127.0.0.1:16388"}},
		{config: targetConfig{Name: "bravo", Role: "ingress", Local: "[::1]:16389"}},
		{config: targetConfig{Name: "publisher", Role: "backend", Local: "127.0.0.1:3389"}},
	}}
	got, err := rdpAddress(g, "bravo")
	if err != nil || got != "[::1]:16389" {
		t.Fatalf("bravo = %q, %v", got, err)
	}
	for _, target := range []string{"", "unknown", "publisher"} {
		if _, err := rdpAddress(g, target); err == nil {
			t.Errorf("expected target %q to be rejected", target)
		}
	}
}

func TestRunRDPBindsBeforeOpening(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "frp-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "access.toml")
	var key [32]byte
	rand.Read(key[:])
	data := fmt.Sprintf("[[relays]]\nendpoint = \"127.0.0.1:46500\"\n[[targets]]\nname = \"desktop\"\nrole = \"ingress\"\nlocal = %q\ncredential = %q\n", address, hex.EncodeToString(key[:]))
	if err := os.WriteFile(profile, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var rdpFile string
	err = runRDP(ctx, profile, "", func(ctx context.Context, file string) error {
		rdpFile = file
		content, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if string(content) != "full address:s:"+address+"\r\n" {
			return fmt.Errorf("unexpected .rdp file: %q", content)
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
		cancel()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if rdpFile == "" {
		t.Fatal("Windows App opener was not called")
	}
	if _, err := os.Stat(rdpFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary profile survived shutdown: %v", err)
	}
}
