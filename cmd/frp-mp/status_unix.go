//go:build linux || darwin

package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

func statusSocket(config string) (string, error) {
	dir := filepath.Dir(config)
	if runtime.GOOS != "darwin" {
		return filepath.Join(dir, "multipath-status.sock"), nil
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	// Two profiles in the same directory share a worker lock, but a status
	// request must never report the other profile's listeners.
	hash := sha256.Sum256([]byte(filepath.Join(canonical, filepath.Base(config))))
	name := fmt.Sprintf("%x.sock", hash[:16])
	path := filepath.Join(canonical, name)
	if len(path) < len(syscall.RawSockaddrUnix{}.Path) {
		return path, nil
	}
	// macOS limits the socket address to 103 bytes.
	shortDir := fmt.Sprintf("/tmp/frp-multipath-%d", os.Geteuid())
	if err := os.Mkdir(shortDir, 0o700); err != nil && !os.IsExist(err) {
		return "", err
	}
	info, err := os.Lstat(shortDir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return "", fmt.Errorf("unsafe status socket directory %q", shortDir)
	}
	return filepath.Join(shortDir, name), nil
}

func listenStatus(config string) (net.Listener, error) {
	path, err := statusSocket(config)
	if err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func dialStatus(ctx context.Context, config string) (net.Conn, error) {
	path, err := statusSocket(config)
	if err != nil {
		return nil, err
	}
	return new(net.Dialer).DialContext(ctx, "unix", path)
}
