package lockdown

import (
	"net/netip"
	"testing"
)

func TestIPv4Mapped(t *testing.T) {
	mapped, err := ipv4Mapped(netip.MustParseAddr("192.168.1.42"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 192, 168, 1, 42}
	if mapped != want {
		t.Fatalf("got %x, want %x", mapped, want)
	}

	for _, bad := range []string{"0.0.0.0", "127.0.0.1", "::1", "fe80::1"} {
		if _, err := ipv4Mapped(netip.MustParseAddr(bad)); err == nil {
			t.Fatalf("expected error for %s, got nil", bad)
		}
	}
}
