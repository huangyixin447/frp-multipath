//go:build !darwin

package main

import (
	"context"
	"errors"
)

func connectRDP(context.Context, string, string) error {
	return errors.New("connect is available on macOS")
}
