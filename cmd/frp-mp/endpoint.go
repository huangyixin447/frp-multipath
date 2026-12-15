package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	rdp byte = iota
	echo
)
const (
	openFrame byte = iota + 1
	dataFrame
	finFrame
	ackFrame
	resetFrame
	udpFrame
	challengeFrame
	grantFrame
	declineFrame
	revokeFrame
)
const (
	header         = 18
	maxTCP         = 32
	maxUDP         = 64
	maxTombs       = 8192
	macScreenLanes = 3
)

type packet struct {
	kind, service byte
	id, seq       uint64
	data          []byte
	branch        *branchCounts
}

func encode(kind, service byte, id, seq uint64, data []byte) []byte {
	b := make([]byte, header+len(data))
	b[0], b[1] = kind, service
	binary.BigEndian.PutUint64(b[2:10], id)
	binary.BigEndian.PutUint64(b[10:18], seq)
	copy(b[header:], data)
	return b
}
func decode(b []byte) (packet, bool) {
	if len(b) < header || b[1] > echo {
		return packet{}, false
	}
	p := packet{kind: b[0], service: b[1], id: binary.BigEndian.Uint64(b[2:10]), seq: binary.BigEndian.Uint64(b[10:18]), data: b[header:]}
	return p, p.id != 0
}
func randomID() uint64 {
	var b [8]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			panic(err)
		}
		if id := binary.BigEndian.Uint64(b[:]); id > macScreenLanes {
			return id
		}
	}
}

type retired struct {
	udpOwner uint64
	revokeAt time.Time
	at       time.Time
	ack      uint64
	service  byte
}
type counters struct {
	tcpOpened, tcpLocalIn, tcpLocalOut, tcpReplays, tcpDuplicates, tcpResets atomic.Uint64
	udpLocalIn, udpLocalOut, udpDuplicates, udpDuplicateFragments, udpDrops  atomic.Uint64
}

func (c *counters) values() map[string]uint64 {
	return map[string]uint64{"tcpOpened": c.tcpOpened.Load(), "tcpReadBytes": c.tcpLocalIn.Load(), "tcpWrittenBytes": c.tcpLocalOut.Load(),
		"tcpReplayedFrames": c.tcpReplays.Load(), "tcpDuplicateFrames": c.tcpDuplicates.Load(), "tcpReset": c.tcpResets.Load(),
		"udpReadPackets": c.udpLocalIn.Load(), "udpWrittenPackets": c.udpLocalOut.Load(), "udpDuplicateFragmentsAfterDelivery": c.udpDuplicates.Load(),
		"udpDuplicateFragmentsBeforeDelivery": c.udpDuplicateFragments.Load(), "udpDroppedFragments": c.udpDrops.Load()}
}

type branchCounts struct{ tcpFirstBytes, udpFirstFragments, udpCompletions atomic.Uint64 }

func (c *branchCounts) snapshot() map[string]uint64 {
	return map[string]uint64{"tcpFirstDataBytes": c.tcpFirstBytes.Load(), "udpFirstFragments": c.udpFirstFragments.Load(), "udpDatagramsCompleted": c.udpCompletions.Load()}
}

type endpoint struct {
	pending  map[uint64]*admission
	branches map[string]*[2]branchCounts
	ctx      context.Context
	backend  bool
	local    string
	send     func([]byte, bool) int
	ready    func() bool
	mu       sync.Mutex
	tcp      map[uint64]*stream
	udp      map[uint64]*udpFlow
	sources  map[string]*udpFlow
	retired  map[uint64]retired
	count    [2]counters
	demand   endpointDemand
	screen   *screenPortPool
	laneSeq  [macScreenLanes]atomic.Uint64
}

func newEndpoint(ctx context.Context, backend bool, local string) *endpoint {
	return &endpoint{pending: make(map[uint64]*admission), ctx: ctx, backend: backend, local: local, tcp: make(map[uint64]*stream), udp: make(map[uint64]*udpFlow),
		sources: make(map[string]*udpFlow), retired: make(map[uint64]retired)}
}
func (e *endpoint) snapshot() map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	wins := make(map[string]any, len(e.branches))
	for name, c := range e.branches {
		wins[name] = map[string]any{"rdp": c[rdp].snapshot(), "probe": c[echo].snapshot()}
	}
	return map[string]any{"firstByBranch": wins, "tcpActive": len(e.tcp), "udpActive": len(e.udp), "rdp": e.count[rdp].values(), "probe": e.count[echo].values()}
}
func (e *endpoint) listen(addr string, svc byte) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	ap, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		listener.Close()
		return err
	}
	udp, err := net.ListenUDP("udp", ap)
	if err != nil {
		listener.Close()
		return err
	}
	context.AfterFunc(e.ctx, func() { listener.Close(); udp.Close() })
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			e.mu.Lock()
			id := randomID()
			if len(e.tcp) >= maxTCP || len(e.retired) >= maxTombs {
				e.mu.Unlock()
				c.Close()
				continue
			}
			e.admitLocalVisit()
			f := e.newStream(id, svc)
			e.updateDemand(time.Now())
			e.mu.Unlock()
			go f.run(c)
		}
	}()
	go e.readIngressUDP(udp, svc)
	return nil
}
func (e *endpoint) receive(b []byte, datagram bool) {
	e.receiveFrom(b, datagram, "")
}
func (e *endpoint) receiveFrom(b []byte, datagram bool, path string) {
	p, ok := decode(b)
	if !ok {
		return
	}
	if c := e.branches[path]; c != nil {
		p.branch = &c[p.service]
	}
	if p.kind == challengeFrame || p.kind == grantFrame || p.kind == declineFrame || p.kind == revokeFrame {
		e.admissionControl(p)
		return
	}
	if e.backend && ((datagram && p.kind == udpFrame && len(p.data) >= 2 && len(p.data) <= fragment+2 && p.seq != 0) || (!datagram && p.kind == openFrame && p.seq == 0 && len(p.data) == 0)) {
		if !(e.screen != nil && datagram && p.kind == udpFrame && p.id >= 1 && p.id <= macScreenLanes) && e.needsGrant(p) {
			return
		}
	}
	e.dispatch(p, datagram)
}
func (e *endpoint) dispatch(p packet, datagram bool) {
	if datagram {
		if p.kind == udpFrame {
			e.receiveUDP(p)
		}
		return
	}
	switch p.kind {
	case openFrame:
		if p.seq != 0 || len(p.data) != 0 || !e.backend {
			return
		}
	case dataFrame:
		if len(p.data) == 0 || len(p.data) > segment {
			return
		}
	case ackFrame, finFrame, resetFrame:
		if len(p.data) != 0 {
			return
		}
	default:
		return
	}
	e.mu.Lock()
	f := e.tcp[p.id]
	if f == nil {
		if old, ok := e.retired[p.id]; ok {
			e.mu.Unlock()
			if p.kind != ackFrame && p.kind != resetFrame && old.service == p.service {
				kind := resetFrame
				if old.ack != 0 {
					kind = ackFrame
				}
				e.send(encode(kind, p.service, p.id, old.ack, nil), false)
			}
			return
		}
	}
	e.mu.Unlock()
	if f != nil && f.service == p.service {
		// An unacknowledged frame is retried end to end on a full inbox.
		select {
		case f.in <- p:
		default:
		}
	}
}
func (e *endpoint) prune(now time.Time) {
	e.mu.Lock()
	var retries []*admission
	e.updateDemand(now)
	defer func() {
		e.mu.Unlock()
		for _, a := range retries {
			e.control(challengeFrame, a)
		}
	}()
	for id, a := range e.pending {
		if a.flushing {
			continue
		}
		if now.Sub(a.created) > 2*time.Minute {
			delete(e.pending, id)
			continue
		}
		if now.Sub(a.last) >= time.Second {
			a.last = now
			retries = append(retries, a)
		}
	}
	for k, v := range e.retired {
		if now.Sub(v.at) > 3*time.Minute {
			delete(e.retired, k)
		}
	}
	for k, f := range e.udp {
		if f.pinned || now.Sub(time.Unix(0, f.used.Load())) < 2*time.Minute {
			continue
		}
		if f.socket != nil {
			f.socket.Close()
		}
		if f.source != "" {
			delete(e.sources, f.source)
		}
		delete(e.udp, k)
		e.retired[k] = retired{at: now, service: f.service, udpOwner: f.granted}
	}
}
