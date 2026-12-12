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

	l.scan(ip, "/x.env", 1)
	l.scan(ip, "/y.env", 0)

	// Fill the state directly to avoid logging every entry.
	for i := range logStateLimit - 1 {
		filler := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
		l.lastLogged[logKey{ip: filler}] = now
	}

	l.scan(newIP, "/z.env", 2)
	if got := len(l.lastLogged); got != 1 {
		t.Fatalf("state size after reset = %d, want 1", got)
	}
	l.scan(newIP, "/again.env", 1)
	l.scan(ip, "/x2.env", 1)

	want := "gtfo: scan matched 192.0.2.2 for \"/x.env\", budget remaining 1\n" +
		"gtfo: scan matched 192.0.2.3 for \"/z.env\", budget remaining 2\n" +
		"gtfo: scan matched 192.0.2.2 for \"/x2.env\", budget remaining 1\n"
	if got := out.String(); got != want {
		t.Fatalf("log output =\n%q\nwant\n%q", got, want)
	}
}
