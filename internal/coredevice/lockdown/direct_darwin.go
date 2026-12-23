//go:build darwin

package lockdown

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	"golang.org/x/sys/unix"
)

// IPV6_BOUND_IF from <netinet6/in6.h> on Darwin / iOS.
const ipv6BoundIf = 125

// DialDirect implements Variant 1 only:
// dual-stack AF_INET6 socket, IPV6_V6ONLY=0, IPV6_BOUND_IF=lo0,
// source bound to ::ffff:<en0 IPv4>, destination ::ffff:<en0 IPv4>:<port>.
func DialDirect(ctx context.Context, addr netip.Addr, port uint16) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mapped, err := ipv4Mapped(addr)
	if err != nil {
		return nil, err
	}
	lo0, err := net.InterfaceByName("lo0")
	if err != nil {
		return nil, E.Cause(err, "lockdown: look up lo0 interface")
	}
	fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM, 0)
	if err != nil {
		return nil, E.Cause(err, "lockdown: create AF_INET6 socket")
	}
	closed := false
	closeFD := func() {
		if !closed {
			closed = true
			_ = unix.Close(fd)
		}
	}
	defer func() {
		if !closed {
			closeFD()
		}
	}()

	unix.CloseOnExec(fd)
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_NOSIGPIPE, 1); err != nil {
		return nil, E.Cause(err, "lockdown: set SO_NOSIGPIPE")
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0); err != nil {
		return nil, E.Cause(err, "lockdown: set IPV6_V6ONLY=0")
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, ipv6BoundIf, lo0.Index); err != nil {
		return nil, E.Cause(err, "lockdown: set IPV6_BOUND_IF=lo0")
	}
	if err := unix.Bind(fd, &unix.SockaddrInet6{Port: 0, Addr: mapped}); err != nil {
		return nil, E.Cause(err, "lockdown: bind source address ::ffff:", addr)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, E.Cause(err, "lockdown: set O_NONBLOCK")
	}

	dest := &unix.SockaddrInet6{Port: int(port), Addr: mapped}
	err = unix.Connect(fd, dest)
	if err == unix.EINPROGRESS || err == unix.EWOULDBLOCK {
		if err = waitConnect(ctx, fd); err != nil {
			return nil, E.Cause(err, "lockdown: direct connect ::ffff:", addr, ":", port)
		}
	} else if err != nil {
		return nil, E.Cause(err, "lockdown: direct connect ::ffff:", addr, ":", port)
	}

	file := os.NewFile(uintptr(fd), fmt.Sprintf("lockdown-direct-%s:%d", addr, port))
	// Ownership of fd has transferred to file.
	closed = true
	conn, err := net.FileConn(file)
	_ = file.Close()
	if err != nil {
		return nil, E.Cause(err, "lockdown: wrap direct socket as net.Conn")
	}
	return conn, nil
}

func waitConnect(ctx context.Context, fd int) error {
	deadline, hasDeadline := ctx.Deadline()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		timeoutMs := 50
		if hasDeadline {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return context.DeadlineExceeded
			}
			if ms := int(remaining.Milliseconds()); ms < timeoutMs {
				timeoutMs = max(1, ms)
			}
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		n, err := unix.Poll(fds, timeoutMs)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		soErr, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		if err != nil {
			return err
		}
		if soErr != 0 {
			return unix.Errno(soErr)
		}
		return nil
	}
}
