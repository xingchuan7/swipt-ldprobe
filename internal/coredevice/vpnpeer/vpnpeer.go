package vpnpeer

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
)

// LocalDevVPN defaults its peer address to 10.7.0.1/32; StosVPN defaults
// tunnelFakeIp to 10.7.0.1 (LocalDevVPN af3fd69,
// LocalDevVPN/Constants.swift:16; StosVPN 010bc14,
// TunnelProv/PacketTunnelProvider.swift:12).
var fixedAddress = netip.AddrFrom4([4]byte{10, 7, 0, 1})

const answerLimit = time.Second

// directAnswerLimit bounds one direct variant group in Find. Variants are
// tried sequentially in preference order (ldprobe-v4), never raced: in v2
// the fastest variant won the probe, and the zero-dest / no-source shapes
// can win while leaving remotepairingd seeing a loopback source, which
// degrades the tunnel (skip-ads then fails with a JS error while the VPN
// path works). A working direct dial answers in milliseconds; 800ms per
// variant keeps the VPN fallback prompt when there is no Wi-Fi.
const directAnswerLimit = 800 * time.Millisecond

// vpnFirstLimit bounds the VPN-first probe in Find (ldprobe-v4). A live
// loopback VPN answers in milliseconds; 400ms keeps the direct fallback
// prompt when no VPN is up.
const vpnFirstLimit = 400 * time.Millisecond

// DirectVariant is one ldprobe dial shape. The PoC exercises all three
// against lockdownd. Find probes them sequentially in preference order and
// pins the first that loops back in Peer.Variant; ConnectRemotePairing may
// still fall through to the remaining variants if the formal connection
// fails or comes up degraded (ldprobe-v4).
type DirectVariant int

const (
	// VariantMappedDestBoundSource dials ::ffff:<en0> with the source
	// bound to ::ffff:<en0>.
	VariantMappedDestBoundSource DirectVariant = iota
	// VariantZeroDestBoundSource dials ::ffff:0.0.0.0 with the source
	// bound to ::ffff:<en0>.
	VariantZeroDestBoundSource
	// VariantMappedDestNoSource dials ::ffff:<en0> without binding a
	// source (the kernel picks one; with IPV6_BOUND_IF=lo0 that is a
	// loopback source, which the PoC also saw reach lockdownd).
	VariantMappedDestNoSource
)

func (v DirectVariant) String() string {
	switch v {
	case VariantMappedDestBoundSource:
		return "mapped-dest+bound-source"
	case VariantZeroDestBoundSource:
		return "zero-dest+bound-source"
	case VariantMappedDestNoSource:
		return "mapped-dest+no-source"
	default:
		return "unknown-variant"
	}
}

// Only the mapped-dest+bound-source shape is probed (ldprobe-v4). The
// zero-dest and no-source shapes can leave remotepairingd seeing a
// loopback source; per ErrLoopbackAddress that poisons tunnel setup
// persistently, until Developer Mode is turned off and on again --
// which matches v2/v3 leaving even the VPN path broken after reboot.
// Never probe or connect with those shapes again.
var directVariants = []DirectVariant{
	VariantMappedDestBoundSource,
}

// Variants returns the direct dial shapes in preference order, starting
// with preferred and wrapping around, for sequential retry.
func Variants(preferred DirectVariant) []DirectVariant {
	start := slices.Index(directVariants, preferred)
	if start < 0 {
		start = 0
	}
	result := make([]DirectVariant, 0, len(directVariants))
	for offset := range directVariants {
		result = append(result, directVariants[(start+offset)%len(directVariants)])
	}
	return result
}

type tunnel struct {
	gateways     []netip.Addr
	destinations []netip.Addr
	peers        []netip.Addr
}

// candidate is one address that might loop back to this device. Direct
// candidates are this device's own en0/bridge* IPv4 addresses, reached with
// the ldprobe dial (see dial_darwin.go) and needing no loopback VPN; the
// rest are VPN peer addresses reached with a plain dial.
type candidate struct {
	address netip.Addr
	direct  bool
	variant DirectVariant
}

// SideStore minimuxer takes utun interfaces that have IPv4 addresses, sorted
// by name, then tries route gateways, route destinations and point-to-point
// peers, in that order (minimuxer 12be70d,
// Sources/Services/DeviceConnectionManager.swift:206-214, 260-283).
// Direct candidates come first and are tried before the VPN candidates, so a
// working direct path wins even when a loopback VPN is also up; the VPN
// candidates remain as fallback.
func candidates(allowLocal bool) ([]candidate, error) {
	if allowLocal {
		if addresses := guestAddresses(); len(addresses) > 0 {
			result := make([]candidate, len(addresses))
			for index, address := range addresses {
				result[index] = candidate{address: address}
			}
			return result, nil
		}
	}
	tunnels, local, direct, err := scan()
	var result []candidate
	seenDirect := map[netip.Addr]bool{}
	for _, address := range direct {
		if seenDirect[address] {
			continue
		}
		seenDirect[address] = true
		for _, variant := range directVariants {
			result = append(result, candidate{address: address, direct: true, variant: variant})
		}
	}
	add := func(address netip.Addr) {
		if address.IsUnspecified() || address.IsLoopback() || address.IsMulticast() ||
			address == netip.AddrFrom4([4]byte{255, 255, 255, 255}) ||
			slices.Contains(local, address) ||
			slices.ContainsFunc(result, func(it candidate) bool { return it.address == address }) {
			return
		}
		result = append(result, candidate{address: address})
	}
	for _, tunnel := range tunnels {
		for _, list := range [][]netip.Addr{tunnel.gateways, tunnel.destinations, tunnel.peers} {
			for _, address := range list {
				add(address)
			}
		}
	}
	add(fixedAddress)
	return result, err
}

type Peer struct {
	Address      netip.Addr
	LocalNetwork bool
	// Direct marks a peer reached through this device's own interface
	// address with the ldprobe dial instead of a loopback VPN. Source is
	// the local interface address to bind as the dial source; it equals
	// Address for direct peers.
	Direct bool
	Source netip.Addr
	// Variant is the first direct dial shape that passed the Find probe;
	// Dial reuses it, and formal connects may retry the rest in order.
	Variant DirectVariant
}

func (p Peer) candidate() candidate {
	return candidate{address: p.Address, direct: p.Direct, variant: p.Variant}
}

// Dial connects to address on the peer, using the ldprobe dial when the peer
// is direct and a plain dial otherwise.
func Dial(ctx context.Context, address netip.AddrPort, peer Peer) (net.Conn, error) {
	if peer.Direct {
		source := peer.Source
		if !source.IsValid() {
			source = peer.Address
		}
		return dialDirect(ctx, address, source, peer.Variant)
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, "tcp", address.String())
}

func Find(ctx context.Context, port uint16, allowLocal bool) (Peer, error) {
	found, scanErr := candidates(allowLocal)
	if len(found) == 0 {
		return Peer{}, E.Errors(E.New("vpnpeer: no address to try"), scanErr)
	}
	var direct, vpn []candidate
	for _, it := range found {
		if it.direct {
			direct = append(direct, it)
		} else {
			vpn = append(vpn, it)
		}
	}
	// ldprobe-v4: a working loopback VPN wins over direct. In v3 the
	// sequential direct probe reliably "succeeded" (TCP reachability
	// only) whenever Wi-Fi was up, hijacking connections that would have
	// taken the known-good VPN path (10.7.0.1) and landing on the
	// degraded direct tunnel instead -- opening LocalDevVPN no longer
	// helped. Probe the VPN candidates first with a short budget; only
	// when no loopback VPN answers do we try direct. With the VPN off
	// this costs one short probe timeout per connect.
	if len(vpn) > 0 && len(direct) > 0 {
		if peer, err := loopBack(ctx, vpn, port, scanErr, vpnFirstLimit); err == nil {
			return peer, nil
		} else if ctx.Err() != nil {
			return Peer{}, err
		}
	}
	if len(direct) > 0 {
		// Sequential by variant, preference first: only the
		// mapped-dest+bound-source shape guarantees remotepairingd sees a
		// non-loopback source, so it must win whenever it works at all,
		// not whenever it happens to be fastest.
		var directErr error
		for _, variant := range directVariants {
			var group []candidate
			for _, it := range direct {
				if it.variant == variant {
					group = append(group, it)
				}
			}
			if len(group) == 0 {
				continue
			}
			peer, err := loopBack(ctx, group, port, scanErr, directAnswerLimit)
			if err == nil {
				return peer, nil
			}
			directErr = err
			if ctx.Err() != nil {
				return Peer{}, err
			}
		}
		if len(vpn) == 0 {
			return Peer{}, directErr
		}
	}
	return loopBack(ctx, vpn, port, scanErr, answerLimit)
}

func Check(ctx context.Context, peer Peer, port uint16) error {
	limit := answerLimit
	if peer.Direct {
		limit = directAnswerLimit
	}
	_, err := loopBack(ctx, []candidate{peer.candidate()}, port, nil, limit)
	return err
}

func loopBack(ctx context.Context, addresses []candidate, port uint16, scanErr error, limit time.Duration) (Peer, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", ":0")
	if err != nil {
		return Peer{}, E.Cause(err, "vpnpeer: listen for the loopback")
	}
	defer listener.Close()
	loopbackPort := M.AddrPortFromNet(listener.Addr()).Port()
	tokens := make([][16]byte, len(addresses))
	for index := range tokens {
		rand.Read(tokens[index][:])
	}
	type arrival struct {
		index int
		local netip.Addr
	}
	arrivals := make(chan arrival)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetReadDeadline(deadline)
				var token [16]byte
				if _, err := io.ReadFull(conn, token[:]); err != nil {
					return
				}
				index := slices.Index(tokens, token)
				if index < 0 {
					return
				}
				select {
				case arrivals <- arrival{index: index, local: M.AddrPortFromNet(conn.LocalAddr()).Addr().Unmap()}:
				case <-ctx.Done():
				}
			}()
		}
	}()
	type failure struct {
		index int
		err   error
	}
	failures := make(chan failure, len(addresses))
	for index, it := range addresses {
		go func() {
			peer := Peer{Address: it.address, Direct: it.direct, Source: it.address, Variant: it.variant}
			conn, err := Dial(ctx, netip.AddrPortFrom(it.address, port), peer)
			if err == nil {
				_ = conn.Close()
				conn, err = Dial(ctx, netip.AddrPortFrom(it.address, loopbackPort), peer)
			}
			if err == nil {
				_, err = conn.Write(tokens[index][:])
				_ = conn.Close()
			}
			if err != nil {
				failures <- failure{index: index, err: err}
			}
		}()
	}
	errs := make([]error, len(addresses))
wait:
	for range addresses {
		select {
		case failure := <-failures:
			errs[failure.index] = failure.err
		case arrival := <-arrivals:
			it := addresses[arrival.index]
			return Peer{
				Address:      it.address,
				LocalNetwork: it.address != arrival.local && onLocalNetwork(arrival.local),
				Direct:       it.direct,
				Source:       it.address,
				Variant:      it.variant,
			}, nil
		case <-ctx.Done():
			errs = append(errs, ctx.Err())
			break wait
		}
	}
	names := make([]string, len(addresses))
	for index, it := range addresses {
		names[index] = it.address.String()
		if it.direct {
			names[index] += " (direct " + it.variant.String() + ")"
		}
	}
	return Peer{}, E.Cause(E.Errors(append(errs, scanErr)...), "none of the addresses ", strings.Join(names, ", "), " loops back to port ", port)
}
