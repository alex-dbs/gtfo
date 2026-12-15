package gtfo

import (
	"log"
	"net/netip"
	"sync"
	"time"
)

const (
	logInterval   = time.Minute
	logStateLimit = 100000
)

// logger logs every scan and limits repeated block lines to one per client per interval.
type logger struct {
	mu          sync.Mutex
	now         func() time.Time
	lastBlocked map[netip.Addr]time.Time
}

func newLogger(now func() time.Time) *logger {
	return &logger{now: now, lastBlocked: make(map[netip.Addr]time.Time)}
}

func (l *logger) scan(ip netip.Addr, path string, budget int) {
	log.Printf("gtfo: scan matched %s for %q, budget remaining %d", ip, path, budget)
}

// block logs a ban at most once per client per interval.
func (l *logger) block(ip netip.Addr, path string, remaining time.Duration) {
	if l.shouldLog(ip) {
		log.Printf("gtfo: blocked %s for %s, path %q", ip, remaining.Round(time.Second), path)
	}
}

func (l *logger) shouldLog(ip netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	last, ok := l.lastBlocked[ip]
	if ok && now.Sub(last) < logInterval {
		return false
	}
	// Drop the state instead of growing without bound on many distinct clients.
	// Traefik's Yaegi runtime has no clear builtin, so replace the map.
	if !ok && len(l.lastBlocked) >= logStateLimit {
		l.lastBlocked = make(map[netip.Addr]time.Time)
	}
	l.lastBlocked[ip] = now

	return true
}

// Traefik constructs a handler for each router, even for the same middleware.
var sharedLogger = newLogger(time.Now)
