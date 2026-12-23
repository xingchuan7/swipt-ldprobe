package lockdown

import (
	"context"
	"net"
	"net/netip"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
)

const directCheckTimeout = time.Second

// DirectAddress returns the non-loopback IPv4 address on Wi-Fi interface en0.
func DirectAddress() (netip.Addr, error) {
	iface, err := net.InterfaceByName("en0")
	if err != nil {
		return netip.Addr{}, E.Cause(err, "lockdown: look up en0 interface (Wi-Fi required)")
	}
	if iface.Flags&net.FlagUp == 0 {
		return netip.Addr{}, E.New("lockdown: en0 interface is down (Wi-Fi required)")
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return netip.Addr{}, E.Cause(err, "lockdown: list en0 addresses")
	}
	for _, raw := range addrs {
		var ip net.IP
		switch value := raw.(type) {
		case *net.IPNet:
			ip = value.IP
		case *net.IPAddr:
			ip = value.IP
		}
		if ip == nil {
			continue
		}
		parsed, ok := netip.AddrFromSlice(ip)
		if !ok {
			continue
		}
		parsed = parsed.Unmap()
		if !parsed.Is4() || parsed.IsLoopback() || parsed.IsUnspecified() || parsed.IsLinkLocalUnicast() {
			continue
		}
		return parsed, nil
	}
	return netip.Addr{}, E.New("lockdown: en0 has no usable IPv4 address (Wi-Fi required)")
}

// ipv4Mapped encodes a non-loopback, non-unspecified IPv4 address into ::ffff:<ipv4>.
// Variant 1 forbids ::ffff:0.0.0.0 and loopback addresses.
func ipv4Mapped(addr netip.Addr) ([16]byte, error) {
	addr = addr.Unmap()
	if !addr.Is4() {
		return [16]byte{}, E.New("lockdown: direct dial requires an IPv4 address")
	}
	if addr.IsUnspecified() || addr.IsLoopback() {
		return [16]byte{}, E.New("lockdown: direct dial refuses unspecified or loopback address ", addr)
	}
	v4 := addr.As4()
	return [16]byte{
		0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0xff, 0xff,
		v4[0], v4[1], v4[2], v4[3],
	}, nil
}

// DirectDialer returns a Variant-1 direct dialer bound to the given en0 IPv4 address.
func DirectDialer(addr netip.Addr) Dialer {
	return func(ctx context.Context, port uint16) (net.Conn, error) {
		return DialDirect(ctx, addr, port)
	}
}

// CheckDirect verifies that the direct lockdown endpoint is reachable via Variant 1.
func CheckDirect(ctx context.Context, addr netip.Addr, port uint16) error {
	checkCtx, cancel := context.WithTimeout(ctx, directCheckTimeout)
	defer cancel()
	conn, err := DialDirect(checkCtx, addr, port)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}
