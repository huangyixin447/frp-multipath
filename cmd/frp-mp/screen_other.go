//go:build !darwin

package main

import (
	"context"
	"errors"
)

func rejectRootCommand() error { return nil }

func provisionUTUN([]string) error {
	return errors.New("screen-utun is available on macOS")
}

func startMacScreenIngress(context.Context, *endpoint, targetConfig, int) (func(), <-chan error, error) {
	return nil, nil, errors.New("mac-screen ingress is available on macOS")
}

func connectTarget(context.Context, string, string, int) error {
	return errors.New("connect is available on macOS")
}
