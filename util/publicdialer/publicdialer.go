// Package publicdialer provides a dialer that only connects to public internet addresses.
package publicdialer

import (
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/pkg/errors"
)

var (
	// ErrForbidden is returned when dialing a destination that is not a public address.
	ErrForbidden = errors.New("forbidden")
)

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "This network".
	netip.MustParsePrefix("100.64.0.0/10"),  // Carrier-grade NAT, also used by Tailscale.
	netip.MustParsePrefix("192.0.0.0/24"),   // IPv6 transition.
	netip.MustParsePrefix("64:ff9b:1::/48"), // Local-use NAT64.
}

func checkTCP(address string) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return errors.Wrap(err, "")
	}
	// Always unmap mapped IPv6 addresses, so that comparisons are valid.
	ip := ap.Addr().Unmap()

	if !ip.IsGlobalUnicast() {
		return ErrForbidden
	}
	if ip.IsPrivate() {
		return ErrForbidden
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(ip) {
			return ErrForbidden
		}
	}
	return nil
}

func control(network, address string, _ syscall.RawConn) error {
	switch network {
	case "tcp4", "tcp6":
		return checkTCP(address)
	default:
		return ErrForbidden
	}
}

// NewPublicDialer returns a dialer that connects only to the public internet.
func NewPublicDialer() net.Dialer {
	return net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   control,
	}
}
