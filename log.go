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

// logger limits scan lines and repeated block lines to one per client per interval.
type logger struct {
	mu         sync.Mutex
	now        func() time.Time
	lastLogged map[logKey]time.Time
}

// logKey keeps scan and block throttles independent, so neither hides the other.
type logKey struct {
	ip      netip.Addr
	blocked bool
}

func newLogger(now func() time.Time) *logger {
	return &logger{now: now, lastLogged: make(map[logKey]time.Time)}
}

func (l *logger) scan(ip netip.Addr, path string, budget int) {
	if l.shouldLog(logKey{ip: ip}, false) {
		log.Printf("gtfo: scan matched %s for %q, budget remaining %d", ip, path, budget)
	}
}

// block logs a ban. New bans always log and reset the block repeat interval.
func (l *logger) block(ip netip.Addr, path string, remaining time.Duration, newBlock bool) {
	if l.shouldLog(logKey{ip: ip, blocked: true}, newBlock) {
		log.Printf("gtfo: blocked %s for %s, path %q", ip, remaining.Round(time.Second), path)
	}
}

func (l *logger) shouldLog(key logKey, force bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	last, ok := l.lastLogged[key]
	if !force && ok && now.Sub(last) < logInterval {
		return false
	}
	// Drop the state instead of growing without bound on many distinct clients.
	// Traefik's Yaegi runtime has no clear builtin, so replace the map.
	if !ok && len(l.lastLogged) >= logStateLimit {
		l.lastLogged = make(map[logKey]time.Time)
	}
	l.lastLogged[key] = now

	return true
}

// Traefik constructs a handler for each router, even for the same middleware.
var sharedLogger = newLogger(time.Now)
