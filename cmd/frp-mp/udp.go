package main

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	fragment     = 900
	maxUDPLength = 65527
	maxFragments = (maxUDPLength + fragment - 1) / fragment
	seenWindow   = 2048
)

type assembly struct {
	parts [][]byte
	count int
	since time.Time
}
type udpFlow struct {
	granted    uint64 // protected by ep.mu
	ep         *endpoint
	id         uint64
	service    byte
	pinned     bool
	source     string
	socket     *net.UDPConn // owned connected backend socket
	ingress    *net.UDPConn // shared ingress listener
	conn       net.Conn
	addr       *net.UDPAddr
	sendSeq    atomic.Uint64
	seqCounter *atomic.Uint64
	used       atomic.Int64
	mu         sync.Mutex
	highest    uint64
	delivered  [seenWindow]uint64
	partial    map[uint64]*assembly
}

func (e *endpoint) attachPinnedUDP(id uint64, lane int, conn net.Conn) *udpFlow {
	e.mu.Lock()
	defer e.mu.Unlock()
	if old := e.udp[id]; old != nil && old.conn != nil {
		_ = old.conn.Close()
	}
	f := &udpFlow{
		ep:         e,
		id:         id,
		service:    rdp,
		pinned:     true,
		conn:       conn,
		seqCounter: &e.laneSeq[lane],
		partial:    make(map[uint64]*assembly),
	}
	f.used.Store(time.Now().UnixNano())
	e.udp[id] = f
	return f
}

func (e *endpoint) detachPinnedUDP(id uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.udp, id)
}

// The viewer keeps its UDP sockets across visits, but a new publisher visit
// starts with fresh sequence numbers. Clear only the old receive state.
func (e *endpoint) resetPinnedUDPReceive() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, f := range e.udp {
		if f.pinned {
			f.mu.Lock()
			f.highest = 0
			clear(f.delivered[:])
			clear(f.partial)
			f.mu.Unlock()
		}
	}
}

func (e *endpoint) newUDP(id uint64, svc byte) *udpFlow {
	f := &udpFlow{ep: e, id: id, service: svc, partial: make(map[uint64]*assembly)}
	f.used.Store(time.Now().UnixNano())
	e.udp[id] = f
	return f
}
func (e *endpoint) readIngressUDP(socket *net.UDPConn, svc byte) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := socket.ReadFromUDP(buf)
		if err != nil {
			return
		}
		id := string([]byte{svc}) + addr.String()
		e.mu.Lock()
		f := e.sources[id]
		if f == nil && len(e.udp) < maxUDP && len(e.retired) < maxTombs {
			e.admitLocalVisit()
			f = e.newUDP(randomID(), svc)
			f.source = id
			f.addr = addr
			f.ingress = socket
			e.sources[id] = f
		}
		queued := false
		if f != nil {
			now := time.Now()
			f.used.Store(now.UnixNano())
			e.touchDemand(now)
			if e.demand.set != nil && (!e.ready() || len(e.demand.packets) > 0) {
				e.queueDatagram(f, buf[:n], now)
				queued = true
			}
		}
		e.mu.Unlock()
		if f != nil && !queued {
			f.broadcast(buf[:n])
		}
	}
}
func (f *udpFlow) broadcast(data []byte) {
	if len(data) > maxUDPLength {
		return
	}
	var seq uint64
	if f.seqCounter != nil {
		seq = f.seqCounter.Add(1)
	} else {
		seq = f.sendSeq.Add(1)
	}
	f.ep.count[f.service].udpLocalIn.Add(1)
	count := (len(data) + fragment - 1) / fragment
	if count == 0 {
		count = 1
	}
	for i := 0; i < count; i++ {
		chunk := data[i*fragment : min(len(data), (i+1)*fragment)]
		frame := make([]byte, 2+len(chunk))
		frame[0], frame[1] = byte(i), byte(count)
		copy(frame[2:], chunk)
		f.ep.send(encode(udpFrame, f.service, f.id, seq, frame), true)
	}
}
func (e *endpoint) receiveUDP(p packet) {
	if len(p.data) < 2 || p.seq == 0 {
		return
	}
	index, total, size := int(p.data[0]), int(p.data[1]), len(p.data)-2
	if index >= total || total > maxFragments || size > fragment || (index < total-1 && size != fragment) || (total > 1 && size == 0) || index*fragment+size > maxUDPLength {
		return
	}
	e.mu.Lock()
	f := e.udp[p.id]
	if f != nil {
		f.used.Store(time.Now().UnixNano())
	}
	e.mu.Unlock()
	if f == nil || f.service != p.service {
		return
	}
	data, ok := f.reassemble(p, index, total)
	if !ok {
		return
	}
	if !e.backend {
		e.mu.Lock()
		if e.demand.active {
			e.touchDemand(time.Now())
		}
		e.mu.Unlock()
	}
	var err error
	switch {
	case f.conn != nil:
		_, err = f.conn.Write(data)
	case !e.backend:
		_, err = f.ingress.WriteToUDP(data, f.addr)
	case f.service == echo:
		f.broadcast(data)
	default:
		_, err = f.socket.Write(data)
	}
	if err == nil {
		if p.branch != nil {
			p.branch.udpCompletions.Add(1)
		}
		e.count[f.service].udpLocalOut.Add(1)
	}
}
func (f *udpFlow) readBackend() {
	stop := context.AfterFunc(f.ep.ctx, func() { f.socket.Close() })
	defer stop()
	buf := make([]byte, 65535)
	for {
		n, err := f.socket.Read(buf)
		if err != nil {
			// Windows can surface an earlier destination-unreachable as WSAECONNRESET.
			// Keep the same port and deduplication window for this flow.
			if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.Errno(10054)) {
				continue
			}
			f.ep.mu.Lock()
			if f.ep.udp[f.id] == f {
				delete(f.ep.udp, f.id)
				f.ep.retired[f.id] = retired{at: time.Now(), service: f.service}
			}
			f.ep.mu.Unlock()
			f.socket.Close()
			return
		}
		f.used.Store(time.Now().UnixNano())
		f.broadcast(buf[:n])
	}
}

func (f *udpFlow) readPinned() {
	stop := context.AfterFunc(f.ep.ctx, func() { _ = f.conn.Close() })
	defer stop()
	buf := make([]byte, 2048)
	for {
		n, err := f.conn.Read(buf)
		if err != nil {
			if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.Errno(10054)) {
				continue
			}
			return
		}
		if n < 1 {
			continue
		}
		now := time.Now()
		f.used.Store(now.UnixNano())
		if !f.ep.backend {
			f.ep.mu.Lock()
			f.ep.touchDemand(now)
			queued := f.ep.demand.set != nil && (!f.ep.ready() || len(f.ep.demand.packets) > 0)
			if queued {
				f.ep.queueDatagram(f, buf[:n], now)
			}
			f.ep.mu.Unlock()
			if queued {
				continue
			}
		}
		f.broadcast(buf[:n])
	}
}
func (f *udpFlow) reassemble(p packet, index, total int) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	stats := &f.ep.count[f.service]
	if p.seq <= f.highest && f.highest-p.seq >= seenWindow {
		stats.udpDrops.Add(1)
		return nil, false
	}
	if f.delivered[p.seq%seenWindow] == p.seq {
		stats.udpDuplicates.Add(1)
		return nil, false
	}
	if p.seq > f.highest {
		f.highest = p.seq
	}
	if total == 1 {
		if p.branch != nil {
			p.branch.udpFirstFragments.Add(1)
		}
		f.delivered[p.seq%seenWindow] = p.seq
		return p.data[2:], true
	}
	group := f.partial[p.seq]
	now := time.Now()
	if group == nil {
		// Incomplete datagrams expire independently of ordered delivery.
		for seq, a := range f.partial {
			if now.Sub(a.since) > 1500*time.Millisecond || f.highest-seq >= seenWindow {
				delete(f.partial, seq)
			}
		}
		if len(f.partial) >= 24 {
			// Loss on an old fragment must not stall fresh fragmented packets.
			oldest := p.seq
			for seq := range f.partial {
				if seq < oldest {
					oldest = seq
				}
			}
			if oldest == p.seq {
				stats.udpDrops.Add(1)
				return nil, false
			}
			stats.udpDrops.Add(uint64(f.partial[oldest].count))
			delete(f.partial, oldest)
		}
		group = &assembly{parts: make([][]byte, total), since: now}
		f.partial[p.seq] = group
	}
	if len(group.parts) != total || now.Sub(group.since) > 1500*time.Millisecond {
		delete(f.partial, p.seq)
		stats.udpDrops.Add(1)
		return nil, false
	}
	if group.parts[index] != nil {
		stats.udpDuplicateFragments.Add(1)
		return nil, false
	}
	if p.branch != nil {
		p.branch.udpFirstFragments.Add(1)
	}
	group.parts[index] = p.data[2:]
	group.count++
	if group.count != total {
		return nil, false
	}
	data := make([]byte, 0, (total-1)*fragment+len(group.parts[total-1]))
	for _, part := range group.parts {
		data = append(data, part...)
	}
	f.delivered[p.seq%seenWindow] = p.seq
	delete(f.partial, p.seq)
	return data, true
}
