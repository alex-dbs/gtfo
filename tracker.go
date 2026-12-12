package gtfo

import (
	"container/heap"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

const (
	trackerStateLimit = 65536
	cleanupBatch      = 8
)

type clientKey struct {
	middleware string
	ip         netip.Addr
}

type scanTime struct {
	at   time.Duration // Monotonic time since tracker creation.
	next *scanTime
}

// scanResult reports what a matching request did to an IP's state.
type scanResult struct {
	reject    bool          // Answer with 403.
	blocked   bool          // Reject is due to a block rather than table capacity.
	newBlock  bool          // This scan created the block.
	remaining time.Duration // Block time left when blocked.
	budget    int           // Matching requests still allowed before a block.
}

type activity struct {
	key     clientKey
	expires uint64        // Elapsed nanoseconds plus lifetime; even the longest duration fits.
	latest  time.Duration // Keep the most recent scan inline for one-hit clients.
	first   *scanTime     // Earlier scans, oldest first.
	last    *scanTime
	count   int32 // Scans retained in the current window; zero when empty or banned.
	index   int32 // Position in the expiry queue.
}

type tracker struct {
	mu           sync.RWMutex
	groups       map[string]map[netip.Addr]*activity
	expiry       expiryQueue
	used         int // One slot per ban or pending scan.
	limit        int
	elapsed      func() time.Duration
	entriesExist uint32 // Atomic hint for the empty-tracker fast path.
}

func newTracker() *tracker {
	start := time.Now()
	return &tracker{
		limit:   trackerStateLimit,
		elapsed: func() time.Duration { return time.Since(start) },
	}
}

func (t *tracker) hasEntries() bool {
	return atomic.LoadUint32(&t.entriesExist) != 0
}

// Traefik constructs a handler for each router, even for the same middleware.
var sharedTracker = newTracker()

// Most requests only read the table. Take the write lock only when cleanup is due.
func (t *tracker) isBlocked(key clientKey) (bool, time.Duration) {
	t.mu.RLock()
	if len(t.expiry) == 0 {
		t.mu.RUnlock()
		return false, 0
	}
	now := uint64(t.elapsed())
	entry := t.groups[key.middleware][key.ip]
	blocked := entry != nil && entry.count == 0 && now < entry.expires
	var remaining time.Duration
	if blocked {
		remaining = time.Duration(entry.expires - now)
	}
	due := now >= t.expiry[0].expires
	t.mu.RUnlock()
	if due {
		t.mu.Lock()
		t.expire(now)
		t.mu.Unlock()
	}
	return blocked, remaining
}

// Rule matching happens outside the lock. Recheck the ban before recording a hit.
func (t *tracker) recordScan(key clientKey, threshold int, window, blockDuration time.Duration) scanResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.elapsed() // Read under the lock so concurrent scans stay in time order.
	t.expire(uint64(now))
	entry := t.groups[key.middleware][key.ip]
	if entry != nil && uint64(now) >= entry.expires {
		t.remove(entry)
		entry = nil
	}

	if entry == nil {
		if t.used == t.limit {
			return scanResult{reject: true}
		}
		entry = t.add(key)
	} else {
		if entry.count == 0 {
			return scanResult{reject: true, blocked: true, remaining: time.Duration(entry.expires - uint64(now))}
		}
		before := entry.slots()
		entry.trim(now - window)
		t.used -= before - entry.slots()
	}

	ban := int(entry.count)+1 >= threshold
	lifetime := window
	if ban {
		t.used -= entry.slots() - 1
		entry.clearHistory()
		lifetime = blockDuration
	} else {
		if entry.count > 0 {
			if t.used == t.limit {
				return scanResult{reject: true} // Reject this match only, without extending the entry.
			}
			previous := &scanTime{at: entry.latest}
			if entry.last == nil {
				entry.first = previous
			} else {
				entry.last.next = previous
			}
			entry.last = previous
			t.used++
		}
		entry.latest = now
		entry.count++
	}

	deadline := uint64(now) + uint64(lifetime)
	if entry.index < 0 {
		entry.expires = deadline
		heap.Push(&t.expiry, entry)
	} else if deadline != entry.expires {
		entry.expires = deadline
		heap.Fix(&t.expiry, int(entry.index))
	}
	if ban {
		return scanResult{reject: true, blocked: true, newBlock: true, remaining: blockDuration}
	}
	return scanResult{budget: threshold - int(entry.count) - 1}
}

func (t *tracker) add(key clientKey) *activity {
	group := t.groups[key.middleware]
	if group == nil {
		group = make(map[netip.Addr]*activity)
		if t.groups == nil {
			t.groups = make(map[string]map[netip.Addr]*activity)
			atomic.StoreUint32(&t.entriesExist, 1)
		}
		t.groups[key.middleware] = group
	}
	entry := &activity{key: key, index: -1}
	group[key.ip] = entry
	t.used++
	return entry
}

// Empty or banned entries use one slot; otherwise each retained scan uses one.
func (a *activity) slots() int {
	if a.count == 0 {
		return 1
	}
	return int(a.count)
}

func (a *activity) clearHistory() {
	a.first = nil
	a.last = nil
	a.count = 0
}

func (a *activity) trim(cutoff time.Duration) {
	if a.latest <= cutoff {
		a.clearHistory()
		return
	}
	for a.first != nil && a.first.at <= cutoff {
		a.first = a.first.next
		a.count--
	}
	if a.first == nil {
		a.last = nil
	}
}

// Bound cleanup on any one request, even when many clients expire together.
func (t *tracker) expire(now uint64) {
	for i := 0; i < cleanupBatch && len(t.expiry) > 0; i++ {
		if now < t.expiry[0].expires {
			break
		}
		t.remove(t.expiry[0])
	}
}

func (t *tracker) remove(entry *activity) {
	heap.Remove(&t.expiry, int(entry.index))
	group := t.groups[entry.key.middleware]
	delete(group, entry.key.ip)
	if len(group) == 0 {
		delete(t.groups, entry.key.middleware)
	}
	t.used -= entry.slots()
	if len(t.expiry) == 0 {
		atomic.StoreUint32(&t.entriesExist, 0)
		t.groups = nil
		t.expiry = nil
	}
}

// One deadline per client. Changing a deadline updates the same queue entry.
type expiryQueue []*activity

func (q expiryQueue) Len() int           { return len(q) }
func (q expiryQueue) Less(i, j int) bool { return q[i].expires < q[j].expires }
func (q expiryQueue) Swap(i, j int) {
	q[i], q[j] = q[j], q[i]
	q[i].index, q[j].index = int32(i), int32(j)
}
func (q *expiryQueue) Push(x interface{}) {
	entry := x.(*activity)
	entry.index = int32(len(*q))
	*q = append(*q, entry)
}
func (q *expiryQueue) Pop() interface{} {
	last := len(*q) - 1
	entry := (*q)[last]
	(*q)[last] = nil
	*q = (*q)[:last]
	return entry
}
