//go:build !darwin

package main

import (
	"context"
	"errors"
)

func runRDPWorker(context.Context, string, string) error {
	return errors.New("background RDP workers are available on macOS")
}

func stopRDP(context.Context, string) error {
	return errors.New("stop is available on macOS")
}
