//go:build !darwin

package lockdown

import (
	"context"
	"net"
	"net/netip"

	E "github.com/sagernet/sing/common/exceptions"
)

func DialDirect(ctx context.Context, addr netip.Addr, port uint16) (net.Conn, error) {
	return nil, E.New("lockdown: direct loopback dial is only supported on Darwin/iOS")
}
