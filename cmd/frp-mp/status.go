package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

const statusLimit = 4 << 20

func serveStatus(ctx context.Context, config string, snapshot func(io.Writer)) (func(), error) {
	listener, err := listenStatus(config)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(800 * time.Millisecond))
			snapshot(conn)
			conn.Close()
		}
	}()
	return func() {
		stop()
		listener.Close()
		<-done
	}, nil
}

func readStatus(ctx context.Context, config string, value any) error {
	conn, err := dialStatus(ctx, config)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, ok := ctx.Deadline()
	if ok {
		_ = conn.SetReadDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	return json.NewDecoder(io.LimitReader(conn, statusLimit)).Decode(value)
}

type workerStatus struct {
	generation *generation
	err        error
	background bool
}

func reportTarget(t targetConfig) {
	if t.Role == "ingress" {
		fmt.Printf("%s  TCP/UDP  %s\n", t.Name, t.Local)
	} else {
		fmt.Printf("%s  backend  %s\n", t.Name, t.Local)
	}
}

func (s *workerStatus) write(w io.Writer) {
	status := map[string]any{"at": time.Now().UTC(), "pid": os.Getpid(), "version": releaseVersion, "targets": []any{}}
	if s != nil {
		if s.background {
			status["background"] = true
		}
		if s.err != nil {
			status["error"] = s.err.Error()
		}
		if s.generation != nil {
			entries := make([]any, 0, len(s.generation.targets))
			for _, t := range s.generation.targets {
				entries = append(entries, map[string]any{"name": t.config.Name, "role": t.config.Role, "local": t.config.Local, "phase": t.ep.phase(), "paths": t.paths.Stats(), "traffic": t.ep.snapshot()})
			}
			status["targets"] = entries
		}
	}
	_ = json.NewEncoder(w).Encode(status)
}
