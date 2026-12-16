//go:build darwin

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fatedier/frp/pkg/multipath"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

func TestDarwinMixedTargetSelection(t *testing.T) {
	cfg := mixedTargetsConfig(t)
	win, err := selectIngressTarget(cfg, "desktop")
	if err != nil || win.Name != "desktop" || win.Mode != "" {
		t.Fatalf("select desktop = %+v, %v", win, err)
	}
	mac, err := selectIngressTarget(cfg, "mac-mini")
	if err != nil || mac.Name != "mac-mini" || mac.Mode != modeMacScreen || mac.Local != defaultMacScreenIngress {
		t.Fatalf("select mac-mini = %+v, %v", mac, err)
	}
	_, err = selectIngressTarget(cfg, "")
	if err == nil || !strings.Contains(err.Error(), "desktop") || !strings.Contains(err.Error(), "mac-mini") {
		t.Fatalf("expected ambiguous target error listing both targets, got: %v", err)
	}
}

func TestScreenSharingURL(t *testing.T) {
	for _, tc := range []struct{ address, want string }{
		{"10.77.61.1:5900", "vnc://10.77.61.1"},
		{"10.77.61.1:15900", "vnc://10.77.61.1:15900"},
	} {
		if got := screenSharingURL(netip.MustParseAddrPort(tc.address)); got != tc.want {
			t.Errorf("screenSharingURL(%s) = %q, want %q", tc.address, got, tc.want)
		}
	}
}

func reserveScreenBasePort(t *testing.T, peerIP netip.Addr) int {
	t.Helper()
	for attempt := 0; attempt < 32; attempt++ {
		probe, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		base := probe.Addr().(*net.TCPAddr).Port
		_ = probe.Close()
		if base > 65530 {
			continue
		}
		var opened []io.Closer
		ok := true
		for i := 0; i < macScreenLanes; i++ {
			p := base + i
			u1, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(p))))
			if err != nil {
				ok = false
				break
			}
			opened = append(opened, u1)
			u2, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(peerIP, uint16(p))))
			if err != nil {
				ok = false
				break
			}
			opened = append(opened, u2)
		}
		for _, c := range opened {
			_ = c.Close()
		}
		if ok {
			return base
		}
	}
	t.Fatal("could not reserve 3 consecutive UDP ports")
	return 0
}

func TestMacScreenMultipath(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	wait := func(reason string, ok func() bool) {
		t.Helper()
		until := time.Now().Add(10 * time.Second)
		for !ok() {
			if time.Now().After(until) {
				t.Fatal(reason)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	key := testHexCredential(t)
	var relays []multipath.Relay
	var relayClosers []func() error
	for i := 0; i < 2; i++ {
		reserved, err := net.ListenPacket("udp4", "127.0.0.1:0")
		check(err)
		tcpProbe, err := net.Listen("tcp4", "127.0.0.1:0")
		check(err)
		tcpAddr := tcpProbe.Addr().String()
		check(tcpProbe.Close())

		cfg := multipath.ServerConfig{
			Listen:    reserved.LocalAddr().String(),
			TCPListen: tcpAddr,
			Pairs:     []multipath.EndpointPair{{Name: "mac-mini", Credential: key}},
		}
		check(reserved.Close())

		file := filepath.Join(t.TempDir(), "relay.json")
		data, err := json.Marshal(cfg)
		check(err)
		check(os.WriteFile(file, data, 0600))
		relay, err := multipath.Listen(ctx, file)
		check(err)
		relayClosers = append(relayClosers, relay.Close)
		relays = append(relays, multipath.Relay{UDPAddress: relay.Addr().String(), TCPAddress: cfg.TCPListen})
	}
	defer func() {
		for _, closeFn := range relayClosers {
			_ = closeFn()
		}
	}()

	peerIP, err := routeIPv4(relays)
	check(err)
	base := reserveScreenBasePort(t, peerIP)

	loop := netip.MustParseAddr("127.0.0.1")
	appleTCP, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(loop, uint16(base))))
	check(err)
	defer appleTCP.Close()

	var appleUDP [macScreenLanes]*net.UDPConn
	for i := range appleUDP {
		u, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(loop, uint16(base+i))))
		check(err)
		appleUDP[i] = u
		defer u.Close()
	}

	dir := t.TempDir()
	backendCfg := releaseConfig{
		Relays: relays,
		Targets: []targetConfig{{
			Name:       "mac-mini",
			Role:       "backend",
			Mode:       modeMacScreen,
			Local:      netip.AddrPortFrom(loop, uint16(base)).String(),
			Peer:       peerIP.String(),
			Credential: key,
		}},
	}
	backTargets, err := prepareConfig(ctx, filepath.Join(dir, "frpc.toml"), backendCfg)
	check(err)
	check((&generation{targets: backTargets}).start(ctx))

	targetIP := netip.MustParseAddr("10.77.61.1")
	bookIP, err := screenPeerIP(targetIP)
	check(err)
	ingressCfg := releaseConfig{
		Relays: relays,
		Targets: []targetConfig{{
			Name:       "mac-mini",
			Role:       "ingress",
			Mode:       modeMacScreen,
			Local:      netip.AddrPortFrom(targetIP, uint16(base)).String(),
			Credential: key,
		}},
	}
	ingTargets, err := prepareConfig(ctx, filepath.Join(dir, "frpc-access.toml"), ingressCfg)
	check(err)
	ing := ingTargets[0]

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	check(err)
	for _, fd := range fds {
		check(unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 512*1024))
		check(unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF, 128*1024))
		check(unix.SetNonblock(fd, true))
	}
	viewerHost, err := newScreenHost(os.NewFile(uintptr(fds[0]), "sim-viewer"), bookIP)
	check(err)
	defer viewerHost.close()

	cleanupViewer, viewerFailed, err := attachScreenViewer(ctx, ing.ep, os.NewFile(uintptr(fds[1]), "sim-utun"), targetIP, base)
	check(err)
	defer cleanupViewer()
	defer func() {
		select {
		case err := <-viewerFailed:
			if ctx.Err() == nil && err != nil {
				t.Errorf("viewer utun failed: %v", err)
			}
		default:
		}
		select {
		case err := <-viewerHost.failed:
			if ctx.Err() == nil && err != nil {
				t.Errorf("simulated viewer host failed: %v", err)
			}
		default:
		}
	}()

	ing.paths.StartOnDemand(ctx)

	var viewerUDP [macScreenLanes]net.Conn
	for i := range viewerUDP {
		c, err := gonet.DialUDP(viewerHost.stack, gvisorAddr(bookIP, base+i), gvisorAddr(targetIP, base+i), ipv4.ProtocolNumber)
		check(err)
		viewerUDP[i] = c
		defer c.Close()
	}

	wait("ingress did not establish all 4 relay branches", func() bool {
		return len(ing.paths.Ready()) == 4
	})

	dialViewerTCP := func() (net.Conn, *net.TCPConn) {
		t.Helper()
		dctx, dcancel := context.WithTimeout(ctx, 8*time.Second)
		defer dcancel()
		c, err := gonet.DialContextTCP(dctx, viewerHost.stack, *gvisorAddr(targetIP, base), ipv4.ProtocolNumber)
		check(err)
		check(appleTCP.SetDeadline(time.Now().Add(6 * time.Second)))
		srv, err := appleTCP.AcceptTCP()
		check(err)
		if got := srv.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap(); got != peerIP {
			t.Fatalf("Apple TCP source = %s, want %s", got, peerIP)
		}
		return c, srv
	}
	waitForControlClose := func() {
		t.Helper()
		wait("ingress still has an open control stream", func() bool {
			ing.ep.mu.Lock()
			defer ing.ep.mu.Unlock()
			return len(ing.ep.tcp) == 0
		})
		publisherPool := backTargets[0].screen
		wait("previous control connection still owns the publisher ports", func() bool {
			publisherPool.mu.Lock()
			defer publisherPool.mu.Unlock()
			return publisherPool.owner == nil
		})
	}

	// 1. Bidirectional TCP control and server-first UDP across 5901, 5900, 5902.
	client1, srv1 := dialViewerTCP()
	buf := make([]byte, 65535)
	for _, pair := range [][2]net.Conn{{srv1, client1}, {client1, srv1}} {
		check(pair[0].SetDeadline(time.Now().Add(4 * time.Second)))
		check(pair[1].SetDeadline(time.Now().Add(4 * time.Second)))
		_, err := pair[0].Write([]byte("RFB 003.889\n"))
		check(err)
		_, err = io.ReadFull(pair[1], buf[:12])
		check(err)
		if string(buf[:12]) != "RFB 003.889\n" {
			t.Fatalf("TCP corruption: %q", buf[:12])
		}
	}

	peerVideoDst := net.UDPAddrFromAddrPort(netip.AddrPortFrom(peerIP, uint16(base+1)))
	for _, lane := range []int{1, 0, 2} {
		payload := bytes.Repeat([]byte{byte(20 + lane)}, 1386)
		dst := net.UDPAddrFromAddrPort(netip.AddrPortFrom(peerIP, uint16(base+lane)))
		_, err := appleUDP[lane].WriteToUDP(payload, dst)
		check(err)
		check(viewerUDP[lane].SetReadDeadline(time.Now().Add(4 * time.Second)))
		n, err := viewerUDP[lane].Read(buf)
		check(err)
		if !bytes.Equal(buf[:n], payload) {
			t.Fatalf("lane %d server-first payload mismatch", base+lane)
		}
		_, err = viewerUDP[lane].Write(payload)
		check(err)
		check(appleUDP[lane].SetReadDeadline(time.Now().Add(4 * time.Second)))
		n, src, err := appleUDP[lane].ReadFromUDPAddrPort(buf)
		check(err)
		if !bytes.Equal(buf[:n], payload) || src != netip.AddrPortFrom(peerIP, uint16(base+lane)) {
			t.Fatalf("lane %d echo mismatch from %v", base+lane, src)
		}
	}

	// 2. RFB reconnect within the same visit (verifies monotonic laneSeq and no tombstones).
	check(client1.Close())
	check(srv1.Close())
	waitForControlClose()

	client2, srv2 := dialViewerTCP()
	defer client2.Close()
	defer srv2.Close()
	reconnectVideo := bytes.Repeat([]byte{0x5a}, 1386)
	_, err = appleUDP[1].WriteToUDP(reconnectVideo, peerVideoDst)
	check(err)
	check(viewerUDP[1].SetReadDeadline(time.Now().Add(4 * time.Second)))
	n, err := viewerUDP[1].Read(buf)
	check(err)
	if !bytes.Equal(buf[:n], reconnectVideo) {
		t.Fatal("server-first video failed after RFB reconnect")
	}

	// The optional load run measures loss and latency on the test host.
	if os.Getenv("FRP_SCREEN_LOAD") == "1" {
		t.Run("media_load", func(t *testing.T) {
			for _, mbps := range []int{4, 8, 12} {
				measureMacScreen(t, appleUDP[1], viewerUDP[1], peerVideoDst, mbps, 3*time.Second)
			}
		})
	}

	// 3. End the visit and advance the idle clock so a new visit starts.
	check(client2.Close())
	check(srv2.Close())
	waitForControlClose()
	ing.ep.prune(time.Now().Add(2 * reconnectGrace))
	wait("ingress did not disconnect after becoming idle", func() bool {
		return len(ing.paths.Ready()) == 0
	})

	client3, srv3 := dialViewerTCP()
	defer client3.Close()
	defer srv3.Close()
	wait("new visit did not establish all 4 relay branches", func() bool {
		return len(ing.paths.Ready()) == 4
	})
	for lane, conn := range viewerUDP {
		want := bytes.Repeat([]byte{byte(80 + lane)}, 1386)
		dst := net.UDPAddrFromAddrPort(netip.AddrPortFrom(peerIP, uint16(base+lane)))
		_, err := appleUDP[lane].WriteToUDP(want, dst)
		check(err)
		check(conn.SetReadDeadline(time.Now().Add(4 * time.Second)))
		n, err := conn.Read(buf)
		if err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("first UDP datagram on lane %d after a new visit: bytes=%d, err=%v", lane, n, err)
		}
	}

	// 4. Relay failover: stop relay 0 while keeping relay 1 active.
	check(relayClosers[0]())
	wait("ingress did not release the stopped relay's branches", func() bool {
		return len(ing.paths.Ready()) == 2
	})
	check(srv3.SetDeadline(time.Now().Add(4 * time.Second)))
	check(client3.SetDeadline(time.Now().Add(4 * time.Second)))
	_, err = srv3.Write([]byte("after-failover"))
	check(err)
	_, err = io.ReadFull(client3, buf[:14])
	check(err)
	if string(buf[:14]) != "after-failover" {
		t.Fatalf("TCP failover mismatch: %q", buf[:14])
	}
	wantFailover := []byte("failover-video-5901")
	_, err = appleUDP[1].WriteToUDP(wantFailover, peerVideoDst)
	check(err)
	check(viewerUDP[1].SetReadDeadline(time.Now().Add(4 * time.Second)))
	n, err = viewerUDP[1].Read(buf)
	check(err)
	if !bytes.Equal(buf[:n], wantFailover) {
		t.Fatalf("UDP failover mismatch: %q", buf[:n])
	}

	t.Logf("branch snapshot: %+v", ing.ep.snapshot()["firstByBranch"])
}

func measureMacScreen(t *testing.T, src *net.UDPConn, dst net.Conn, target *net.UDPAddr, mbps int, duration time.Duration) {
	t.Helper()
	const size = 1386
	n := int(int64(mbps) * 1000000 * int64(duration) / int64(8*size*time.Second))
	data := make([]byte, size)
	start := time.Now()
	if err := dst.SetReadDeadline(start.Add(duration + time.Second)); err != nil {
		t.Fatal(err)
	}
	type stats struct {
		samples []time.Duration
		last    time.Duration
	}
	done := make(chan stats, 1)
	go func() {
		out := stats{}
		b := make([]byte, 2048)
		for len(out.samples) < n {
			count, err := dst.Read(b)
			if err != nil {
				break
			}
			if count != size || b[0] != byte(mbps) {
				continue
			}
			out.last = time.Since(start)
			out.samples = append(out.samples, out.last-time.Duration(binary.BigEndian.Uint64(b[1:])))
		}
		done <- out
	}()
	for i := 0; i < n; i++ {
		time.Sleep(time.Until(start.Add(time.Duration(i) * duration / time.Duration(n))))
		data[0] = byte(mbps)
		binary.BigEndian.PutUint64(data[1:], uint64(time.Since(start)))
		if _, err := src.WriteToUDP(data, target); err != nil {
			t.Fatal(err)
		}
	}
	r := <-done
	got := len(r.samples)
	if got == 0 {
		t.Fatalf("%d Mbps: received 0 packets", mbps)
	}
	slices.Sort(r.samples)
	loss := 100 * float64(n-got) / float64(n)
	t.Logf("%d Mbps (%s): %d/%d (loss %.2f%%), p50=%v p95=%v p99=%v, last=%v",
		mbps, duration, got, n, loss, r.samples[got/2], r.samples[got*95/100], r.samples[got*99/100], r.last)
	if got*100 < n*95 {
		t.Fatalf("%d Mbps: loss %.2f%% exceeded 5%% (%d/%d)", mbps, loss, got, n)
	}
}
