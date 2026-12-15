package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// macOS release builds set this with the linker. The default tracks upstream.
var releaseVersion = "2.4.5"

var errAlreadyRunning = errors.New("此目录已有转发进程")

func execute(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	command := "open"
	if runtime.GOOS == "darwin" {
		command = "run"
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	if command == "init" {
		return initProfiles(args)
	}
	if command == "screen-utun" {
		return provisionUTUN(args)
	}
	if err := rejectRootCommand(); err != nil {
		return err
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	file := flags.String("c", adjacentConfig(exe), "configuration file")
	name := flags.String("name", "FRPMultipath", "Windows service name")
	var target, output, logPath *string
	var utunFD *int
	if command == "connect" {
		target = flags.String("target", "", "access target to open in Windows App or Screen Sharing")
		utunFD = flags.Int("utun-fd", 0, "inherited utun descriptor for mac-screen")
	}
	if command == "rdp-worker" {
		target = flags.String("target", "", "Windows RDP access target")
	}
	if command == "migrate" {
		output = flags.String("out", "", "new TOML configuration file")
		logPath = flags.String("log", "", "optional log.to")
	}
	if err = flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments")
	}
	filePath, err := filepath.Abs(*file)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch command {
	case "version":
		fmt.Println(releaseVersion)
		return nil
	case "status":
		req, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var data json.RawMessage
		if err := readStatus(req, filePath, &data); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(data)
	case "migrate":
		if *output == "" || !isTOML(*output) {
			return errors.New("migrate -c config.json -out frpc-multipath.toml")
		}
		cfg, _, err := readPanelConfig(filePath)
		if err != nil {
			return err
		}
		if *logPath != "" {
			cfg.Log.To = *logPath
		}
		if _, err = prepareConfig(ctx, filePath, cfg); err != nil {
			return err
		}
		data, err := marshalPanelConfig(*output, cfg)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(*output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, writeErr := f.Write(data)
		if err = errors.Join(writeErr, f.Close()); err != nil {
			_ = os.Remove(*output)
		}
		return err
	case "check":
		cfg, _, err := readPanelConfig(filePath)
		if err != nil {
			return err
		}
		_, err = prepareConfig(ctx, filePath, cfg)
		return err
	case "run":
		return runWorker(ctx, filePath, nil)
	case "connect":
		return connectTarget(ctx, filePath, *target, *utunFD)
	case "rdp-worker":
		return runRDPWorker(ctx, filePath, *target)
	case "stop":
		return stopRDP(ctx, filePath)
	case "service":
		return runService(*name, filePath)
	case "tray", "settings":
		return runPanel(filePath)
	case "open":
		// Attach to a worker in this directory, or run it for the lifetime of
		// this interactive application when launched as a portable program.
		lock, err := workerLock(filePath)
		if err != nil && !errors.Is(err, errAlreadyRunning) {
			return err
		}
		if lock != nil {
			defer lock()
			workerCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); _ = serveWorker(workerCtx, filePath, nil) }()
			defer func() { cancel(); <-done }()
		}
		return runPanel(filePath)
	default:
		return fmt.Errorf("commands: run, connect/stop (macOS), service, tray, settings, status, check, migrate, version")
	}
}
func main() {
	if err := execute(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if len(os.Args) == 1 {
			showStartError(err)
		}
		os.Exit(1)
	}
}
