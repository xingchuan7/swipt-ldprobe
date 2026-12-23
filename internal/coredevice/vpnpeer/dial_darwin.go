package vpnpeer

import (
	"context"
	"net"
	"net/netip"
	"syscall"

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
// accepts. unix.IPV6_BOUND_IF / unix.IPV6_V6ONLY are the x/sys/unix darwin
// constants for the Darwin netinet6/in6.h options of the same names.
func dialDirect(ctx context.Context, address netip.AddrPort, source netip.Addr) (net.Conn, error) {
	loopback, err := net.InterfaceByName("lo0")
	if err != nil {
		return nil, E.Cause(err, "vpnpeer: find lo0")
	}
	source16 := source.As16()
	destination16 := address.Addr().As16()
	dialer := net.Dialer{
		LocalAddr: &net.TCPAddr{IP: net.IP(source16[:])},
		Control: func(network, address string, raw syscall.RawConn) error {
			var controlErr error
			err := raw.Control(func(fd uintptr) {
				if controlErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0); controlErr != nil {
					return
				}
				controlErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, loopback.Index)
			})
			if err != nil {
				return err
			}
			return controlErr
		},
	}
	destination := netip.AddrPortFrom(netip.AddrFrom16(destination16), address.Port())
	return dialer.DialContext(ctx, "tcp6", destination.String())
}
