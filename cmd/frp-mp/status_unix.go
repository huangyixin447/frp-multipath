//go:build linux || darwin

package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
)

func statusSocket(config string) string {
	return filepath.Join(filepath.Dir(config), "multipath-status.sock")
}

func listenStatus(config string) (net.Listener, error) {
	path := statusSocket(config)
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
	return new(net.Dialer).DialContext(ctx, "unix", statusSocket(config))
}
