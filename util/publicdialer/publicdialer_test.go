package publicdialer

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestNewPublicDialer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("%+v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	addr := ln.Addr().String()
	port := addr[strings.LastIndex(addr, ":")+1:]

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Loopback is refused, whether given as an IP or a hostname.
	d := NewPublicDialer()
	for _, dst := range []string{addr, "localhost:" + port} {
		c, err := d.DialContext(ctx, "tcp", dst)
		if c != nil {
			c.Close()
		}
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("dial %s: got %v want %v", dst, err, ErrForbidden)
		}
	}
}

func TestCheckTCP(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{"1.1.1.1", true},
		{"93.184.215.14", true},
		{"2606:4700:4700::1111", true},
		{"::ffff:1.1.1.1", true},
		{"64:ff9b::101:101", true},

		{"127.0.0.1", false},
		{"127.255.255.254", false},
		{"::1", false},
		{"::ffff:127.0.0.1", false},
		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"::", false},
		{"10.1.2.3", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"100.64.0.1", false},
		{"100.100.100.100", false},
		{"169.254.169.254", false},
		{"fd7a:115c:a1e0::1", false},
		{"fe80::1", false},
		{"224.0.0.1", false},
		{"255.255.255.255", false},
		{"64:ff9b:1::a00:1", false},
		{"64:ff9b:1::7f00:1", false},
		{"::ffff:10.0.0.1", false},
	}
	for _, test := range tests {
		address := netip.AddrPortFrom(netip.MustParseAddr(test.ip), 80).String()
		if got := checkTCP(address) == nil; got != test.want {
			t.Errorf("%s: got %v want %v", address, got, test.want)
		}
	}
}
