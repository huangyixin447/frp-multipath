package main

import (
	"io"
	"net"
	"time"
)

const (
	segment    = 16 * 1024
	window     = 2 * 1024 * 1024
	maxRecords = 1024
	recovery   = time.Minute
)

type stream struct {
	granted    uint64 // protected by ep.mu
	ep         *endpoint
	id         uint64
	service    byte
	in         chan packet
	superseded chan struct{}
}
type record struct {
	end   uint64
	frame []byte
	sent  time.Time
}
type readResult struct {
	data []byte
	err  error
}
type writeResult struct {
	next uint64
	size int
	fin  bool
	err  error
}

func recordEnd(p packet) uint64 {
	if p.kind == dataFrame {
		return p.seq + uint64(len(p.data))
	}
	return p.seq + 1
}

// A full local send buffer must not prevent the reverse direction from reading
// or processing ACKs. Only this ordered writer commits bytes to the socket.
func writeLocal(c net.Conn, input <-chan packet, result chan<- writeResult, done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case p := <-input:
			r := writeResult{next: recordEnd(p)}
			switch p.kind {
			case dataFrame:
				c.SetWriteDeadline(time.Now().Add(15 * time.Second))
				r.size, r.err = c.Write(p.data)
				if r.err == nil && r.size != len(p.data) {
					r.err = io.ErrShortWrite
				}
			case finFrame:
				r.fin = true
				if h, ok := c.(interface{ CloseWrite() error }); ok {
					r.err = h.CloseWrite()
				}
			}
			select {
			case result <- r:
			case <-done:
				return
			}
			if r.err != nil {
				return
			}
		}
	}
}

func (e *endpoint) newStream(id uint64, svc byte) *stream {
	f := &stream{ep: e, id: id, service: svc, in: make(chan packet, 128), superseded: make(chan struct{})}
	e.tcp[id] = f
	return f
}

type echoSocket struct {
	net.Conn
	writer net.Conn
}

func echoConnection() *echoSocket                        { r, w := net.Pipe(); return &echoSocket{r, w} }
func (s *echoSocket) Write(b []byte) (int, error)        { return s.writer.Write(b) }
func (s *echoSocket) SetWriteDeadline(d time.Time) error { return s.writer.SetWriteDeadline(d) }
func (s *echoSocket) CloseWrite() error                  { return s.writer.Close() }
func (s *echoSocket) Close() error                       { s.writer.Close(); return s.Conn.Close() }
func (f *stream) run(c net.Conn) {
	e := f.ep
	stats := &e.count[f.service]
	var rx, tx, acked uint64
	var txFin, rxFin, finished, peerReset bool
	var scheduled uint64
	var scheduledFin bool
	defer func() {
		if c != nil {
			c.Close()
		}
		tomb := retired{at: time.Now(), service: f.service}
		if finished {
			tomb.ack = rx
		} else {
			stats.tcpResets.Add(1)
			if !peerReset {
				e.send(encode(resetFrame, f.service, f.id, 0, nil), false)
			}
		}
		e.mu.Lock()
		delete(e.tcp, f.id)
		if len(e.tcp) == 0 {
			e.touchDemand(tomb.at)
		}
		e.retired[f.id] = tomb
		e.mu.Unlock()
	}()
	if c == nil {
		if f.service == echo {
			c = echoConnection()
		} else if e.screen != nil {
			if err := e.screen.acquire(e); err != nil {
				return
			}
			defer e.screen.release(e)
			var err error
			c, err = e.screen.dialTCP(e.ctx)
			if err != nil {
				return
			}
		} else {
			var err error
			c, err = net.DialTimeout("tcp", e.local, 5*time.Second)
			if err != nil {
				return
			}
		}
	}
	stats.tcpOpened.Add(1)
	done := make(chan struct{})
	defer close(done)
	local := make(chan readResult, 1)
	toLocal := make(chan packet, 8)
	committed := make(chan writeResult, 8)
	go writeLocal(c, toLocal, committed, done)
	go func() {
		for {
			buf := make([]byte, segment)
			n, err := c.Read(buf)
			if n > 0 {
				select {
				case local <- readResult{data: buf[:n]}:
				case <-done:
					return
				}
			}
			if err != nil {
				select {
				case local <- readResult{err: err}:
				case <-done:
				}
				return
			}
		}
	}()
	var pending []record
	reorder := make(map[uint64]packet)
	buffered := 0
	lastProgress := time.Now()
	send := func(kind byte, data []byte) {
		frame := encode(kind, f.service, f.id, tx, data)
		if kind == dataFrame {
			tx += uint64(len(data))
		} else {
			tx++
		}
		now := time.Now()
		if len(pending) == 0 {
			lastProgress = now
		}
		pending = append(pending, record{tx, frame, now})
		e.send(frame, false)
	}
	if !e.backend {
		send(openFrame, nil)
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var disconnect time.Time
	for {
		if txFin && rxFin && len(pending) == 0 {
			finished = true
			return
		}
		localRead := local
		if (!e.backend && acked == 0) || txFin || tx-acked > window-segment || len(pending) >= maxRecords {
			localRead = nil
		}
		var writer chan<- packet
		next, waiting := reorder[scheduled]
		if waiting && !scheduledFin {
			if e.backend && (scheduled == 0) != (next.kind == openFrame) {
				return
			}
			writer = toLocal
		}
		select {
		case <-e.ctx.Done():
			return
		case <-f.superseded:
			peerReset = true
			return
		case writer <- next:
			delete(reorder, scheduled)
			buffered -= len(next.data)
			scheduled = recordEnd(next)
			scheduledFin = next.kind == finFrame
		case w := <-committed:
			if w.err != nil {
				return
			}
			rx = w.next
			rxFin = w.fin
			stats.tcpLocalOut.Add(uint64(w.size))
			e.send(encode(ackFrame, f.service, f.id, rx, nil), false)
		case v := <-localRead:
			if len(v.data) > 0 {
				stats.tcpLocalIn.Add(uint64(len(v.data)))
				send(dataFrame, v.data)
			}
			if v.err == io.EOF {
				txFin = true
				send(finFrame, nil)
			} else if v.err != nil {
				return
			}
		case p := <-f.in:
			switch p.kind {
			case resetFrame:
				peerReset = true
				return
			case ackFrame:
				if p.seq <= acked || p.seq > tx {
					continue
				}
				// Only frame boundaries are cumulative ACK values.
				n := 0
				for n < len(pending) && pending[n].end <= p.seq {
					n++
				}
				if n == 0 || pending[n-1].end != p.seq {
					continue
				}
				clear(pending[:n])
				pending = pending[n:]
				acked = p.seq
				lastProgress = time.Now()
			default:
				if p.seq < scheduled {
					stats.tcpDuplicates.Add(1)
					e.send(encode(ackFrame, f.service, f.id, rx, nil), false)
					continue
				}
				if _, seen := reorder[p.seq]; seen {
					stats.tcpDuplicates.Add(1)
					continue
				}
				if !scheduledFin && (p.seq == scheduled || (p.seq-rx <= window && len(reorder) < maxRecords && buffered+len(p.data) <= window)) {
					if p.branch != nil && p.kind == dataFrame {
						p.branch.tcpFirstBytes.Add(uint64(len(p.data)))
					}
					reorder[p.seq] = p
					buffered += len(p.data)
				}
			}
		case now := <-ticker.C:
			if !e.ready() {
				if disconnect.IsZero() {
					disconnect = now
				}
				if now.Sub(disconnect) > recovery {
					return
				}
				continue
			}
			disconnect = time.Time{}
			if len(pending) > 0 && now.Sub(lastProgress) > recovery {
				return
			}
			// Bound fanout during loss and drain oldest outstanding data first.
			budget := 16
			for i := range pending {
				if now.Sub(pending[i].sent) < 750*time.Millisecond {
					continue
				}
				if e.send(pending[i].frame, false) > 0 {
					stats.tcpReplays.Add(1)
				}
				pending[i].sent = now
				budget--
				if budget == 0 {
					break
				}
			}
		}
	}
}
