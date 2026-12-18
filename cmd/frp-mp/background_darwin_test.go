package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fatedier/frp/pkg/multipath"
)

// Exercise the CLI in a separate process, including the child launched by launchd.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[2] == "-c" {
		switch os.Args[1] {
		case "check", "run", "start", "status", "stop", "launchd-worker":
			main()
			return
		}
	}
	os.Exit(m.Run())
}

func tcpAndUDP(t *testing.T, address string) (net.Listener, net.PacketConn) {
	t.Helper()
	tcp, err := net.Listen("tcp4", address)
	require.NoError(t, err)
	t.Cleanup(func() { tcp.Close() })
	udp, err := net.ListenPacket("udp4", tcp.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { udp.Close() })
	return tcp, udp
}

func availableAddress(t *testing.T) string {
	t.Helper()
	tcp, udp := tcpAndUDP(t, "127.0.0.1:0")
	addr := tcp.Addr().String()
	require.NoError(t, udp.Close())
	require.NoError(t, tcp.Close())
	return addr
}

func startEcho(t *testing.T) string {
	t.Helper()
	tcp, udp := tcpAndUDP(t, "127.0.0.1:0")
	go func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := udp.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = udp.WriteTo(buf[:n], addr)
		}
	}()
	return tcp.Addr().String()
}

func echoProfile(t *testing.T) (string, []string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "proxy profile & user's files")
	require.NoError(t, os.Mkdir(dir, 0700))
	file := filepath.Join(dir, "frpc-access.toml")
	var access, publisher releaseConfig
	var pairs []multipath.EndpointPair
	var addresses []string
	for _, name := range []string{"first", "second"} {
		var raw [32]byte
		_, err := rand.Read(raw[:])
		require.NoError(t, err)
		key := hex.EncodeToString(raw[:])
		pairs = append(pairs, multipath.EndpointPair{Name: name, Credential: key})
		addr := availableAddress(t)
		addresses = append(addresses, addr)
		access.Targets = append(access.Targets, targetConfig{Name: name, Role: "ingress", Local: addr, Credential: key})
		publisher.Targets = append(publisher.Targets, targetConfig{Name: name, Role: "backend", Local: startEcho(t), Credential: key})
	}
	for range 2 {
		addr := availableAddress(t)
		data, err := json.Marshal(multipath.ServerConfig{Listen: addr, TCPListen: addr, Pairs: pairs})
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "relay.json")
		require.NoError(t, os.WriteFile(path, data, 0600))
		relay, err := multipath.Listen(t.Context(), path)
		require.NoError(t, err)
		t.Cleanup(func() { relay.Close() })
		access.Relays = append(access.Relays, multipath.Relay{Endpoint: addr})
	}
	publisher.Relays = access.Relays
	targets, err := prepareConfig(t.Context(), file, publisher)
	require.NoError(t, err)
	require.NoError(t, (&generation{targets: targets}).start(t.Context()))
	data, err := marshalPanelConfig(file, access)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, data, 0600))
	return file, addresses
}

func checkEcho(t *testing.T, address string) {
	t.Helper()
	for _, network := range []string{"tcp4", "udp4"} {
		client, err := net.DialTimeout(network, address, time.Second)
		require.NoError(t, err)
		defer client.Close()
		require.NoError(t, client.SetDeadline(time.Now().Add(8*time.Second)))
		msg := network + " echo via " + address
		_, err = io.WriteString(client, msg)
		require.NoError(t, err)
		buf := make([]byte, len(msg))
		_, err = io.ReadFull(client, buf)
		require.NoError(t, err)
		require.Equal(t, msg, string(buf))
	}
}

func TestMacOSProxy(t *testing.T) {
	for _, mode := range []string{"run", "start"} {
		t.Run(mode, func(t *testing.T) {
			background := mode == "start"
			if background && os.Getenv("FRP_TEST_LAUNCHD") != "1" {
				t.Skip("set FRP_TEST_LAUNCHD=1 in a macOS login session")
			}
			file, addresses := echoProfile(t)
			exe, err := os.Executable()
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			cli := func(command string) *exec.Cmd {
				return exec.CommandContext(ctx, exe, command, "-c", file)
			}
			command := func(name string) string {
				t.Helper()
				out, err := cli(name).CombinedOutput()
				require.NoError(t, err, "%s: %s", name, out)
				return string(out)
			}
			pid := func() int {
				t.Helper()
				var status struct {
					PID        int
					Background bool
					Error      string
					Targets    []targetConfig
				}
				require.NoError(t, json.Unmarshal([]byte(command("status")), &status))
				require.Empty(t, status.Error)
				require.Equal(t, background, status.Background)
				require.Len(t, status.Targets, len(addresses))
				for i, target := range status.Targets {
					require.Equal(t, addresses[i], target.Local)
				}
				require.Positive(t, status.PID)
				return status.PID
			}
			command("check")
			agent, err := newLaunchAgent(file)
			require.NoError(t, err)
			if background {
				t.Cleanup(func() {
					cleanup, done := context.WithTimeout(context.Background(), 8*time.Second)
					defer done()
					if agent.loaded(cleanup) {
						require.NoError(t, agent.stop(cleanup))
					}
				})
			}
			// The second target's UDP bind fails after other listeners have opened.
			busy, err := net.ListenPacket("udp4", addresses[1])
			require.NoError(t, err)
			defer busy.Close()
			out, err := cli(mode).CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(out), addresses[1])
			require.NoError(t, busy.Close())
			require.False(t, agent.loaded(ctx))
			for _, addr := range addresses {
				tcp, udp := tcpAndUDP(t, addr)
				tcp.Close()
				udp.Close()
			}

			var child *exec.Cmd
			if background {
				output := command("start")
				for _, addr := range addresses {
					require.Contains(t, output, addr)
				}
			} else {
				child = cli("run")
				stdout, err := child.StdoutPipe()
				require.NoError(t, err)
				child.Stderr = os.Stderr
				require.NoError(t, child.Start())
				defer func() {
					if child.ProcessState == nil {
						_ = child.Process.Kill()
						_ = child.Wait()
					}
				}()
				s := bufio.NewScanner(stdout)
				for _, addr := range addresses {
					require.True(t, s.Scan())
					require.Contains(t, s.Text(), addr)
				}
			}
			original := pid()
			if !background && os.Getenv("FRP_TEST_LAUNCHD") == "1" {
				require.Error(t, cli("start").Run(), "start took over a foreground worker")
				command("stop")
				require.Equal(t, original, pid(), "stop affected the foreground worker")
			}
			for round := range 2 {
				if background && round == 1 {
					require.Contains(t, command("start"), addresses[0])
				}
				for _, addr := range addresses {
					checkEcho(t, addr)
				}
				require.Equal(t, original, pid(), "client exit or repeated start replaced the proxy")
			}
			if background {
				command("stop")
				require.False(t, agent.loaded(ctx))
			} else {
				require.NoError(t, child.Process.Signal(os.Interrupt))
				require.NoError(t, child.Wait())
			}
			for _, addr := range addresses {
				tcpAndUDP(t, addr)
			}
			require.Error(t, cli("status").Run())
		})
	}
}
