//go:build !darwin

package main

import (
	"context"
	"errors"
)

func platformCommand(context.Context, string, string) error {
	return errors.New("commands: run, service, tray, settings, status, check, migrate, version")
}
