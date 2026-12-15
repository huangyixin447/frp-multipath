// Package multipath provides independent relay paths between access and publishing endpoints.
package multipath

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
)

const (
	alpn        = "frp-rdp-multipath/1"
	pathHello   = "MP01"
	pairReady   = "RDY1"
	maxReliable = 65536
	maxDatagram = 1024
)

type Relay struct {
	Name       string `json:"name,omitempty" toml:"name,omitempty"`
	Endpoint   string `json:"endpoint,omitempty" toml:"endpoint,omitempty"`
	UDPAddress string `json:"udpAddress,omitempty" toml:"udpAddress,omitempty"`
	Address    string `json:"address,omitempty" toml:"address,omitempty"`
	TCPAddress string `json:"tcpAddress,omitempty" toml:"tcpAddress,omitempty"`
	ServerName string `json:"serverName,omitempty" toml:"serverName,omitempty"`
}

func (r Relay) Normalize() (Relay, error) {
	switch {
	case r.Endpoint != "":
		if r.Address != "" || r.UDPAddress != "" || r.TCPAddress != "" {
			return Relay{}, errors.New("use endpoint by itself or specify the transport addresses")
		}
		r.Address, r.TCPAddress = r.Endpoint, r.Endpoint
	case r.UDPAddress != "":
		if r.Address != "" {
			return Relay{}, errors.New("specify udpAddress or legacy address, not both")
		}
		r.Address = r.UDPAddress
	}
	r.Endpoint, r.UDPAddress = "", ""
	return r, nil
}

type ClientConfig struct {
	Relays                   []Relay `json:"relays"`
	CAFile                   string  `json:"caFile"`
	CertFile                 string  `json:"certFile"`
	KeyFile                  string  `json:"keyFile"`
	Target, Role, Credential string
	CAPEM                    string
	ConcurrentAccess         bool
	// OnSuperseded is called when a later visit has replaced this access attempt.
	OnSuperseded func()
	// OnDemandStart runs before the paths for a fresh on-demand visit start.
	// All receive callbacks from the previous visit have returned by then.
	OnDemandStart func()
}

func loadTLS(caFile, certFile, keyFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{alpn}}
	if certFile != "" || keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	if caFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	if err := setTrust(cfg, pem); err != nil {
		return nil, err
	}
	return cfg, nil
}

func setTrust(cfg *tls.Config, pem []byte) error {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return errors.New("invalid private CA")
	}
	cfg.RootCAs, cfg.ClientCAs = pool, pool
	return nil
}

func quicConfig() *quic.Config {
	return &quic.Config{EnableDatagrams: true, MaxIncomingStreams: 1, MaxIncomingUniStreams: -1,
		HandshakeIdleTimeout: 6 * time.Second, MaxIdleTimeout: 15 * time.Second, KeepAlivePeriod: 3 * time.Second}
}

func expectMarker(r io.Reader, expected string) error {
	b := make([]byte, len(expected))
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	if string(b) != expected {
		return errors.New("unexpected multipath handshake")
	}
	return nil
}

type pathEvent struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

type PathStats struct {
	Relay            string     `json:"relay"`
	Endpoint         string     `json:"endpoint"`
	Transport        string     `json:"transport"`
	Name             string     `json:"name"`
	Ready            bool       `json:"ready"`
	WaitingForPeer   bool       `json:"waitingForPeer,omitempty"`
	ReliableRx       uint64     `json:"reliableRx"`
	ReliableTx       uint64     `json:"reliableTx"`
	DatagramRx       uint64     `json:"datagramRx"`
	DatagramTx       uint64     `json:"datagramTx"`
	QueueDrops       uint64     `json:"queueDrops"`
	Reconnects       uint64     `json:"reconnects"`
	WriteStalls      uint64     `json:"writeStalls"`
	LastReady        *pathEvent `json:"lastReady,omitempty"`
	LastDisconnect   *pathEvent `json:"lastDisconnect,omitempty"`
	LastDialError    *pathEvent `json:"lastDialError,omitempty"`
	LastReliableRxMS int64      `json:"lastReliableRxUnixMs,omitempty"`
	LastDatagramRxMS int64      `json:"lastDatagramRxUnixMs,omitempty"`
	ReliableQueued   int        `json:"reliableQueued"`
	DatagramQueued   int        `json:"datagramQueued"`
}

type clientPath struct {
	name, protocol                                        string
	relay                                                 Relay
	tlsConfig                                             *tls.Config
	credential                                            *endpointCredential
	active                                                atomic.Pointer[pathQueues]
	remoteEndpoint                                        atomic.Pointer[string]
	streamRx, streamTx, dgramRx, dgramTx, drops, sessions atomic.Uint64
	writeStalls                                           atomic.Uint64
	lastReady, lastDisconnect, lastDialError              atomic.Pointer[pathEvent]
	lastReliableRx, lastDatagramRx                        atomic.Int64
	backend                                               bool
	waiting                                               atomic.Bool
}

type pendingDatagram struct {
	data     []byte
	enqueued time.Time
}
type pathQueues struct {
	reliable  chan []byte
	datagrams chan pendingDatagram
}
type Client struct {
	paths         []*clientPath
	receive       func([]byte, bool, string)
	visit         visitID
	publisher     *publishedVisits
	startOnce     sync.Once
	requested     atomic.Bool
	superseded    atomic.Bool
	onSuperseded  func()
	onDemandStart func()
	demandChange  chan struct{}
}

func NewClient(cfg ClientConfig, receive func([]byte, bool)) (*Client, error) {
	if receive == nil {
		return nil, errors.New("receive callback required")
	}
	return NewPathClient(cfg, func(b []byte, d bool, _ string) { receive(b, d) })
}

func NewPathClient(cfg ClientConfig, receive func([]byte, bool, string)) (*Client, error) {
	if receive == nil || len(cfg.Relays) == 0 {
		return nil, errors.New("relays and receive callback required")
	}
	var credential *endpointCredential
	tcpProtocols := []string{tcpALPN}
	if cfg.Credential != "" {
		if err := ValidateCredential(cfg.Target, cfg.Credential); err != nil {
			return nil, err
		}
		if cfg.Role != "ingress" && cfg.Role != "backend" {
			return nil, errors.New("invalid multipath endpoint role")
		}
		if cfg.CertFile != "" || cfg.KeyFile != "" {
			return nil, errors.New("mixed multipath credentials")
		}
		credential = &endpointCredential{cfg.Target, cfg.Role, cfg.Credential}
		tcpProtocols = []string{keyTCPALPN}
	} else if cfg.CertFile == "" || cfg.KeyFile == "" || cfg.CAFile == "" {
		return nil, errors.New("multipath credential required")
	}
	base, err := loadTLS(cfg.CAFile, cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, err
	}
	if cfg.CAPEM != "" {
		if cfg.CAFile != "" {
			return nil, errors.New("configure either caPem or caFile")
		}
		if err := setTrust(base, []byte(cfg.CAPEM)); err != nil {
			return nil, err
		}
	}
	if credential != nil {
		base.NextProtos = []string{keyALPN}
		if cfg.Role == "ingress" {
			base.NextProtos = []string{visitALPN, keyALPN}
			tcpProtocols = []string{visitTCPALPN, keyTCPALPN}
			if cfg.ConcurrentAccess {
				base.NextProtos = append([]string{concurrentALPN}, base.NextProtos...)
				tcpProtocols = append([]string{concurrentTCPALPN}, tcpProtocols...)
			}
		}
	}
	names := make(map[string]bool)
	addresses := make(map[string]bool)
	c := &Client{
		receive:       receive,
		onSuperseded:  cfg.OnSuperseded,
		onDemandStart: cfg.OnDemandStart,
		demandChange:  make(chan struct{}, 1),
	}
	if credential != nil && cfg.Role == "backend" {
		c.publisher = &publishedVisits{active: make(map[visitID]*publishedVisit)}
	}
	var derivedTrust *x509.CertPool
	for _, r := range cfg.Relays {
		r, err := r.Normalize()
		if err != nil {
			return nil, err
		}
		if r.Name == "" {
			r.Name = r.Address
		}
		host, port, err := net.SplitHostPort(r.Address)
		if err != nil || host == "" || port == "" || r.Name == "" || names[r.Name] || addresses[r.Address] {
			return nil, fmt.Errorf("invalid or duplicate relay %q", r.Name)
		}
		names[r.Name], addresses[r.Address] = true, true
		t := base.Clone()
		t.ServerName = r.ServerName
		if r.ServerName == "" {
			if credential == nil || cfg.CAFile != "" || cfg.CAPEM != "" {
				return nil, fmt.Errorf("serverName is required for relay %q when using certificate configuration", r.Name)
			}
			if derivedTrust == nil {
				derivedTrust, err = credentialTLSRoots(cfg.Target, cfg.Credential)
				if err != nil {
					return nil, err
				}
			}
			t.ServerName = keyName(cfg.Target)
			t.RootCAs = derivedTrust
		}
		c.paths = append(c.paths, &clientPath{relay: r, tlsConfig: t, credential: credential, name: r.Name, protocol: "quic", backend: cfg.Role == "backend"})
		if r.TCPAddress != "" {
			host, port, err := net.SplitHostPort(r.TCPAddress)
			tcpName := r.Name + "/tcp"
			key := "tcp/" + r.TCPAddress
			if err != nil || host == "" || port == "" || addresses[key] || names[tcpName] {
				return nil, fmt.Errorf("invalid duplicate TCP path for %q", r.Name)
			}
			names[tcpName], addresses[key] = true, true
			duplicate := t.Clone()
			duplicate.NextProtos = tcpProtocols
			c.paths = append(c.paths, &clientPath{relay: r, tlsConfig: duplicate, credential: credential, name: tcpName, protocol: "tcp", backend: cfg.Role == "backend"})
		}
	}
	return c, nil
}

func (c *Client) Start(ctx context.Context) {
	c.startOnce.Do(func() { go c.runPaths(ctx) })
}

func (c *Client) runPaths(ctx context.Context) {
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	visit := c.visit
	if visit == (visitID{}) {
		visit = newVisitID()
	}
	var supersede sync.Once
	displaced := func() {
		if run.Err() != nil {
			return
		}
		supersede.Do(func() {
			c.superseded.Store(true)
			cancel()
			if c.onSuperseded != nil {
				c.onSuperseded()
			}
		})
	}
	var workers sync.WaitGroup
	for _, p := range c.paths {
		workers.Go(func() { p.run(run, visit, displaced, func(b []byte, d bool) { c.receive(b, d, p.name) }) })
	}
	workers.Wait()
}

// StartOnDemand starts an idle controller. It runs at most one group of dialers
// at a time, including when a new local flow arrives during shutdown.
func (c *Client) StartOnDemand(ctx context.Context) {
	c.startOnce.Do(func() { go c.runDemand(ctx) })
}
func (c *Client) SetDemand(active bool) {
	if c.requested.Swap(active) == active {
		return
	}
	c.signalDemand()
}

// RearmAccess starts a fresh attempt after displacement. Call it for new
// local sessions only, never for traffic or redials from a displaced session.
func (c *Client) RearmAccess() bool {
	if !c.superseded.CompareAndSwap(true, false) {
		return false
	}
	c.signalDemand()
	return true
}

func (c *Client) Superseded() bool { return c.superseded.Load() }

func (c *Client) signalDemand() {
	select {
	case c.demandChange <- struct{}{}:
	default:
	}
}
func (c *Client) runDemand(ctx context.Context) {
	var cancel context.CancelFunc
	var stopped <-chan struct{}
	for {
		if c.requested.Load() && !c.superseded.Load() {
			if stopped == nil && ctx.Err() == nil {
				run, end := context.WithCancel(ctx)
				cancel = end
				done := make(chan struct{})
				stopped = done
				go func() {
					defer close(done)
					if c.onDemandStart != nil {
						c.onDemandStart()
					}
					c.runPaths(run)
				}()
			}
		} else if cancel != nil {
			cancel()
			cancel = nil
		}
		select {
		case <-ctx.Done():
			if cancel != nil {
				cancel()
			}
			if stopped != nil {
				<-stopped
			}
			return
		case <-c.demandChange:
		case <-stopped:
			cancel = nil
			stopped = nil
		}
	}
}

func (c *Client) Stats() []PathStats {
	stats := c.pathStats()
	if c.publisher == nil {
		return stats
	}
	c.publisher.mu.Lock()
	defer c.publisher.mu.Unlock()
	for _, visit := range c.publisher.active {
		for i, path := range visit.paths.pathStats() {
			if path.Ready && !stats[i].Ready {
				stats[i] = path
			}
		}
	}
	return stats
}

func (c *Client) pathStats() []PathStats {
	stats := make([]PathStats, 0, len(c.paths))
	for _, p := range c.paths {
		endpoint := p.relay.Address
		if p.protocol == "tcp" {
			endpoint = p.relay.TCPAddress
		}
		if remote := p.remoteEndpoint.Load(); remote != nil {
			endpoint = *remote
		}
		q := p.active.Load()
		s := PathStats{Name: p.name, Relay: p.relay.Name, Endpoint: endpoint, Transport: p.protocol, Ready: q != nil, WaitingForPeer: p.waiting.Load(), ReliableRx: p.streamRx.Load(),
			ReliableTx: p.streamTx.Load(), DatagramRx: p.dgramRx.Load(), DatagramTx: p.dgramTx.Load(), QueueDrops: p.drops.Load()}
		s.WriteStalls = p.writeStalls.Load()
		s.LastReady, s.LastDisconnect, s.LastDialError = p.lastReady.Load(), p.lastDisconnect.Load(), p.lastDialError.Load()
		s.LastReliableRxMS, s.LastDatagramRxMS = p.lastReliableRx.Load(), p.lastDatagramRx.Load()
		if q != nil {
			s.ReliableQueued, s.DatagramQueued = len(q.reliable), len(q.datagrams)
		}
		if n := p.sessions.Load(); n > 0 {
			s.Reconnects = n - 1
		}
		stats = append(stats, s)
	}
	return stats
}

func (c *Client) Ready() []string {
	var out []string
	if c.publisher != nil {
		for _, path := range c.Stats() {
			if path.Ready {
				out = append(out, path.Name)
			}
		}
		return out
	}
	for _, p := range c.paths {
		if p.active.Load() != nil {
			out = append(out, p.name)
		}
	}
	return out
}

// Broadcast queues each immutable frame on every ready path independently.
// Reliable frames bypassed on saturation must be retransmitted using endpoint ACK state.
func (c *Client) Broadcast(payload []byte, datagram bool) int {
	if len(payload) == 0 || len(payload) > maxReliable || (datagram && len(payload) > maxDatagram) {
		return 0
	}
	queued := 0
	now := time.Now()
	for _, p := range c.paths {
		q := p.active.Load()
		if q == nil {
			continue
		}
		if datagram {
			select {
			case q.datagrams <- pendingDatagram{payload, now}:
				queued++
			default:
				p.drops.Add(1)
			}
		} else {
			select {
			case q.reliable <- payload:
				queued++
			default:
				p.drops.Add(1)
			}
		}
	}
	return queued
}

func (p *clientPath) run(ctx context.Context, visit visitID, supersede func(), receive func([]byte, bool)) {
	delay := 500 * time.Millisecond
	for ctx.Err() == nil {
		var joined bool
		if p.protocol == "tcp" {
			joined = p.joinTCP(ctx, visit, supersede, receive)
		} else {
			joined = p.join(ctx, visit, supersede, receive)
		}
		if joined {
			delay = 500 * time.Millisecond
		} else {
			delay = min(2*delay, 5*time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (p *clientPath) join(ctx context.Context, visit visitID, supersede func(), receive func([]byte, bool)) bool {
	conn, err := quic.DialAddr(ctx, p.relay.Address, p.tlsConfig, quicConfig())
	failed := func(stage string, err error) bool {
		p.lastDialError.Store(&pathEvent{time.Now().UTC(), stage + ": " + err.Error()})
		return false
	}
	if err != nil {
		return failed("dial", err)
	}
	withVisit := visitProtocol(conn.ConnectionState().TLS.NegotiatedProtocol)
	checkDisplaced := func(err error) {
		var appError *quic.ApplicationError
		if withVisit && (errors.Is(err, errVisitSuperseded) ||
			(errors.As(err, &appError) && appError.Remote && appError.ErrorCode == supersededCode)) {
			supersede()
		}
	}
	stop := context.AfterFunc(ctx, func() { conn.CloseWithError(0, "endpoint stopped") })
	defer stop()
	defer conn.CloseWithError(0, "path closed")
	if !conn.ConnectionState().SupportsDatagrams.Remote {
		return failed("negotiate", errors.New("missing datagram support"))
	}
	stream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return failed("open", err)
	}
	if err = sendPathHello(stream, conn.ConnectionState().TLS, p.credential, visit); err != nil {
		return failed("hello", err)
	}
	remote := conn.RemoteAddr().String()
	p.remoteEndpoint.Store(&remote)
	defer p.remoteEndpoint.Store(nil)
	p.waiting.Store(true)
	err = expectPair(stream)
	p.waiting.Store(false)
	if err != nil {
		checkDisplaced(err)
		return failed("pair", err)
	}
	q := &pathQueues{reliable: make(chan []byte, 128), datagrams: make(chan pendingDatagram, 128)}
	pathCtx, cancel := context.WithCancel(conn.Context())
	defer cancel()
	var workers sync.WaitGroup
	p.sessions.Add(1)
	p.lastReady.Store(&pathEvent{At: time.Now().UTC()})
	p.active.Store(q)

	ended := make(chan error, 4)
	start := func(name string, work func() error) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := work(); err != nil {
				ended <- fmt.Errorf("%s: %w", name, err)
			} else {
				ended <- errors.New(name + " stopped")
			}
		}()
	}
	start("stream tx", func() error { return writeStream(pathCtx, stream, q.reliable, &p.streamTx, &p.writeStalls) })
	start("stream rx", func() error {
		return readStream(stream, func(b []byte) {
			p.streamRx.Add(1)
			p.lastReliableRx.Store(time.Now().UnixMilli())
			receive(b, false)
		})
	})
	start("datagram tx", func() error {
		for {
			select {
			case <-pathCtx.Done():
				return context.Cause(pathCtx)
			case pkt := <-q.datagrams:
				if time.Since(pkt.enqueued) > 200*time.Millisecond {
					p.drops.Add(1)
					continue
				}
				if err := conn.SendDatagram(pkt.data); err != nil {
					var tooLarge *quic.DatagramTooLargeError
					if errors.As(err, &tooLarge) {
						p.drops.Add(1)
						continue
					}
					return err
				}
				p.dgramTx.Add(1)
			}
		}
	})
	start("datagram rx", func() error {
		for {
			b, err := conn.ReceiveDatagram(pathCtx)
			if err != nil {
				return err
			}
			if len(b) > 0 && len(b) <= maxDatagram {
				p.dgramRx.Add(1)
				p.lastDatagramRx.Store(time.Now().UnixMilli())
				receive(b, true)
			}
		}
	})
	reason := <-ended
	checkDisplaced(reason)
	checkDisplaced(context.Cause(conn.Context()))
	p.lastDisconnect.Store(&pathEvent{time.Now().UTC(), reason.Error()})
	p.active.Store(nil)
	cancel()
	conn.CloseWithError(0, "path ended")
	workers.Wait()
	return true
}

func writeStream(ctx context.Context, s *quic.Stream, queue <-chan []byte, count, stalls *atomic.Uint64) error {
	var frame []byte
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case msg := <-queue:
			size := 4 + len(msg)
			if cap(frame) < size {
				frame = make([]byte, size)
			} else {
				frame = frame[:size]
			}
			binary.BigEndian.PutUint32(frame, uint32(len(msg)))
			copy(frame[4:], msg)
			// A flow-control or congestion stall on this stream is independent of
			// the datagram lane. Resume at the exact partial-write position after
			// each diagnostic deadline, retiring the path only on an actual error.
			for tail := frame; len(tail) > 0; {
				s.SetWriteDeadline(time.Now().Add(time.Second))
				n, err := s.Write(tail)
				tail = tail[n:]
				if err != nil {
					if errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() == nil {
						stalls.Add(1)
						continue
					}
					return err
				}
				if n == 0 {
					return io.ErrNoProgress
				}
			}
			count.Add(1)
		}
	}
}

func readStream(s io.Reader, receive func([]byte)) error {
	var header [4]byte
	for {
		if _, err := io.ReadFull(s, header[:]); err != nil {
			return err
		}
		size := binary.BigEndian.Uint32(header[:])
		if size == 0 || size > maxReliable {
			return errors.New("bad reliable frame size")
		}
		b := make([]byte, size)
		if _, err := io.ReadFull(s, b); err != nil {
			return err
		}
		receive(b)
	}
}
