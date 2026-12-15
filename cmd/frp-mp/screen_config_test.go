package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fatedier/frp/pkg/multipath"
)

func testHexCredential(t *testing.T) string {
	t.Helper()
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

func TestMacScreenConfigDefaultsAndValidation(t *testing.T) {
	key1 := testHexCredential(t)
	key2 := testHexCredential(t)
	relay := []multipath.Relay{{Endpoint: "127.0.0.1:46500"}}

	t.Run("defaults", func(t *testing.T) {
		cfg, err := resolveLayout(releaseConfig{
			Relays: relay,
			Targets: []targetConfig{
				{Name: "mac-in", Role: "ingress", Mode: modeMacScreen, Credential: key1},
				{Name: "mac-out", Role: "backend", Mode: modeMacScreen, Credential: key2},
			},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Targets[0].Local != defaultMacScreenIngress {
			t.Fatalf("ingress default = %q, want %q", cfg.Targets[0].Local, defaultMacScreenIngress)
		}
		if cfg.Targets[1].Local != defaultMacScreenBackend {
			t.Fatalf("backend default = %q, want %q", cfg.Targets[1].Local, defaultMacScreenBackend)
		}
	})

	t.Run("backend-localPort", func(t *testing.T) {
		cfg, err := resolveLayout(releaseConfig{
			Relays: relay,
			Targets: []targetConfig{
				{Name: "mac-out", Role: "backend", Mode: modeMacScreen, LocalPort: 5900, Credential: key1},
			},
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Targets[0].Local != "127.0.0.1:5900" {
			t.Fatalf("local = %q, want 127.0.0.1:5900", cfg.Targets[0].Local)
		}
	})

	badCases := []struct {
		name   string
		target targetConfig
	}{
		{
			name:   "invalid mode",
			target: targetConfig{Name: "bad", Role: "ingress", Mode: "vnc", LocalPort: 16388, Credential: key1},
		},
		{
			name:   "peer on rdp",
			target: targetConfig{Name: "bad", Role: "backend", LocalPort: 3389, Peer: "10.0.0.2", Credential: key1},
		},
		{
			name:   "peer on ingress mac-screen",
			target: targetConfig{Name: "bad", Role: "ingress", Mode: modeMacScreen, Peer: "10.0.0.2", Credential: key1},
		},
		{
			name:   "peer equals local",
			target: targetConfig{Name: "bad", Role: "backend", Mode: modeMacScreen, Local: "127.0.0.1:5900", Peer: "127.0.0.1", Credential: key1},
		},
		{
			name:   "loopback ingress",
			target: targetConfig{Name: "bad", Role: "ingress", Mode: modeMacScreen, Local: "127.0.0.1:5900", Credential: key1},
		},
		{
			name:   "port above 65533",
			target: targetConfig{Name: "bad", Role: "ingress", Mode: modeMacScreen, Local: "10.77.61.1:65534", Credential: key1},
		},
		{
			name:   "probeLocal on mac-screen",
			target: targetConfig{Name: "bad", Role: "ingress", Mode: modeMacScreen, ProbeLocal: "127.0.0.1:16399", Credential: key1},
		},
		{
			name:   "last octet 254",
			target: targetConfig{Name: "bad", Role: "ingress", Mode: modeMacScreen, Local: "10.77.61.254:5900", Credential: key1},
		},
		{
			name:   "last octet 0",
			target: targetConfig{Name: "bad", Role: "ingress", Mode: modeMacScreen, Local: "10.77.61.0:5900", Credential: key1},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := resolveLayout(releaseConfig{Relays: relay, Targets: []targetConfig{tc.target}}, ""); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestMixedTargetsSelectionAndIsolation(t *testing.T) {
	rdpKey := testHexCredential(t)
	macKey := testHexCredential(t)
	cfg := releaseConfig{
		Relays: []multipath.Relay{{Endpoint: "127.0.0.1:46500"}},
		Targets: []targetConfig{
			{Name: "desktop", Role: "ingress", LocalPort: 16388, Credential: rdpKey},
			{Name: "mac-mini", Role: "ingress", Mode: modeMacScreen, Credential: macKey},
		},
	}

	selected, err := prepareConfigWithOptions(context.Background(), filepath.Join(t.TempDir(), "frpc-access.toml"), cfg, workerOptions{onlyTarget: "desktop"})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 1 || selected[0].config.Name != "desktop" || selected[0].config.Mode != "" {
		t.Fatalf("unexpected desktop target selection: %+v", selected)
	}

	selectedMac, err := prepareConfigWithOptions(context.Background(), filepath.Join(t.TempDir(), "frpc-access.toml"), cfg, workerOptions{onlyTarget: "mac-mini"})
	if err != nil {
		t.Fatal(err)
	}
	if len(selectedMac) != 1 || selectedMac[0].config.Name != "mac-mini" || selectedMac[0].config.Mode != modeMacScreen {
		t.Fatalf("unexpected mac-mini target selection: %+v", selectedMac)
	}

	if _, err := prepareConfigWithOptions(context.Background(), filepath.Join(t.TempDir(), "frpc-access.toml"), cfg, workerOptions{onlyTarget: "missing"}); err == nil {
		t.Fatal("expected error for missing onlyTarget")
	}

	if runtime.GOOS == "darwin" {
		testDarwinMixedSelect(t, cfg)
	} else {
		_ = strings.Contains("", "")
	}
}
