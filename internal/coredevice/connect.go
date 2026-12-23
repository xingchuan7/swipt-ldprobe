package coredevice

import (
	"context"
	"net"
	"net/netip"
	"strings"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	"github.com/swipt-automation/swipt/internal/coredevice/lockdown"
	"github.com/swipt-automation/swipt/internal/coredevice/pairing"
	"github.com/swipt-automation/swipt/internal/coredevice/tlspsk"
	"github.com/swipt-automation/swipt/internal/coredevice/tunnel"
	"github.com/swipt-automation/swipt/internal/coredevice/vpnpeer"

	"github.com/google/uuid"
)

// vphone guests are built with chip ID 0xFE01, which their UDID starts with
// (vphone-cli 8c3630c7, Research/Guest/xcode_install_signature_gate.md).
func IsGuest(udid string) bool {
	return strings.HasPrefix(udid, "0000FE01-")
}

func tunnelMTU(udid string) int {
	if IsGuest(udid) {
		return tunnel.GuestMTU
	}
	return tunnel.DefaultMTU
}

type RemotePairingOptions struct {
	Address netip.AddrPort
	// Peer, when direct, makes both dials use the ldprobe direct dial
	// (see vpnpeer.Dial) instead of a plain dial through a loopback VPN.
	Peer   vpnpeer.Peer
	Record *pairing.Record
	Logger logger.ContextLogger
}

var ErrLoopbackAddress = E.New("remote pairing through a loopback address is refused: " +
	"it leaves the device's remotepairingd unable to set up tunnels until Developer Mode is turned off and on again; " +
	"use the VPN's loopback address (such as 10.7.0.1) instead")

// requiredServices must be present in the RSD handshake for a direct
// connection to count as healthy (ldprobe-v3). The probe only proves TCP
// reachability; a variant that leaves remotepairingd seeing a loopback
// source can still connect yet come up degraded, which surfaces later as
// Swiplet JS errors. Display/HID services are only logged, not required:
// they may legitimately appear after the disk image mounts.
var requiredServices = []string{
	"com.apple.accessibility.axAuditDaemon.remoteAXService",
	"com.apple.coredevice.appservice",
}

func ConnectRemotePairing(ctx context.Context, options RemotePairingOptions) (*Device, error) {
	if address := options.Address.Addr().Unmap(); address.IsLoopback() || address.IsUnspecified() {
		return nil, ErrLoopbackAddress
	}
	if options.Logger == nil {
		options.Logger = logger.NOP()
	}
	if !options.Peer.Direct {
		return connectRemotePairing(ctx, options)
	}
	// Direct: try the probe's variant first, then the remaining shapes in
	// preference order. A failed or degraded attempt falls through to the
	// next variant instead of pinning the probe winner (ldprobe-v3).
	var lastErr error
	var degraded *Device
	for _, variant := range vpnpeer.Variants(options.Peer.Variant) {
		attempt := options
		attempt.Peer.Variant = variant
		device, err := connectRemotePairing(ctx, attempt)
		if err != nil {
			options.Logger.Warn("ldprobe-v3 remote pairing variant ", variant, " failed: ", err)
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		var missing []string
		for _, name := range requiredServices {
			if !device.HasService(name) {
				missing = append(missing, name)
			}
		}
		options.Logger.Info("ldprobe-v3 remote pairing variant ", variant, " connected, services: ", len(device.services),
			", display: ", device.HasService("com.apple.coredevice.displayservice"),
			", hid: ", device.HasService("com.apple.coredevice.hid.universalhidservice") || device.HasService("com.apple.coredevice.hid.indigo"),
			", missing required: ", missing)
		if len(missing) == 0 {
			if degraded != nil {
				degraded.Close()
			}
			return device, nil
		}
		if degraded == nil {
			degraded = device
		} else {
			device.Close()
		}
		lastErr = E.New("ldprobe-v3 variant ", variant, " connected without required services ", missing)
	}
	if degraded != nil {
		// No variant came up complete; keep the first degraded connection
		// rather than failing outright (no worse than v2 behaviour).
		options.Logger.Warn("ldprobe-v3 accepting degraded direct connection: ", lastErr)
		return degraded, nil
	}
	return nil, lastErr
}

func connectRemotePairing(ctx context.Context, options RemotePairingOptions) (*Device, error) {
	conn, err := vpnpeer.Dial(ctx, options.Address, options.Peer)
	if err != nil {
		return nil, E.Cause(err, "connect to remote pairing")
	}
	session, err := pairing.Verify(ctx, conn, options.Record, options.Logger)
	if err != nil {
		return nil, err
	}
	port, err := session.CreateListener(ctx)
	if err != nil {
		session.Close()
		return nil, err
	}
	options.Logger.Debug("remote pairing listener: ", port)
	tunnelConn, err := vpnpeer.Dial(ctx, netip.AddrPortFrom(options.Address.Addr(), port), options.Peer)
	if err != nil {
		session.Close()
		return nil, E.Cause(err, "connect to tunnel port")
	}
	secureConn, err := tlspsk.Client(ctx, tunnelConn, session.Key())
	if err != nil {
		session.Close()
		return nil, E.Cause(err, "tunnel TLS")
	}
	tun, err := tunnel.Open(ctx, secureConn, tunnelMTU(options.Record.DeviceUDID), options.Logger)
	if err != nil {
		session.Close()
		return nil, err
	}
	return newDevice(ctx, tun, session, handshakeIdentity(options.Record.Identifier), options.Logger)
}

type LockdownOptions struct {
	Address netip.Addr
	// Peer, when direct and Dial is nil, makes the dials (heartbeat
	// included) use the ldprobe direct dial instead of a plain dial.
	Peer   vpnpeer.Peer
	Dial   lockdown.Dialer
	Record *lockdown.PairRecord
	Logger logger.ContextLogger
}

func ConnectLockdown(ctx context.Context, options LockdownOptions) (*Device, error) {
	if options.Logger == nil {
		options.Logger = logger.NOP()
	}
	dial := options.Dial
	var session controlSession
	if dial == nil {
		dial = func(ctx context.Context, port uint16) (net.Conn, error) {
			return vpnpeer.Dial(ctx, netip.AddrPortFrom(options.Address, port), options.Peer)
		}
		// macOS usbmuxd answers the heartbeat of the devices it reaches over
		// the network, and that also kept a direct connection with the same
		// pair record open (iOS 18.6.2 22G100).
		heartbeat, err := lockdown.StartHeartbeat(ctx, options.Record, dial, options.Logger)
		if err != nil {
			return nil, E.Cause(err, "start lockdown heartbeat")
		}
		session = heartbeat
	}
	conn, err := lockdown.DialService(ctx, options.Record, dial, lockdown.CoreDeviceProxy, options.Logger)
	var tun *tunnel.Tunnel
	if err == nil {
		tun, err = tunnel.Open(ctx, conn, tunnelMTU(options.Record.UDID), options.Logger)
	}
	if err != nil {
		if session != nil {
			session.Close()
		}
		return nil, err
	}
	return newDevice(ctx, tun, session, handshakeIdentity(options.Record.HostID), options.Logger)
}

// pymobiledevice3 sends a stable host UUID in RSD handshakes
// (pymobiledevice3 9c33842, pymobiledevice3/remote/remotexpc.py:82-110).
func handshakeIdentity(name string) uuid.UUID {
	identity, err := uuid.Parse(name)
	if err != nil {
		identity = uuid.NewSHA1(uuid.NameSpaceOID, []byte("swipt:"+name))
	}
	return identity
}
