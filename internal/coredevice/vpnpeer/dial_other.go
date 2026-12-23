//go:build !darwin

package vpnpeer

import (
	"context"
	"net"
	"net/netip"

	E "github.com/sagernet/sing/common/exceptions"
)

// Direct dialing relies on Darwin's IPV6_BOUND_IF and only exists on
// darwin (iOS/macOS); other platforms never produce direct candidates.
func dialDirect(ctx context.Context, address netip.AddrPort, source netip.Addr, variant DirectVariant) (net.Conn, error) {
	return nil, E.New("vpnpeer: direct dialing is only supported on darwin")
}
