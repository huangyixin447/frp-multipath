package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/fatedier/frp/pkg/multipath"
	"github.com/pelletier/go-toml/v2"
)

type releaseConfig struct {
	Version int               `json:"version,omitempty" toml:"version,omitempty"`
	Relays  []multipath.Relay `json:"relays" toml:"relays"`
	CAFile  string            `json:"caFile,omitempty" toml:"caFile,omitempty"`
	CAPEM   string            `json:"caPem,omitempty" toml:"caPem,omitempty"`
	Log     endpointLogConfig `json:"log,omitempty" toml:"log,omitempty"`
	Targets []targetConfig    `json:"targets" toml:"targets"`
}
type endpointLogConfig struct {
	To string `json:"to,omitempty" toml:"to,omitempty"`
}

const (
	modeMacScreen           = "mac-screen"
	defaultMacScreenIngress = "10.77.61.1:5900"
	defaultMacScreenBackend = "127.0.0.1:5900"
)

type targetConfig struct {
	Name       string `json:"name" toml:"name"`
	Role       string `json:"role,omitempty" toml:"role,omitempty"`
	Mode       string `json:"mode,omitempty" toml:"mode,omitempty"`
	Local      string `json:"local,omitempty" toml:"local,omitempty"`
	LocalPort  int    `json:"localPort,omitempty" toml:"localPort,omitempty"`
	Peer       string `json:"peer,omitempty" toml:"peer,omitempty"`
	ProbeLocal string `json:"probeLocal,omitempty" toml:"probeLocal,omitempty"`
	CertFile   string `json:"certFile,omitempty" toml:"certFile,omitempty"`
	KeyFile    string `json:"keyFile,omitempty" toml:"keyFile,omitempty"`
	Credential string `json:"credential,omitempty" toml:"credential,omitempty"`
}

func readPanelConfig(path string) (releaseConfig, []byte, error) {
	var cfg releaseConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, nil, err
	}
	if isTOML(path) {
		err = toml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}))).DisallowUnknownFields().Decode(&cfg)
	} else {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err = dec.Decode(&cfg); err == nil && dec.Decode(new(any)) != io.EOF {
			err = errors.New("配置文件包含多余内容")
		}
	}
	if err != nil {
		return cfg, data, err
	}
	for i, relay := range cfg.Relays {
		cfg.Relays[i], err = relay.Normalize()
		if err != nil {
			return cfg, data, fmt.Errorf("relays[%d]: %w", i+1, err)
		}
	}
	return cfg, data, nil
}

func isTOML(path string) bool { return strings.EqualFold(filepath.Ext(path), ".toml") }

func adjacentConfig(exe string) string {
	path := strings.TrimSuffix(exe, filepath.Ext(exe)) + ".toml"
	if _, err := os.Stat(path); os.IsNotExist(err) {
		legacy := filepath.Join(filepath.Dir(exe), "config.json")
		if _, err := os.Stat(legacy); err == nil {
			return legacy
		}
	}
	return path
}

func marshalPanelConfig(path string, cfg releaseConfig) ([]byte, error) {
	if isTOML(path) {
		cfg.Relays = slices.Clone(cfg.Relays)
		for i, relay := range cfg.Relays {
			relay, err := relay.Normalize()
			if err != nil {
				return nil, err
			}
			if relay.Address != "" && relay.Address == relay.TCPAddress {
				relay.Endpoint, relay.TCPAddress = relay.Address, ""
			} else {
				relay.UDPAddress = relay.Address
			}
			relay.Address = ""
			cfg.Relays[i] = relay
		}
		return toml.Marshal(cfg)
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	return append(b, '\n'), err
}

func validAddress(s string, loopback bool) error {
	host, p, err := net.SplitHostPort(s)
	port, e := strconv.Atoi(p)
	if err != nil || host == "" || e != nil || port < 1 || port > 65535 || strings.ContainsAny(host, " \t\r\n") {
		return fmt.Errorf("无效的主机和端口 %q", s)
	}
	if loopback && !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("本机端口只允许数值回环地址 %q", s)
	}
	return nil
}
func validBackendAddress(address string) error {
	if err := validAddress(address, false); err != nil {
		return err
	}
	host, _, _ := net.SplitHostPort(address)
	if net.ParseIP(host).IsUnspecified() {
		return errors.New("发布端必须填写具体的后端地址")
	}
	return nil
}

func roleForExecutable(exe string) string {
	switch strings.TrimSuffix(strings.ToLower(filepath.Base(exe)), ".exe") {
	case "frpc", "frpc-multipath":
		return "backend"
	case "frpc-access", "rdp-race":
		return "ingress"
	}
	return ""
}

func executableRole() string {
	exe, _ := os.Executable()
	return roleForExecutable(exe)
}

func resolveLayout(cfg releaseConfig, defaultRole string) (releaseConfig, error) {
	cfg.Relays = slices.Clone(cfg.Relays)
	for i, relay := range cfg.Relays {
		r, err := relay.Normalize()
		if err != nil {
			return releaseConfig{}, fmt.Errorf("relays[%d]: %w", i+1, err)
		}
		if r.Name == "" {
			r.Name = r.Address
		}
		cfg.Relays[i] = r
	}
	cfg.Targets = slices.Clone(cfg.Targets)
	for i := range cfg.Targets {
		target := &cfg.Targets[i]
		if target.Role == "" {
			target.Role = defaultRole
		}
		if target.Role == "" {
			return releaseConfig{}, fmt.Errorf("%s: 无法从程序名判断角色，请填写 role", target.Name)
		}
		if target.Mode == modeMacScreen && target.Local == "" && target.LocalPort == 0 {
			if target.Role == "backend" {
				target.Local = defaultMacScreenBackend
			} else if target.Role == "ingress" {
				target.Local = defaultMacScreenIngress
			}
		}
		if target.LocalPort != 0 {
			if target.Local != "" || target.LocalPort < 1 || target.LocalPort > 65535 {
				return releaseConfig{}, fmt.Errorf("%s: 请填写 local 或 1–65535 的 localPort，二选一", target.Name)
			}
			target.Local = net.JoinHostPort("127.0.0.1", strconv.Itoa(target.LocalPort))
			target.LocalPort = 0
		}
	}
	return cfg, validateLayout(cfg)
}

func validateLayout(cfg releaseConfig) error {
	if cfg.Version != 0 && cfg.Version != 1 {
		return fmt.Errorf("不支持的配置版本 %d", cfg.Version)
	}
	if len(cfg.Targets) == 0 || len(cfg.Relays) == 0 {
		return errors.New("请填写至少一个目标和一台 frps")
	}
	if cfg.Log.To != "" && !strings.EqualFold(filepath.Ext(cfg.Log.To), ".log") {
		return errors.New("log.to 必须指向扩展名为 .log 的文件")
	}
	if cfg.CAFile != "" && cfg.CAPEM != "" {
		return errors.New("caFile 和 caPem 请选择一项")
	}
	names := map[string]bool{}
	hosts := map[string]bool{}
	for _, r := range cfg.Relays {
		if r.Name == "" || strings.Contains(r.Name, "/") || names[r.Name] {
			return fmt.Errorf("中继名重复或为空：%q", r.Name)
		}
		names[r.Name] = true
		for _, x := range []struct{ p, a string }{{"quic", r.Address}, {"tcp", r.TCPAddress}} {
			if x.p == "tcp" && x.a == "" {
				continue
			}
			if err := validAddress(x.a, false); err != nil {
				return err
			}
			key := x.p + "/" + strings.ToLower(x.a)
			if hosts[key] {
				return fmt.Errorf("重复的中继地址 %s", x.a)
			}
			hosts[key] = true
		}
	}
	locals := map[string]bool{}
	targets := map[string]bool{}
	credentials := map[string]bool{}
	for _, t := range cfg.Targets {
		if t.Name == "" || targets[t.Name] || (t.Role != "ingress" && t.Role != "backend") {
			return fmt.Errorf("目标名称或角色无效：%q", t.Name)
		}
		if t.Mode != "" && t.Mode != modeMacScreen {
			return fmt.Errorf("%s: 不支持的模式 %q", t.Name, t.Mode)
		}
		if t.Peer != "" && (t.Mode != modeMacScreen || t.Role != "backend") {
			return fmt.Errorf("%s: peer 仅用于 mac-screen 发布端", t.Name)
		}
		targets[t.Name] = true
		if t.Credential != "" {
			if err := multipath.ValidateCredential(t.Name, t.Credential); err != nil {
				return fmt.Errorf("%s: %w", t.Name, err)
			}
			if t.CertFile != "" || t.KeyFile != "" || credentials[t.Credential] {
				return fmt.Errorf("%s: 请为每个目标设置独立的共享密钥", t.Name)
			}
			credentials[t.Credential] = true
		} else if t.CertFile == "" || t.KeyFile == "" || cfg.CAFile == "" {
			return fmt.Errorf("%s: 请在目标中填写 credential", t.Name)
		}
		if cfg.CAFile != "" || cfg.CAPEM != "" {
			for _, r := range cfg.Relays {
				if r.ServerName == "" {
					return fmt.Errorf("%s: 使用 CA 时中继必须填写 serverName", r.Name)
				}
			}
		}
		if t.Mode == modeMacScreen {
			if t.ProbeLocal != "" {
				return fmt.Errorf("%s: mac-screen 模式不支持 probeLocal", t.Name)
			}
			localIP, port, err := parseIPv4HostPort(t.Local)
			if err != nil {
				return fmt.Errorf("%s: %w", t.Name, err)
			}
			if port > 65533 {
				return fmt.Errorf("%s: mac-screen 端口不能超过 65533", t.Name)
			}
			if t.Role == "backend" {
				if localIP.IsUnspecified() {
					return fmt.Errorf("%s: 发布端必须填写具体的后端地址", t.Name)
				}
				if t.Peer != "" {
					peerIP, err := netip.ParseAddr(t.Peer)
					if err != nil || !peerIP.Is4() || peerIP.IsUnspecified() || peerIP == localIP {
						return fmt.Errorf("%s: 无效的 peer IPv4 地址 %q", t.Name, t.Peer)
					}
				}
			} else {
				if localIP.IsLoopback() || localIP.IsUnspecified() {
					return fmt.Errorf("%s: mac-screen 访问端不能使用回环或未指定地址 %s", t.Name, localIP)
				}
				if _, err := screenPeerIP(localIP); err != nil {
					return fmt.Errorf("%s: %w", t.Name, err)
				}
				normalized := netip.AddrPortFrom(localIP, uint16(port)).String()
				if locals[normalized] {
					return fmt.Errorf("监听地址重复 %s", t.Local)
				}
				locals[normalized] = true
			}
			continue
		}
		if t.Role == "backend" {
			if err := validBackendAddress(t.Local); err != nil {
				return fmt.Errorf("%s: %w", t.Name, err)
			}
			if t.ProbeLocal != "" {
				return errors.New("只有访问端可设置回显诊断入口")
			}
		}
		if t.Role == "ingress" {
			if t.Local == "" {
				return fmt.Errorf("%s: 请填写 local 或 localPort", t.Name)
			}
			for _, addr := range []string{t.Local, t.ProbeLocal} {
				if addr == "" {
					continue
				}
				if err := validAddress(addr, true); err != nil {
					return err
				}
				normalized, _ := net.ResolveTCPAddr("tcp", addr)
				if locals[normalized.String()] {
					return fmt.Errorf("监听地址重复 %s", addr)
				}
				locals[normalized.String()] = true
			}
		}
	}
	return nil
}
func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".frp-write-*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return commitConfig(name, path)
}
func savePanelConfig(path string, initial []byte, next releaseConfig) error {
	if _, err := resolveLayout(next, executableRole()); err != nil {
		return err
	}
	unlock, err := exclusiveLock(path + ".edit.lock")
	if err != nil {
		return err
	}
	defer unlock()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if !bytes.Equal(initial, data) {
		return errors.New("配置已由其他窗口修改，请重新打开设置")
	}
	b, err := marshalPanelConfig(path, next)
	if err != nil {
		return err
	}
	return writeAtomic(path, b)
}
