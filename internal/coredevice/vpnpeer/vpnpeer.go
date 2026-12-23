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
	for _, address := range direct {
		if !slices.ContainsFunc(result, func(it candidate) bool { return it.address == address }) {
			result = append(result, candidate{address: address, direct: true})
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
}

func (p Peer) candidate() candidate {
	return candidate{address: p.Address, direct: p.Direct}
}

// Dial connects to address on the peer, using the ldprobe dial when the peer
// is direct and a plain dial otherwise.
func Dial(ctx context.Context, address netip.AddrPort, peer Peer) (net.Conn, error) {
	if peer.Direct {
		source := peer.Source
		if !source.IsValid() {
			source = peer.Address
		}
		return dialDirect(ctx, address, source)
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, "tcp", address.String())
}

func Find(ctx context.Context, port uint16, allowLocal bool) (Peer, error) {
	found, scanErr := candidates(allowLocal)
	if len(found) == 0 {
		return Peer{}, E.Errors(E.New("vpnpeer: no address to try"), scanErr)
	}
	// Direct candidates first: only fall through to the VPN candidates when
	// no direct candidate loops back.
	var direct, vpn []candidate
	for _, it := range found {
		if it.direct {
			direct = append(direct, it)
		} else {
			vpn = append(vpn, it)
		}
	}
	if len(direct) > 0 {
		if peer, err := loopBack(ctx, direct, port, scanErr); err == nil {
			return peer, nil
		} else if len(vpn) == 0 || ctx.Err() != nil {
			return Peer{}, err
		}
	}
	return loopBack(ctx, vpn, port, scanErr)
}

func Check(ctx context.Context, peer Peer, port uint16) error {
	_, err := loopBack(ctx, []candidate{peer.candidate()}, port, nil)
	return err
}

func loopBack(ctx context.Context, addresses []candidate, port uint16, scanErr error) (Peer, error) {
	ctx, cancel := context.WithTimeout(ctx, answerLimit)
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
			peer := Peer{Address: it.address, Direct: it.direct, Source: it.address}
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
			names[index] += " (direct)"
		}
	}
	return Peer{}, E.Cause(E.Errors(append(errs, scanErr)...), "none of the addresses ", strings.Join(names, ", "), " loops back to port ", port)
}
