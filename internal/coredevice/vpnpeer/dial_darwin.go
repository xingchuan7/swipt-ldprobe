package vpnpeer

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"time"

	E "github.com/sagernet/sing/common/exceptions"

	"golang.org/x/sys/unix"
)

// dialDirect reaches a service on this same device without a loopback VPN,
// using the ldprobe technique (zhosix/ldprobe, poc/LDProbe/ProbeApp.swift
// attempt()): a dual-stack IPv6 socket (IPV6_V6ONLY=0) bound to lo0 with
// IPV6_BOUND_IF, sourced from the IPv4-mapped form of a local non-loopback,
// non-point-to-point interface address (en0 Wi-Fi or bridge100 hotspot), and
// dialing the IPv4-mapped form of that same address. Binding to lo0 keeps the
// sandbox's localhost port deny from matching, while the peer still sees a
// non-loopback source address, which lockdownd's iOS 26.4+ peer check
// accepts.
//
// v2 note (ldprobe-v2 native socket): v1 used net.Dialer with a tcp6 network
// and an IPv4-mapped LocalAddr. Go's dialer may collapse an IPv4-mapped
// address to an AF_INET socket (or rewrite the local address), in which case
// IPV6_BOUND_IF never lands on a real AF_INET6 socket and the sandbox deny
// still matches. This version creates the socket with unix.Socket(AF_INET6)
// exactly like the Swift PoC and only hands the connected fd to net.FileConn
// at the end. Every failure names its stage (socket/setsockopt/bind/connect/
// select/so_error/fileconn) with the errno, so a probe failure in the log
// says where it died.
func dialDirect(ctx context.Context, address netip.AddrPort, source netip.Addr, variant DirectVariant) (net.Conn, error) {
	loopback, err := net.InterfaceByName("lo0")
	if err != nil {
		return nil, E.Cause(err, "ldprobe-v2 find lo0")
	}
	fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM, 0)
	if err != nil {
		return nil, E.Cause(err, "ldprobe-v2 socket(AF_INET6) variant=", variant)
	}
	// FileConn dups the fd; until then this function owns it.
	owned := true
	defer func() {
		if owned {
			_ = unix.Close(fd)
		}
	}()
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_NOSIGPIPE, 1); err != nil {
		return nil, E.Cause(err, "ldprobe-v2 setsockopt SO_NOSIGPIPE variant=", variant)
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0); err != nil {
		return nil, E.Cause(err, "ldprobe-v2 setsockopt IPV6_V6ONLY=0 variant=", variant)
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, loopback.Index); err != nil {
		return nil, E.Cause(err, "ldprobe-v2 setsockopt IPV6_BOUND_IF=lo0 variant=", variant)
	}
	if variant != VariantMappedDestNoSource {
		source16 := source.As16()
		if err := unix.Bind(fd, &unix.SockaddrInet6{Addr: source16}); err != nil {
			return nil, E.Cause(err, "ldprobe-v2 bind ::ffff:", source, " variant=", variant)
		}
	}
	destination := address.Addr().As16()
	if variant == VariantZeroDestBoundSource {
		// ::ffff:0.0.0.0
		destination = [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 0, 0, 0, 0}
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, E.Cause(err, "ldprobe-v2 setnonblock variant=", variant)
	}
	err = unix.Connect(fd, &unix.SockaddrInet6{Port: int(address.Port()), Addr: destination})
	if err != nil && !errors.Is(err, unix.EINPROGRESS) {
		return nil, E.Cause(err, "ldprobe-v2 connect ", address, " variant=", variant)
	}
	if err != nil {
		if err := waitWritable(ctx, fd); err != nil {
			return nil, E.Cause(err, "ldprobe-v2 connect wait ", address, " variant=", variant)
		}
		socketError, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		if err != nil {
			return nil, E.Cause(err, "ldprobe-v2 getsockopt SO_ERROR variant=", variant)
		}
		if socketError != 0 {
			return nil, E.Cause(unix.Errno(socketError), "ldprobe-v2 connect so_error ", address, " variant=", variant)
		}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		return nil, E.Cause(err, "ldprobe-v2 setblocking variant=", variant)
	}
	file := os.NewFile(uintptr(fd), "ldprobe-v2 direct "+address.String())
	conn, err := net.FileConn(file)
	// FileConn dup'd the fd on success and does not take ownership of file
	// either way; closing file closes our original fd.
	owned = false
	_ = file.Close()
	if err != nil {
		return nil, E.Cause(err, "ldprobe-v2 fileconn variant=", variant)
	}
	return conn, nil
}

// waitWritable waits for a non-blocking connect to finish, in short select
// slices so ctx cancellation and its deadline are honored. x/sys/unix has
// no Poll on darwin, so this uses Select with an FdSet.
func waitWritable(ctx context.Context, fd int) error {
	deadline, hasDeadline := ctx.Deadline()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		wait := 100 * time.Millisecond
		if hasDeadline {
			if remaining := time.Until(deadline); remaining <= 0 {
				return context.DeadlineExceeded
			} else if remaining < wait {
				wait = remaining
			}
		}
		var writeSet unix.FdSet
		writeSet.Set(fd)
		timeval := unix.NsecToTimeval(wait.Nanoseconds())
		ready, err := unix.Select(fd+1, nil, &writeSet, nil, &timeval)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return E.Cause(err, "select")
		}
		if ready > 0 {
			return nil
		}
	}
}
