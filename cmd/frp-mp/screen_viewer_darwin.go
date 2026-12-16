//go:build darwin

package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	gvheader "gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// screenHost runs a single-host user-space IPv4 stack over the macOS utun fd
// so native Screen Sharing traffic for 10.77.61.1 stays local and never enters
// general routing.
type screenHost struct {
	stack  *stack.Stack
	link   *channel.Endpoint
	dev    io.ReadWriteCloser
	cancel context.CancelFunc
	wg     sync.WaitGroup
	failed chan error
}

func gvisorAddr(ip netip.Addr, port int) *tcpip.FullAddress {
	return &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(ip.As4()), Port: uint16(port)}
}

func newScreenHost(dev io.ReadWriteCloser, targetIP netip.Addr) (*screenHost, error) {
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	ep := channel.New(512, 1420, "")
	if err := s.CreateNIC(1, ep); err != nil {
		s.Destroy()
		return nil, errors.New(err.String())
	}
	protocol := tcpip.ProtocolAddress{
		Protocol: ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{
			Address:   gvisorAddr(targetIP, 0).Addr,
			PrefixLen: 32,
		},
	}
	if err := s.AddProtocolAddress(1, protocol, stack.AddressProperties{}); err != nil {
		s.Destroy()
		return nil, errors.New(err.String())
	}
	s.SetRouteTable([]tcpip.Route{{Destination: gvheader.IPv4EmptySubnet, NIC: 1}})
	ctx, cancel := context.WithCancel(context.Background())
	h := &screenHost{
		stack:  s,
		link:   ep,
		dev:    dev,
		cancel: cancel,
		failed: make(chan error, 2),
	}
	h.wg.Add(2)
	go func() {
		defer h.wg.Done()
		for {
			b := make([]byte, 2048)
			n, err := dev.Read(b)
			if err != nil {
				h.failed <- err
				return
			}
			if n < 24 || binary.BigEndian.Uint32(b) != 2 || b[4]>>4 != 4 {
				continue
			}
			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(b[4:n])})
			ep.InjectInbound(ipv4.ProtocolNumber, pkt)
			pkt.DecRef()
		}
	}()
	go func() {
		defer h.wg.Done()
		frame := make([]byte, 4, 2048)
		binary.BigEndian.PutUint32(frame, 2) // Darwin utun AF_INET
		for {
			pkt := ep.ReadContext(ctx)
			if pkt == nil {
				return
			}
			frame = frame[:4]
			for _, slice := range pkt.AsSlices() {
				frame = append(frame, slice...)
			}
			pkt.DecRef()
			if _, err := dev.Write(frame); err != nil {
				if errors.Is(err, syscall.ENOBUFS) {
					continue
				}
				h.failed <- err
				return
			}
		}
	}()
	return h, nil
}

func (h *screenHost) close() {
	h.cancel()
	_ = h.dev.Close()
	h.wg.Wait()
	h.stack.Destroy()
}

func attachScreenViewer(ctx context.Context, ep *endpoint, dev io.ReadWriteCloser, targetIP netip.Addr, basePort int) (func(), <-chan error, error) {
	peerIP, err := screenPeerIP(targetIP)
	if err != nil {
		_ = dev.Close()
		return nil, nil, err
	}
	h, err := newScreenHost(dev, targetIP)
	if err != nil {
		_ = dev.Close()
		return nil, nil, err
	}
	l, err := gonet.ListenTCP(h.stack, *gvisorAddr(targetIP, basePort), ipv4.ProtocolNumber)
	if err != nil {
		h.close()
		return nil, nil, err
	}
	var udpConns [macScreenLanes]net.Conn
	for i := range udpConns {
		c, err := gonet.DialUDP(h.stack, gvisorAddr(targetIP, basePort+i), gvisorAddr(peerIP, basePort+i), ipv4.ProtocolNumber)
		if err != nil {
			for j := 0; j < i; j++ {
				_ = udpConns[j].Close()
			}
			_ = l.Close()
			h.close()
			return nil, nil, err
		}
		udpConns[i] = c
	}
	for i, c := range udpConns {
		f := ep.attachPinnedUDP(uint64(i+1), i, c)
		go f.readPinned()
	}
	ep.mu.Lock()
	ep.touchDemand(time.Now())
	ep.mu.Unlock()

	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			remote, ok := c.RemoteAddr().(*net.TCPAddr)
			if !ok || !remote.IP.Equal(net.IP(peerIP.AsSlice())) {
				_ = c.Close()
				continue
			}
			ep.mu.Lock()
			if len(ep.tcp) >= maxTCP || len(ep.retired) >= maxTombs {
				ep.mu.Unlock()
				_ = c.Close()
				continue
			}
			ep.admitLocalVisit()
			f := ep.newStream(randomID(), rdp)
			ep.updateDemand(time.Now())
			ep.mu.Unlock()
			go f.run(c)
		}
	}()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = l.Close()
			for i, c := range udpConns {
				ep.detachPinnedUDP(uint64(i + 1))
				if c != nil {
					_ = c.Close()
				}
			}
			h.close()
			workers.Wait()
		})
	}
	return cleanup, h.failed, nil
}

func startMacScreenIngress(ctx context.Context, ep *endpoint, target targetConfig, utunFD int) (func(), <-chan error, error) {
	if utunFD <= 0 {
		return nil, nil, fmt.Errorf("目标 %q 为 mac-screen 模式，请使用 connect 命令启动", target.Name)
	}
	if err := syscall.SetNonblock(utunFD, true); err != nil {
		return nil, nil, fmt.Errorf("临时接口不可用: %w", err)
	}
	f := os.NewFile(uintptr(utunFD), "utun")
	if f == nil {
		return nil, nil, errors.New("临时接口文件描述符无效")
	}
	targetIP, basePort, err := parseIPv4HostPort(target.Local)
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return attachScreenViewer(ctx, ep, f, targetIP, basePort)
}

func screenSharingURL(address netip.AddrPort) string {
	if address.Port() == 5900 {
		return "vnc://" + address.Addr().String()
	}
	return "vnc://" + address.String()
}

func openScreenSharing(ctx context.Context, address netip.AddrPort) {
	if err := exec.CommandContext(ctx, "/usr/bin/open", "-b", "com.apple.ScreenSharing", screenSharingURL(address)).Run(); err != nil {
		fmt.Printf("请手动打开「屏幕共享」并连接 %s。\n", address)
	}
}
