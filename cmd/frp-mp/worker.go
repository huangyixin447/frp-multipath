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
	screen *screenPortPool
}

type workerOptions struct {
	onlyTarget    string
	utunFD        int
	rdpBackground bool
}

func resolvePath(config, file string) string {
	if file == "" || filepath.IsAbs(file) {
		return file
	}
	return filepath.Join(filepath.Dir(config), file)
}
func prepareConfig(ctx context.Context, file string, c releaseConfig) ([]liveTarget, error) {
	return prepareConfigWithOptions(ctx, file, c, workerOptions{})
}

func prepareConfigWithOptions(ctx context.Context, file string, c releaseConfig, opts workerOptions) ([]liveTarget, error) {
	c, err := resolveLayout(c, executableRole())
	if err != nil {
		return nil, err
	}
	if opts.onlyTarget != "" {
		var filtered []targetConfig
		for _, t := range c.Targets {
			if t.Name == opts.onlyTarget {
				filtered = append(filtered, t)
			}
		}
		if len(filtered) == 0 {
			return nil, fmt.Errorf("未找到目标 %q", opts.onlyTarget)
		}
		c.Targets = filtered
	}
	seen := map[string]bool{}
	var out []liveTarget
	for _, t := range c.Targets {
		if opts.rdpBackground && (t.Role != "ingress" || t.Mode != "") {
			return nil, fmt.Errorf("%s: 后台转发仅用于 Windows RDP 访问目标", t.Name)
		}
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
		var screenPool *screenPortPool
		if t.Role == "backend" && t.Mode == modeMacScreen {
			screenPool, err = newScreenPortPool(t, c.Relays)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", t.Name, err)
			}
			ep.screen = screenPool
		}
		cc.ConcurrentAccess = !ep.backend
		cc.OnSuperseded = ep.onSuperseded
		if !ep.backend && t.Mode == modeMacScreen {
			cc.OnDemandStart = ep.resetPinnedUDPReceive
		}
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
		out = append(out, liveTarget{t, ep, client, screenPool})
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
	failed  chan error
}

func (g *generation) start(ctx context.Context) error {
	return g.startWithOptions(ctx, workerOptions{})
}

func (g *generation) startWithOptions(ctx context.Context, opts workerOptions) error {
	for _, t := range g.targets {
		if t.ep.backend {
			continue
		}
		if t.config.Mode == modeMacScreen {
			cleanup, failed, err := startMacScreenIngress(ctx, t.ep, t.config, opts.utunFD)
			if err != nil {
				return err
			}
			context.AfterFunc(ctx, cleanup)
			if g.failed == nil {
				g.failed = make(chan error, 1)
			}
			go func() {
				select {
				case err := <-failed:
					if ctx.Err() == nil && err != nil {
						select {
						case g.failed <- err:
						default:
						}
						if g.cancel != nil {
							g.cancel()
						}
					}
				case <-ctx.Done():
				}
			}()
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
			screenPool := t.screen
			t.paths.StartPublisher(ctx, func(run context.Context, client *multipath.Client) func([]byte, bool, string) {
				ep := newEndpoint(run, true, t.config.Local)
				ep.screen = screenPool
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
func runWorker(ctx context.Context, file string, onReady func(*generation) error) error {
	return runWorkerWithOptions(ctx, file, workerOptions{}, onReady)
}

func runWorkerWithOptions(ctx context.Context, file string, opts workerOptions, onReady func(*generation) error) error {
	unlock, err := workerLock(file)
	if err != nil {
		return err
	}
	defer unlock()
	return serveWorkerWithOptions(ctx, file, opts, onReady)
}

func serveWorker(ctx context.Context, file string, onReady func(*generation) error) error {
	return serveWorkerWithOptions(ctx, file, workerOptions{}, onReady)
}

func serveWorkerWithOptions(ctx context.Context, file string, opts workerOptions, onReady func(*generation) error) error {
	var status atomic.Pointer[workerStatus]
	var backgroundConfig string
	if opts.rdpBackground {
		backgroundConfig = file
	}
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
		targets, err := prepareConfigWithOptions(run, file, c, opts)
		if err != nil {
			cancel()
			return nil, err
		}
		gen := &generation{targets: targets, cancel: cancel}
		// Closing a listener after cancellation is asynchronous. Allow time for
		// our previous generation to relinquish just these local addresses.
		if err = gen.startWithOptions(run, opts); err != nil {
			cancel()
			return nil, err
		}
		return gen, nil
	}
	update := func() {
		if current != nil && opts.utunFD > 0 {
			now := time.Now()
			for _, t := range current.targets {
				t.ep.prune(now)
			}
			return
		}
		c, data, err := readPanelConfig(file)
		sum := sha256.Sum256(data)
		defer func() { logs.report(current, err) }()
		if err == nil && current != nil && sum == failed && activationErr != nil {
			err = activationErr
		} else if err == nil && (current == nil || sum != applied) {
			// Verify the replacement credentials and layout before releasing
			// any active connection belonging to the current configuration.
			if _, err = prepareConfigWithOptions(ctx, file, c, opts); err == nil {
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
			status.Store(&workerStatus{generation: current, err: err, backgroundConfig: backgroundConfig})
		}
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		update()
		if onReady != nil {
			if ctx.Err() != nil {
				return nil
			}
			if err := status.Load().err; err != nil {
				return err
			}
			if err := onReady(current); err != nil {
				return err
			}
			onReady = nil
		}
		var failedCh <-chan error
		if current != nil {
			failedCh = current.failed
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-failedCh:
			return err
		case <-ticker.C:
		}
	}
}
