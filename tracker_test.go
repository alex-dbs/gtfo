package gtfo

import (
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func newTrackerWithLimit(now func() time.Time, limit int) *tracker {
	start := now()
	return &tracker{
		limit:   limit,
		elapsed: func() time.Duration { return now().Sub(start) },
	}
}

func testKey(name string, last byte) clientKey {
	return clientKey{name, netip.AddrFrom4([4]byte{192, 0, 2, last})}
}

func testMiddleware(tr *tracker, threshold int, window, blockDuration time.Duration) *middleware {
	return &middleware{storage: tr, threshold: threshold, window: window, blockDuration: blockDuration}
}

func rejected(m *middleware, key clientKey) bool {
	return m.storage.recordScan(key, m.threshold, m.window, m.blockDuration).reject
}

func blocked(tr *tracker, key clientKey) bool {
	isBlocked, _ := tr.isBlocked(key)
	return isBlocked
}

func TestTrackerCardinalityPressureAndExpiry(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tr := newTrackerWithLimit(func() time.Time { return now }, 32)
	m := testMiddleware(tr, 100, time.Hour, time.Hour)

	for i := 1; i <= 32; i++ {
		if rejected(m, testKey("clients", byte(i))) {
			t.Fatalf("client %d was rejected before capacity", i)
		}
	}
	if !rejected(m, testKey("clients", 33)) {
		t.Fatal("matching scan at capacity was not rejected")
	}
	if tr.used != 32 {
		t.Fatalf("overflow changed used slots to %d, want 32", tr.used)
	}

	now = now.Add(time.Hour)
	fresh := testKey("new-policy", 34)
	if rejected(m, fresh) {
		t.Fatal("new client was rejected at exact expiry")
	}
	// Ordinary traffic drains the expired backlog without one request doing it all.
	for range 32 {
		if blocked(tr, fresh) {
			t.Fatal("one scan became a ban during cleanup")
		}
	}
	if tr.used != 1 {
		t.Fatalf("used slots after expiry and recovery = %d, want 1", tr.used)
	}
	if len(tr.groups) != 1 {
		t.Fatal("expired middleware retained its client map")
	}
}

func TestTrackerBoundsHistoryForHugeThreshold(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	tr := newTrackerWithLimit(func() time.Time { return now }, 64)
	m := testMiddleware(tr, 1<<30, time.Hour, time.Hour)
	key := testKey("hot", 1)

	for i := range tr.limit {
		if rejected(m, key) {
			t.Fatalf("scan %d rejected before capacity", i+1)
		}
	}
	if !rejected(m, key) || tr.used != tr.limit {
		t.Fatalf("history did not stop at the slot limit: used %d of %d", tr.used, tr.limit)
	}
	if blocked(tr, key) {
		t.Fatal("capacity rejection started a ban")
	}
}

func TestRollingExpiryReleasesSlotsForAnotherClient(t *testing.T) {
	now := time.Now()
	tr := newTrackerWithLimit(func() time.Time { return now }, 3)
	m := testMiddleware(tr, 5, time.Minute, time.Hour)
	key := testKey("rolling", 1)
	if rejected(m, key) || rejected(m, key) {
		t.Fatal("initial scans were rejected")
	}
	now = now.Add(time.Second)
	if rejected(m, key) {
		t.Fatal("third scan was rejected")
	}
	now = now.Add(time.Minute - time.Second)
	if rejected(m, key) || rejected(m, testKey("rolling", 2)) {
		t.Fatal("expired scans still occupied slots at the window boundary")
	}
}

func TestMaximumBlockDurationDoesNotWrap(t *testing.T) {
	now := time.Now()
	tr := newTrackerWithLimit(func() time.Time { return now }, trackerStateLimit)
	m := testMiddleware(tr, 1, time.Hour, time.Duration(1<<63-1))
	key := testKey("long-ban", 1)
	now = now.Add(time.Hour)
	if !rejected(m, key) {
		t.Fatal("threshold request was not blocked")
	}
	now = now.Add(time.Hour)
	if !blocked(tr, key) {
		t.Fatal("long ban expired early")
	}
}

func TestTrackerBanPromotionAndExpiry(t *testing.T) {
	now := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	tr := newTrackerWithLimit(func() time.Time { return now }, 3)
	m := testMiddleware(tr, 3, 10*time.Minute, time.Hour)
	banned, pending := testKey("bans", 1), testKey("bans", 2)

	var promoted scanResult
	for i := 0; i < 3; i++ {
		promoted = m.storage.recordScan(banned, m.threshold, m.window, m.blockDuration)
	}
	if !promoted.reject || !promoted.blocked || !promoted.newBlock || promoted.remaining != time.Hour {
		t.Fatalf("new ban result at the current clock = %+v, want reject, blocked, new block, and 1h remaining", promoted)
	}
	if !blocked(tr, banned) {
		t.Fatal("threshold client was not banned")
	}
	repeated := m.storage.recordScan(banned, m.threshold, m.window, m.blockDuration)
	if !repeated.reject || !repeated.blocked || repeated.newBlock || repeated.remaining != time.Hour {
		t.Fatalf("existing ban result at the same clock = %+v, want reject, blocked, no new block, and 1h remaining", repeated)
	}
	for i := 0; i < 2; i++ {
		if rejected(m, pending) {
			t.Fatal("pending client's scan was rejected")
		}
	}
	if !rejected(m, pending) {
		t.Fatal("pending client could not become banned at capacity")
	}
	if tr.used != 2 {
		t.Fatalf("ban promotion retained history: used slots = %d, want 2", tr.used)
	}

	if rejected(m, testKey("bans", 3)) {
		t.Fatal("released history capacity was unavailable")
	}
	if !rejected(m, testKey("bans", 4)) {
		t.Fatal("matching scan at capacity was not rejected")
	}
	if !blocked(tr, banned) {
		t.Fatal("capacity pressure evicted an active ban")
	}

	now = now.Add(30 * time.Minute)
	if !rejected(m, banned) {
		t.Fatal("active ban did not reject a repeated scan")
	}
	now = now.Add(30 * time.Minute)
	if blocked(tr, banned) {
		t.Fatal("ban remained active at its exact expiry")
	}
	if rejected(m, testKey("bans", 5)) {
		t.Fatal("different client could not use capacity after ban expiry")
	}
}

func TestTrackerSharedNameUsesShortestWindow(t *testing.T) {
	now := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	tr := newTrackerWithLimit(func() time.Time { return now }, 16)
	longWindow := testMiddleware(tr, 3, 10*time.Second, time.Minute)
	shortWindow := testMiddleware(tr, 3, 2*time.Second, time.Minute)
	key := testKey("shared-name", 1)

	if rejected(longWindow, key) {
		t.Fatal("initial scan was rejected")
	}
	now = now.Add(3 * time.Second)
	if rejected(shortWindow, key) {
		t.Fatal("short-window scan was rejected")
	}
	now = now.Add(time.Second)
	if rejected(longWindow, key) || blocked(tr, key) {
		t.Fatal("long window resurrected a hit discarded by the shorter window")
	}
}

func TestServeHTTPAtCapacity(t *testing.T) {
	now := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: 2, Window: "1m", BlockDuration: "1h"},
		"capacity-handler", func() time.Time { return now }, &calls)
	h.(*middleware).storage = newTrackerWithLimit(func() time.Time { return now }, 1)

	requireStatus(t, testRequest(h, "/x.env", "192.0.2.1:1", nil).Code, http.StatusNoContent, "first matching scan")
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.2:1", nil).Code, http.StatusForbidden, "matching scan at capacity")
	requireStatus(t, testRequest(h, "/health", "192.0.2.2:1", nil).Code, http.StatusNoContent, "overflow client normal route")
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.1:2", nil).Code, http.StatusForbidden, "threshold ban")
	requireStatus(t, testRequest(h, "/health", "192.0.2.1:3", nil).Code, http.StatusForbidden, "banned normal route")
	if got := calls.Load(); got != 2 {
		t.Fatalf("next handler calls = %d, want 2", got)
	}
}
