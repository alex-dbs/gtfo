package gtfo

import (
	"net/netip"
	"sync"
	"time"
)

type clientKey struct {
	middleware string
	ip         netip.Addr
}

type activity struct {
	expires time.Time   // Expiry of the last scan or the ban.
	scans   []time.Time // Oldest first, or nil while banned.
}

type tracker struct {
	mu        sync.Mutex
	clients   map[clientKey]*activity
	nextSweep time.Time
	now       func() time.Time
}

func newTracker(now func() time.Time) *tracker {
	return &tracker{clients: make(map[clientKey]*activity), now: now}
}

// Traefik constructs a handler for each router, even for the same middleware.
var sharedTracker = newTracker(time.Now)

// Sweep on traffic so one-off scans expire without a background goroutine.
func (t *tracker) sweepExpired(now time.Time) {
	if now.Before(t.nextSweep) {
		return
	}
	
	for key, entry := range t.clients {
		if !now.Before(entry.expires) {
			delete(t.clients, key)
		}
	}
	
	t.nextSweep = now.Add(time.Minute)
}

// blocked checks for an active ban and records new scans.
func (m *middleware) blocked(ip netip.Addr, scan bool) bool {
	t := m.tracker
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now() // Read under the lock so concurrent scans stay in time order.
	t.sweepExpired(now)

	key := clientKey{m.name, ip}
	entry := t.clients[key]
	if entry != nil && !now.Before(entry.expires) {
		delete(t.clients, key)
		entry = nil
	}
	
	if entry != nil && entry.scans == nil {
		return true
	}
	
	if !scan {
		return false
	}
	
	if entry == nil {
		entry = &activity{}
		t.clients[key] = entry
	}

	cutoff := now.Add(-m.window)
	for len(entry.scans) > 0 && !entry.scans[0].After(cutoff) {
		entry.scans = entry.scans[1:]
	}
	
	if len(entry.scans)+1 >= m.threshold {
		entry.scans = nil
		entry.expires = now.Add(m.blockDuration)
		return true
	}
	
	entry.scans = append(entry.scans, now)
	entry.expires = now.Add(m.window)
	return false
}
