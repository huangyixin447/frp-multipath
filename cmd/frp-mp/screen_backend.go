package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/fatedier/frp/pkg/multipath"
)

func parseIPv4HostPort(s string) (netip.Addr, int, error) {
	host, portStr, err := net.SplitHostPort(s)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("无效的地址 %q: %w", s, err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() {
		return netip.Addr{}, 0, fmt.Errorf("必须使用 IPv4 地址 %q", s)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return netip.Addr{}, 0, fmt.Errorf("无效的端口 %q", s)
	}
	return ip.Unmap(), port, nil
}

var screenCGNAT = netip.MustParsePrefix("100.64.0.0/10")

func screenPeerIP(target netip.Addr) (netip.Addr, error) {
	if !target.Is4() || (!target.IsPrivate() && !screenCGNAT.Contains(target)) {
		return netip.Addr{}, fmt.Errorf("mac-screen 访问端需要私有或 CGNAT IPv4 地址：%s", target)
	}
	b := target.As4()
	if b[3] < 1 || b[3] > 253 {
		return netip.Addr{}, fmt.Errorf("mac-screen 访问端末位地址须在 1–253 之间：%s", target)
	}
	b[3]++
	return netip.AddrFrom4(b), nil
}

func isLocalIPv4(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && p.Addr().Unmap() == ip {
			return true
		}
	}
	return false
}

func routeIPv4(relays []multipath.Relay) (netip.Addr, error) {
	for _, r := range relays {
		addr := r.Address
		if addr == "" {
			addr = r.TCPAddress
		}
		if addr == "" {
			continue
		}
		c, err := net.Dial("udp4", addr)
		if err != nil {
			continue
		}
		local := c.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
		_ = c.Close()
		if local.Is4() && !local.IsLoopback() && !local.IsUnspecified() && isLocalIPv4(local) {
			return local, nil
		}
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagPointToPoint != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				if p, err := netip.ParsePrefix(a.String()); err == nil {
					ip := p.Addr().Unmap()
					if ip.Is4() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() {
						return ip, nil
					}
				}
			}
		}
	}
	return netip.Addr{}, errors.New("未找到可用的本机非回环 IPv4 出口地址，请在目标中填写 peer")
}

type screenPortPool struct {
	peer   netip.Addr
	target netip.Addr
	base   int

	mu     sync.Mutex
	owner  *endpoint
	active int
	conns  [macScreenLanes]*net.UDPConn
}

func newScreenPortPool(t targetConfig, relays []multipath.Relay) (*screenPortPool, error) {
	target, base, err := parseIPv4HostPort(t.Local)
	if err != nil {
		return nil, err
	}
	var peer netip.Addr
	if t.Peer != "" {
		peer, err = netip.ParseAddr(t.Peer)
		if err != nil || !peer.Is4() || peer.IsUnspecified() {
			return nil, fmt.Errorf("无效的 peer 地址 %q", t.Peer)
		}
		peer = peer.Unmap()
		if !isLocalIPv4(peer) {
			return nil, fmt.Errorf("peer 地址 %s 不在本机接口上", peer)
		}
	} else {
		peer, err = routeIPv4(relays)
		if err != nil {
			return nil, err
		}
	}
	if peer == target {
		return nil, fmt.Errorf("peer 地址 %s 不能与后端地址 %s 相同", peer, target)
	}
	return &screenPortPool{peer: peer, target: target, base: base}, nil
}

func (p *screenPortPool) acquire(ep *endpoint) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.owner != nil && p.owner != ep {
		return errors.New("mac-screen 已被其他会话占用")
	}
	if p.active == 0 {
		var conns [macScreenLanes]*net.UDPConn
		for i := range conns {
			port := p.base + i
			s, err := net.DialUDP("udp4",
				net.UDPAddrFromAddrPort(netip.AddrPortFrom(p.peer, uint16(port))),
				net.UDPAddrFromAddrPort(netip.AddrPortFrom(p.target, uint16(port))),
			)
			if err != nil {
				for j := 0; j < i; j++ {
					_ = conns[j].Close()
				}
				return err
			}
			conns[i] = s
		}
		p.conns = conns
		p.owner = ep
		for i, s := range conns {
			f := ep.attachPinnedUDP(uint64(i+1), i, s)
			go f.readPinned()
		}
	}
	p.active++
	return nil
}

func (p *screenPortPool) release(ep *endpoint) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.owner != ep || p.active == 0 {
		return
	}
	p.active--
	if p.active == 0 {
		for i := range p.conns {
			ep.detachPinnedUDP(uint64(i + 1))
			if p.conns[i] != nil {
				_ = p.conns[i].Close()
				p.conns[i] = nil
			}
		}
		p.owner = nil
	}
}

func (p *screenPortPool) dialTCP(ctx context.Context) (net.Conn, error) {
	d := net.Dialer{
		LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(p.peer, 0)),
		Timeout:   5 * time.Second,
	}
	return d.DialContext(ctx, "tcp4", netip.AddrPortFrom(p.target, uint16(p.base)).String())
}
