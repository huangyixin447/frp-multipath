package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatusWithLongProfilePath(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, strings.Repeat("a", 90))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "frpc-access.toml")
	statusPath, err := statusSocket(profile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(statusPath, "/tmp/frp-multipath-") {
		t.Fatalf("expected a short socket path, got %q", statusPath)
	}
	alias := filepath.Join(root, strings.Repeat("b", 90))
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	aliasProfile := filepath.Join(alias, filepath.Base(profile))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stop, err := serveStatus(ctx, profile, func(w io.Writer) { _, _ = io.WriteString(w, `{"ready":true}`) })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var status struct{ Ready bool }
	if err := readStatus(ctx, aliasProfile, &status); err != nil {
		t.Fatal(err)
	}
	if !status.Ready {
		t.Fatal("worker status did not arrive via the shortened socket")
	}
	if err := readStatus(ctx, filepath.Join(dir, "other.toml"), &status); err == nil {
		t.Fatal("status leaked across profiles in the same directory")
	}
}
