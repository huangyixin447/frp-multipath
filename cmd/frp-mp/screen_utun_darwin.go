//go:build darwin

package main

import (
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"regexp"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

var privateScreenRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
}

func isPrivateOrCGNAT(ip netip.Addr) bool {
	for _, p := range privateScreenRanges {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

func rejectRootCommand() error {
	if os.Geteuid() == 0 {
		return errors.New("请以普通用户运行，mac-screen 模式仅在创建临时接口时按需调用 sudo")
	}
	return nil
}

func openUTUN() (*os.File, string, error) {
	fd, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, 2)
	if err != nil {
		return nil, "", err
	}
	unix.CloseOnExec(fd)
	fail := func(e error) (*os.File, string, error) { _ = unix.Close(fd); return nil, "", e }
	var info unix.CtlInfo
	copy(info.Name[:], "com.apple.net.utun_control")
	if err = unix.IoctlCtlInfo(fd, &info); err != nil {
		return fail(err)
	}
	if err = unix.Connect(fd, &unix.SockaddrCtl{ID: info.Id}); err != nil {
		return fail(err)
	}
	name, err := unix.GetsockoptString(fd, 2, 2)
	if err != nil {
		return fail(err)
	}
	if !regexp.MustCompile(`^utun[0-9]+$`).MatchString(name) {
		return fail(errors.New("unexpected interface name"))
	}
	if err = unix.SetNonblock(fd, true); err != nil {
		return fail(err)
	}
	return os.NewFile(uintptr(fd), name), name, nil
}

func viaInterface(name string, target netip.Addr) bool {
	out, err := exec.Command("/sbin/route", "-n", "get", target.String()).Output()
	if err != nil {
		return false
	}
	return regexp.MustCompile(`(?m)^\s*interface:\s*` + regexp.QuoteMeta(name) + `\s*$`).Match(out)
}

// The sudo helper only creates an ephemeral utun interface and starts the
// unprivileged connect process with fd 3. No TOML, keys, or network traffic as root.
func provisionUTUN(args []string) error {
	flags := flag.NewFlagSet("screen-utun", flag.ContinueOnError)
	local := flags.String("local", "", "mac-screen target IPv4")
	peer := flags.String("peer", "", "mac-screen local peer IPv4")
	config := flags.String("config", "", "configuration file")
	target := flags.String("target", "", "target name")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *local == "" || *peer == "" || *config == "" || *target == "" {
		return errors.New("screen-utun 参数不完整")
	}
	uid, err := strconv.ParseUint(os.Getenv("SUDO_UID"), 10, 32)
	if os.Geteuid() != 0 || err != nil || uid == 0 {
		return errors.New("请使用普通用户执行 connect，由程序按需申请 sudo 创建临时接口")
	}
	u, err := user.LookupId(strconv.Itoa(int(uid)))
	if err != nil {
		return err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return err
	}
	localIP, err := netip.ParseAddr(*local)
	if err != nil || !localIP.Is4() || localIP.IsLoopback() || localIP.IsUnspecified() || !isPrivateOrCGNAT(localIP) {
		return fmt.Errorf("无效的 mac-screen 目标地址 %q", *local)
	}
	peerIP, err := netip.ParseAddr(*peer)
	if err != nil || !peerIP.Is4() || peerIP.IsLoopback() || peerIP.IsUnspecified() || !isPrivateOrCGNAT(peerIP) {
		return fmt.Errorf("无效的 mac-screen 对端地址 %q", *peer)
	}
	wantPeer, err := screenPeerIP(localIP)
	if err != nil || peerIP != wantPeer {
		return fmt.Errorf("mac-screen 对端地址不匹配：%s", peerIP)
	}
	if isLocalIPv4(localIP) || isLocalIPv4(peerIP) {
		return fmt.Errorf("屏幕共享专用地址 %s 已被占用，请先退出另一个连接", localIP)
	}
	dev, name, err := openUTUN()
	if err != nil {
		return fmt.Errorf("创建临时接口失败: %w", err)
	}
	defer dev.Close()
	fmt.Printf("配置临时接口 %s，仅指向 %s\n", name, localIP)
	if out, err := exec.Command("/sbin/ifconfig", name, "inet", peerIP.String(), localIP.String(), "netmask", "255.255.255.255", "mtu", "1420", "up").CombinedOutput(); err != nil {
		return fmt.Errorf("配置临时接口失败: %w %s", err, out)
	}
	if !viaInterface(name, localIP) {
		if err := exec.Command("/sbin/route", "-n", "add", "-host", localIP.String(), "-interface", name).Run(); err != nil || !viaInterface(name, localIP) {
			return errors.New("无法添加专用主机路由，已取消启动")
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "connect", "-c", *config, "-target", *target, "-utun-fd", "3")
	cmd.Env = []string{"HOME=" + u.HomeDir, "USER=" + u.Username, "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=zh_CN.UTF-8"}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{dev}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{uint32(gid)}},
	}
	signal.Ignore(os.Interrupt, syscall.SIGTERM)
	if err = cmd.Start(); err != nil {
		return err
	}
	_ = dev.Close()
	return cmd.Wait()
}
