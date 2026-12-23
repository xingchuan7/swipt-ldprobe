package coredevice

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"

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
// connection to count as healthy (ldprobe-v4). These are the services the
// skip-ads Swiplet actually depends on before the disk image mounts:
// accessibility (find/tap), appservice (app events/list) and deviceinfo
// (device.info). The probe only proves TCP reachability; a variant that
// leaves remotepairingd seeing a loopback source can still connect yet
// come up degraded, which surfaces later as opaque Swiplet JS errors
// ("undefined is not a function"). Display/HID/instruments services are
// reported in the diagnostic but not required: they may legitimately
// appear only after the disk image mounts and the device reconnects.
var requiredServices = []string{
	"com.apple.accessibility.axAuditDaemon.remoteAXService",
	"com.apple.coredevice.appservice",
	"com.apple.coredevice.deviceinfo",
}

// diagnosticServices are reported (present/missing) in every ldprobe-v4
// diagnostic string so a screenshot identifies the degraded layer.
var diagnosticServices = []struct{ label, name string }{
	{"accessibility", "com.apple.accessibility.axAuditDaemon.remoteAXService"},
	{"appservice", "com.apple.coredevice.appservice"},
	{"deviceinfo", "com.apple.coredevice.deviceinfo"},
	{"display", "com.apple.coredevice.displayservice"},
	{"hid-indigo", "com.apple.coredevice.hid.indigo"},
	{"hid-universal", "com.apple.coredevice.hid.universalhidservice"},
	{"instruments", "com.apple.instruments.dtservicehub"},
	{"notification-proxy", "com.apple.mobile.notification_proxy.shim.remote"},
	{"springboard", "com.apple.springboardservices.shim.remote"},
}

var lastDirectDiagnostic atomic.Value // string

// LastDirectDiagnostic returns the most recent ldprobe-v4 direct-connect
// diagnostic (variant, service checklist), for surfacing in user-visible
// error messages. Empty when no direct connection was attempted.
func LastDirectDiagnostic() string {
	if value := lastDirectDiagnostic.Load(); value != nil {
		return value.(string)
	}
	return ""
}

func directDiagnostic(variant string, device *Device, missing []string) string {
	var present, absent []string
	for _, service := range diagnosticServices {
		if device.HasService(service.name) {
			present = append(present, service.label)
		} else {
			absent = append(absent, service.label)
		}
	}
	diagnostic := "ldprobe-v4 variant=" + variant +
		" services=" + itoa(len(device.services)) +
		" present=[" + strings.Join(present, ",") + "]" +
		" absent=[" + strings.Join(absent, ",") + "]"
	if len(missing) > 0 {
		diagnostic += " missing-required=[" + strings.Join(missing, ",") + "]"
	}
	lastDirectDiagnostic.Store(diagnostic)
	return diagnostic
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	var digits []byte
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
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
	// Direct: exactly one connection attempt with the probe's variant,
	// as in v2. v3 retried the remaining variants when required
	// services were missing, holding the first degraded tunnel open
	// while opening more remotepairing tunnels; that churn (plus the
	// direct probe hijacking the VPN path, fixed in vpnpeer.Find) is
	// what broke even the LocalDevVPN route in v3. Validation here only
	// records the ldprobe-v4 diagnostic; it never blocks or retries.
	device, err := connectRemotePairing(ctx, options)
	if err != nil {
		if diagnostic := LastDirectDiagnostic(); diagnostic != "" &&
			!strings.Contains(err.Error(), "ldprobe-v4") {
			err = E.Cause(err, diagnostic)
		}
		return nil, err
	}
	var missing []string
	for _, name := range requiredServices {
		if !device.HasService(name) {
			missing = append(missing, name)
		}
	}
	diagnostic := directDiagnostic(options.Peer.Variant.String(), device, missing)
	options.Logger.Info("ldprobe-v4 remote pairing connected, ", diagnostic)
	return device, nil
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
