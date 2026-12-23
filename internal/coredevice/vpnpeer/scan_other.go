//go:build !darwin

package vpnpeer

import "net/netip"

func scan() ([]tunnel, []netip.Addr, []netip.Addr, error) {
	return nil, nil, nil, nil
}

func onLocalNetwork(address netip.Addr) bool {
	return false
}

func guestAddresses() []netip.Addr {
	return nil
}
