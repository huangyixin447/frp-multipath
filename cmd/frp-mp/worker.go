package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/fatedier/frp/pkg/multipath"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

type liveTarget struct {
	config targetConfig
	ep     *endpoint
	paths  *multipath.Client
}

func resolvePath(config, file string) string {
	if file == "" || filepath.IsAbs(file) {
		return file
	}
	return filepath.Join(filepath.Dir(config), file)
}
func prepareConfig(ctx context.Context, file string, c releaseConfig) ([]liveTarget, error) {
	c, err := resolveLayout(c, executableRole())
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []liveTarget
	for _, t := range c.Targets {
		cc := multipath.ClientConfig{Relays: c.Relays, CAFile: resolvePath(file, c.CAFile), CertFile: resolvePath(file, t.CertFile), KeyFile: resolvePath(file, t.KeyFile), Target: t.Name, Role: t.Role, Credential: t.Credential, CAPEM: c.CAPEM}
		if t.Credential == "" {
			cert, err := tls.LoadX509KeyPair(cc.CertFile, cc.KeyFile)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", t.Name, err)
			}
			identity, err := x509.ParseCertificate(cert.Certificate[0])
			if err != nil || len(identity.DNSNames) != 1 || seen[identity.DNSNames[0]] {
				return nil, fmt.Errorf("%s: 每个目标必须使用独立的单一 DNS 身份证书", t.Name)
			}
			seen[identity.DNSNames[0]] = true
		}
		ep := newEndpoint(ctx, t.Role == "backend", t.Local)
		cc.ConcurrentAccess = !ep.backend
		cc.OnSuperseded = ep.onSuperseded
		client, err := multipath.NewPathClient(cc, ep.receiveFrom)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.Name, err)
		}
		attachPaths(ep, client)
		if !ep.backend {
			ep.demand.set = client.SetDemand
			ep.demand.rearm = client.RearmAccess
			ep.demand.taken = client.Superseded
		}
		out = append(out, liveTarget{t, ep, client})
	}
	return out, nil
}

func attachPaths(ep *endpoint, client *multipath.Client) {
	ep.branches = make(map[string]*[2]branchCounts)
	for _, p := range client.Stats() {
		ep.branches[p.Name] = new([2]branchCounts)
	}
	ep.send = client.Broadcast
	ep.ready = func() bool { return len(client.Ready()) > 0 }
}

type generation struct {
	targets []liveTarget
	cancel  context.CancelFunc
}

func (g *generation) start(ctx context.Context) error {
	for _, t := range g.targets {
		if t.ep.backend {
			continue
		}
		if err := t.ep.listen(t.config.Local, rdp); err != nil {
			return err
		}
		if t.config.ProbeLocal != "" {
			if err := t.ep.listen(t.config.ProbeLocal, echo); err != nil {
				return err
			}
		}
	}
	for _, t := range g.targets {
		if t.ep.backend {
			t.paths.StartPublisher(ctx, func(run context.Context, client *multipath.Client) func([]byte, bool, string) {
				ep := newEndpoint(run, true, t.config.Local)
				attachPaths(ep, client)
				go func() {
					tick := time.NewTicker(time.Second)
					defer tick.Stop()
					for {
						select {
						case <-run.Done():
							return
						case now := <-tick.C:
							ep.prune(now)
						}
					}
				}()
				return ep.receiveFrom
			})
		} else {
			t.paths.StartOnDemand(ctx)
		}
	}
	return nil
}
func workerLock(file string) (func(), error) {
	return exclusiveLock(filepath.Join(filepath.Dir(file), "multipath-worker.lock"))
}

type workerOptions struct {
	reportStartup bool
	background    bool
}

func runWorker(ctx context.Context, file string, opts workerOptions) error {
	unlock, err := workerLock(file)
	if err != nil {
		return err
	}
	defer unlock()
	return serveWorkerWithOptions(ctx, file, opts)
}
func serveWorker(ctx context.Context, file string) error {
	return serveWorkerWithOptions(ctx, file, workerOptions{})
}

func serveWorkerWithOptions(ctx context.Context, file string, opts workerOptions) error {
	var status atomic.Pointer[workerStatus]
	closeStatus, err := serveStatus(ctx, file, func(w io.Writer) { status.Load().write(w) })
	if err != nil {
		return fmt.Errorf("status listener: %w", err)
	}
	defer closeStatus()
	for _, name := range []string{"multipath-status.json", "multipath-status.json.tmp"} {
		_ = os.Remove(filepath.Join(filepath.Dir(file), name))
	}
	var current *generation
	var applied [32]byte
	var failed [32]byte
	var activationErr error
	var lastGood releaseConfig
	var logs workerLog
	defer logs.close()
	defer func() {
		if current != nil {
			current.cancel()
		}
	}()
	start := func(c releaseConfig) (*generation, error) {
		run, cancel := context.WithCancel(ctx)
		targets, err := prepareConfig(run, file, c)
		if err != nil {
			cancel()
			return nil, err
		}
		gen := &generation{targets, cancel}
		// Closing a listener after cancellation is asynchronous. Allow time for
		// our previous generation to relinquish just these local addresses.
		if err = gen.start(run); err != nil {
			cancel()
			return nil, err
		}
		return gen, nil
	}
	update := func() {
		c, data, err := readPanelConfig(file)
		sum := sha256.Sum256(data)
		defer func() { logs.report(current, err) }()
		if err == nil && current != nil && sum == failed && activationErr != nil {
			err = activationErr
		} else if err == nil && (current == nil || sum != applied) {
			// Verify the replacement credentials and layout before releasing
			// any active connection belonging to the current configuration.
			if _, err = prepareConfig(ctx, file, c); err == nil {
				err = logs.use(resolvePath(file, c.Log.To))
			}
			if err == nil {
				if current != nil {
					current.cancel()
					current = nil
				}
				for i := 0; i < 6; i++ {
					current, err = start(c)
					if err == nil {
						break
					}
					if ctx.Err() != nil {
						return
					}
					time.Sleep(60 * time.Millisecond)
				}
				if err == nil {
					applied = sum
					lastGood = c
					activationErr = nil
					if logs.logger != nil {
						logs.logger.Info("configuration active", "targets", len(c.Targets), "relays", len(c.Relays))
					}
				} else if len(lastGood.Targets) > 0 {
					var fallback error
					current, fallback = start(lastGood)
					if logErr := logs.use(resolvePath(file, lastGood.Log.To)); logErr != nil {
						fallback = errors.Join(fallback, logErr)
					}
					failed, activationErr = sum, err
					if fallback != nil {
						err = errors.Join(err, fallback)
					}
				}
			}
		} else if err == nil && sum == applied {
			activationErr = nil
		}
		if current != nil {
			now := time.Now()
			for _, t := range current.targets {
				t.ep.prune(now)
			}
		}
		if previous := status.Load(); previous == nil || previous.generation != current || previous.err != nil || err != nil {
			status.Store(&workerStatus{generation: current, err: err, background: opts.background})
		}
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		update()
		if opts.reportStartup && ctx.Err() == nil {
			if err := status.Load().err; err != nil {
				return err
			}
			for _, t := range current.targets {
				reportTarget(t.config)
			}
			opts.reportStartup = false
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
