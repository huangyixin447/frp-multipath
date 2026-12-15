package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestTCPReplicatesAndRepairsWithoutRedial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	var dials atomic.Int32
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	a := newEndpoint(ctx, false, "")
	b := newEndpoint(ctx, true, backend.Addr().String())
	var live atomic.Int32
	live.Store(3)
	a.ready = func() bool { return live.Load() != 0 }
	b.ready = a.ready
	var drop atomic.Bool
	drop.Store(true)
	link := func(dst *endpoint, isHome bool) func([]byte, bool) int {
		return func(raw []byte, udp bool) int {
			mask := live.Load()
			if mask == 0 {
				return 0
			}
			p, _ := decode(raw)
			if isHome && p.kind == dataFrame && p.seq == 1 && drop.Swap(false) {
				return 2
			}
			if mask&1 != 0 {
				dst.receive(raw, udp)
			}
			if mask&2 != 0 {
				dst.receive(raw, udp)
			}
			return 1
		}
	}
	a.send = link(b, true)
	b.send = link(a, false)
	user, local := net.Pipe()
	defer user.Close()
	a.mu.Lock()
	f := a.newStream(42, rdp)
	a.mu.Unlock()
	go f.run(local)
	user.SetDeadline(time.Now().Add(12 * time.Second))
	for _, paths := range []int32{3, 2, 1, 3} {
		live.Store(paths)
		payload := make([]byte, 96*1024)
		if _, err = rand.Read(payload); err != nil {
			t.Fatal(err)
		}
		writeDone := make(chan error, 1)
		go func() { _, err := user.Write(payload); writeDone <- err }()
		got := make([]byte, len(payload))
		if _, err = io.ReadFull(user, got); err != nil {
			t.Fatal(err)
		}
		if err = <-writeDone; err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(payload, got) {
			t.Fatalf("corrupt stream with path mask %d", paths)
		}
	}
	if dials.Load() != 1 || a.count[rdp].tcpReplays.Load() == 0 {
		t.Fatalf("expected one backend and end-to-end repair, got %d dials", dials.Load())
	}
}

func TestUDPReorderReplicateStableBackend(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	udp := func() *net.UDPConn {
		s, err := net.ListenUDP("udp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		s.SetDeadline(time.Now().Add(6 * time.Second))
		return s
	}
	target := udp()
	ingress := udp()
	user := udp()
	a := newEndpoint(ctx, false, "")
	b := newEndpoint(ctx, true, target.LocalAddr().String())
	frames := make(chan []byte, 128)
	a.send = func(x []byte, d bool) int {
		p, _ := decode(x)
		if p.kind == grantFrame {
			b.receive(x, d)
			return 2
		}
		frames <- x
		return 2
	}
	b.send = func(x []byte, d bool) int { a.receive(x, d); a.receive(x, d); return 2 }
	go a.readIngressUDP(ingress, rdp)
	defer func() {
		b.mu.Lock()
		for _, u := range b.udp {
			u.socket.Close()
		}
		b.mu.Unlock()
	}()
	big := bytes.Repeat([]byte("fragment"), 450)
	later := []byte("later")
	for _, x := range [][]byte{big, later} {
		if _, err := user.WriteToUDP(x, ingress.LocalAddr().(*net.UDPAddr)); err != nil {
			t.Fatal(err)
		}
	}
	var frags [][]byte
	for i := 0; i < 5; i++ {
		select {
		case raw := <-frames:
			frags = append(frags, raw)
		case <-time.After(time.Second):
			t.Fatal("missing frame")
		}
	}
	for _, i := range []int{2, 4, 4, 1, 3, 0, 0} {
		b.receive(frags[i], true)
	}
	buf := make([]byte, 65000)
	var peer string
	for _, want := range [][]byte{later, big} {
		n, from, err := target.ReadFromUDP(buf)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(want, buf[:n]) {
			t.Fatal("incorrect UDP boundary or gap blocked a newer datagram")
		}
		if peer != "" && peer != from.String() {
			t.Fatal("backend UDP peer changed")
		}
		peer = from.String()
		if _, err = target.WriteToUDP(buf[:n], from); err != nil {
			t.Fatal(err)
		}
		n, err = user.Read(buf)
		if err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("corrupt UDP echo: %v", err)
		}
	}
	if b.count[rdp].udpDuplicates.Load() < 2 || a.count[rdp].udpDuplicates.Load() == 0 {
		t.Fatal("duplicate copies were not suppressed")
	}
}
