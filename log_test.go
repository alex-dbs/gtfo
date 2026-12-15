package gtfo

import (
	"net/netip"
	"testing"
	"time"
)

func TestLoggerResetsThrottleStateAtLimit(t *testing.T) {
	out := captureLogs(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	l := newLogger(func() time.Time { return now })
	ip := netip.MustParseAddr("192.0.2.2")
	newIP := netip.MustParseAddr("192.0.2.3")

	l.block(ip, "/x.env", time.Minute)
	l.block(ip, "/y.env", time.Minute)

	// Fill the state directly to avoid logging every entry.
	for i := range logStateLimit - 1 {
		filler := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
		l.lastBlocked[filler] = now
	}

	l.block(newIP, "/z.env", time.Minute)
	if got := len(l.lastBlocked); got != 1 {
		t.Fatalf("state size after reset = %d, want 1", got)
	}
	l.block(newIP, "/again.env", time.Minute)
	l.block(ip, "/x2.env", time.Minute)

	want := "gtfo: blocked 192.0.2.2 for 1m0s, path \"/x.env\"\n" +
		"gtfo: blocked 192.0.2.3 for 1m0s, path \"/z.env\"\n" +
		"gtfo: blocked 192.0.2.2 for 1m0s, path \"/x2.env\"\n"
	if got := out.String(); got != want {
		t.Fatalf("log output =\n%q\nwant\n%q", got, want)
	}
}
