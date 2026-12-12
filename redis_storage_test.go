package gtfo

import (
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fixedTimeProxy overrides only TIME, so collision handling runs against real Redis.
const fixedTimeProxy = `
local realredis = redis
local fixed_seconds = ARGV[4]
local fixed_micros = ARGV[5]
local redis = {
  call = function(command, ...)
    if string.upper(command) == 'TIME' then
      return {fixed_seconds, fixed_micros}
    end
    return realredis.call(command, ...)
  end,
  error_reply = realredis.error_reply,
}
`

type redisFixture struct {
	t      *testing.T
	cfg    redisConfig
	admin  *redisClient
	prefix string
}

func redisTestURL(t *testing.T, database int) string {
	t.Helper()
	parsed, err := url.Parse(os.Getenv("GTFO_TEST_REDIS_URL"))
	if err != nil {
		t.Fatalf("GTFO_TEST_REDIS_URL: %v", err)
	}
	parsed.Path = "/" + strconv.Itoa(database)
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func newRedisFixture(t *testing.T, name string, database int) *redisFixture {
	t.Helper()
	prefix := fmt.Sprintf("gtfo-test-%d-%s", time.Now().UnixNano(), name)
	cfg, err := parseRedisConfig(&RedisConfig{URL: redisTestURL(t, database), Timeout: "2s", KeyPrefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := dialRedis(cfg)
	if err != nil {
		t.Fatalf("dial Redis: %v", err)
	}
	fixture := &redisFixture{t: t, cfg: cfg, admin: admin, prefix: prefix}
	t.Cleanup(fixture.cleanup)
	return fixture
}

// cleanup deletes only keys under this fixture's unique prefix.
func (f *redisFixture) cleanup() {
	reply, err := f.admin.do("KEYS", f.prefix+"*")
	if err == nil {
		if keys, ok := reply.([]any); ok {
			for _, key := range keys {
				if data, ok := key.([]byte); ok {
					_, _ = f.admin.do("DEL", string(data))
				}
			}
		}
	}
	f.admin.close()
}

func (f *redisFixture) storage() *redisStorage {
	f.t.Helper()
	client, err := dialRedis(f.cfg)
	if err != nil {
		f.t.Fatalf("dial Redis: %v", err)
	}
	f.t.Cleanup(client.close)
	return &redisStorage{client: client, config: f.cfg, sha: redisScanSHA}
}

func (f *redisFixture) intReply(args ...string) int64 {
	f.t.Helper()
	reply, err := f.admin.do(args...)
	if err != nil {
		f.t.Fatalf("%v: %v", args, err)
	}
	number, ok := reply.(int64)
	if !ok {
		f.t.Fatalf("%v reply = %v, want an integer", args, reply)
	}
	return number
}

func (f *redisFixture) score(key, member string) (string, bool) {
	f.t.Helper()
	reply, err := f.admin.do("ZSCORE", key, member)
	if err != nil {
		f.t.Fatalf("ZSCORE: %v", err)
	}
	if reply == nil {
		return "", false
	}
	data, ok := reply.([]byte)
	if !ok {
		f.t.Fatalf("ZSCORE reply = %v", reply)
	}
	return string(data), true
}

func (f *redisFixture) serverMillis() int64 {
	f.t.Helper()
	reply, err := f.admin.do("TIME")
	if err != nil {
		f.t.Fatalf("TIME: %v", err)
	}
	values, ok := reply.([]any)
	if !ok || len(values) != 2 {
		f.t.Fatalf("TIME reply = %v", reply)
	}
	seconds, err := strconv.ParseInt(string(values[0].([]byte)), 10, 64)
	if err != nil {
		f.t.Fatalf("TIME seconds: %v", err)
	}
	micros, err := strconv.ParseInt(string(values[1].([]byte)), 10, 64)
	if err != nil {
		f.t.Fatalf("TIME microseconds: %v", err)
	}
	return seconds*1000 + micros/1000
}

func TestRedisStorage(t *testing.T) {
	if os.Getenv("GTFO_TEST_REDIS_URL") == "" {
		t.Skip("GTFO_TEST_REDIS_URL is not set")
	}

	t.Run("shared-connections", func(t *testing.T) {
		fixture := newRedisFixture(t, "shared", 3)
		first, second := fixture.storage(), fixture.storage()
		key := testKey("shared-connections", 1)

		if result := first.recordScan(key, 3, time.Minute, time.Hour); result.reject {
			t.Fatalf("first scan was rejected: %+v", result)
		}
		if result := second.recordScan(key, 3, time.Minute, time.Hour); result.reject {
			t.Fatalf("second scan was rejected: %+v", result)
		}
		result := first.recordScan(key, 3, time.Minute, time.Hour)
		if !result.reject || !result.blocked || !result.newBlock || result.remaining != time.Hour {
			t.Fatalf("threshold scan = %+v, want a new block lasting %s", result, time.Hour)
		}
		if result := second.recordScan(key, 3, time.Minute, time.Hour); !result.reject || !result.blocked || result.newBlock {
			t.Fatalf("scan during the ban = %+v, want the existing block", result)
		}
		for i, store := range []*redisStorage{first, second} {
			blocked, remaining := store.isBlocked(key)
			if !blocked || remaining <= 0 {
				t.Fatalf("connection %d: blocked = %v, remaining = %s", i, blocked, remaining)
			}
		}
	})

	t.Run("concurrent-burst", func(t *testing.T) {
		fixture := newRedisFixture(t, "burst", 3)
		stores := []*redisStorage{fixture.storage(), fixture.storage(), fixture.storage(), fixture.storage()}
		key := testKey("concurrent-burst", 1)

		const burst = 32
		results := make(chan scanResult, burst)
		var wait sync.WaitGroup
		for i := range burst {
			wait.Add(1)
			go func() {
				defer wait.Done()
				results <- stores[i%len(stores)].recordScan(key, 8, time.Minute, time.Hour)
			}()
		}
		wait.Wait()
		close(results)

		passed, fresh := 0, 0
		for result := range results {
			if !result.reject {
				passed++
			}
			if result.newBlock {
				fresh++
			}
		}
		if passed != 7 {
			t.Fatalf("passed = %d, want 7", passed)
		}
		if fresh != 1 {
			t.Fatalf("new bans = %d, want 1", fresh)
		}
	})

	t.Run("expiry-and-windows", func(t *testing.T) {
		fixture := newRedisFixture(t, "expiry", 3)
		store := fixture.storage()
		key := testKey("expiry", 1)
		scans, ban := store.keys(key)
		now := fixture.serverMillis()

		if _, err := fixture.admin.do("ZADD", scans, strconv.FormatInt(now-10000, 10), "expired"); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.admin.do("ZADD", scans, strconv.FormatInt(now-1000, 10), "recent"); err != nil {
			t.Fatal(err)
		}

		result := store.recordScan(key, 4, 5*time.Second, time.Hour)
		if result.reject || result.budget != 1 {
			t.Fatalf("scan after pruning = %+v, want budget 1", result)
		}
		if _, ok := fixture.score(scans, "expired"); ok {
			t.Fatal("expired history was retained")
		}
		if _, ok := fixture.score(scans, "recent"); !ok {
			t.Fatal("recent history was removed")
		}
		if ttl := fixture.intReply("PTTL", scans); ttl <= 0 {
			t.Fatalf("scan TTL = %d, want a positive expiry", ttl)
		}

		// The wider window must not resurrect the event the shorter window discarded.
		result = store.recordScan(key, 4, time.Minute, time.Hour)
		if result.reject || result.budget != 0 {
			t.Fatalf("wider window scan = %+v, want budget 0", result)
		}
		result = store.recordScan(key, 4, time.Minute, time.Hour)
		if !result.reject || !result.blocked || !result.newBlock || result.remaining != time.Hour {
			t.Fatalf("threshold scan = %+v, want a new block lasting %s", result, time.Hour)
		}

		if ttl := fixture.intReply("PTTL", ban); ttl <= 0 {
			t.Fatalf("ban TTL = %d, want a positive expiry", ttl)
		}
		before := fixture.intReply("PTTL", ban)
		if repeated := store.recordScan(key, 4, time.Minute, time.Hour); !repeated.reject || !repeated.blocked || repeated.newBlock {
			t.Fatalf("repeated scan = %+v, want the existing block", repeated)
		}
		if after := fixture.intReply("PTTL", ban); after > before {
			t.Fatalf("blocked scan extended the ban: %d > %d", after, before)
		}

		if _, err := fixture.admin.do("PEXPIREAT", ban, "1"); err != nil {
			t.Fatal(err)
		}
		if blocked, _ := store.isBlocked(key); blocked {
			t.Fatal("expired ban still blocked the client")
		}
	})

	t.Run("isolation", func(t *testing.T) {
		fixture := newRedisFixture(t, "isolation", 3)
		otherPrefix := newRedisFixture(t, "isolation-prefix", 3)
		otherDatabase := newRedisFixture(t, "isolation-database", 4)
		store := fixture.storage()

		key := clientKey{"route/a:b", netip.MustParseAddr("2001:db8::1")}
		byName := clientKey{"route/a", netip.MustParseAddr("2001:db8::1")}
		byIP := clientKey{"route/a:b", netip.MustParseAddr("2001:db8::2")}

		if result := store.recordScan(key, 2, time.Minute, time.Hour); result.reject {
			t.Fatalf("first scan was rejected: %+v", result)
		}
		if result := store.recordScan(key, 2, time.Minute, time.Hour); !result.reject || !result.blocked {
			t.Fatalf("threshold scan = %+v, want a block", result)
		}
		if blocked, _ := store.isBlocked(key); !blocked {
			t.Fatal("the banned key was not blocked")
		}

		for name, variant := range map[string]clientKey{"name": byName, "ip": byIP} {
			if blocked, _ := store.isBlocked(variant); blocked {
				t.Fatalf("a different %s shared the ban", name)
			}
			if result := store.recordScan(variant, 2, time.Minute, time.Hour); result.reject {
				t.Fatalf("a different %s was rejected", name)
			}
		}

		for name, other := range map[string]*redisStorage{
			"prefix":   otherPrefix.storage(),
			"database": otherDatabase.storage(),
		} {
			if blocked, _ := other.isBlocked(key); blocked {
				t.Fatalf("a different %s shared the ban", name)
			}
			if result := other.recordScan(key, 2, time.Minute, time.Hour); result.reject {
				t.Fatalf("a different %s was rejected", name)
			}
		}
	})

	t.Run("same-time-collision", func(t *testing.T) {
		fixture := newRedisFixture(t, "collision", 3)
		store := fixture.storage()
		key := testKey("collision", 1)
		scans, ban := store.keys(key)
		const seconds, micros = int64(1700000000), int64(123456)
		fixedNow := seconds*1000 + micros/1000

		if _, err := fixture.admin.do("ZADD", scans, strconv.FormatInt(fixedNow-3000, 10), "seed"); err != nil {
			t.Fatal(err)
		}

		script := fixedTimeProxy + redisScanScript
		run := func(windowMilliseconds int64) scanResult {
			t.Helper()
			reply, err := store.client.do("EVAL", script, "2", scans, ban, "3",
				strconv.FormatInt(windowMilliseconds, 10),
				strconv.FormatInt(time.Hour.Milliseconds(), 10),
				strconv.FormatInt(seconds, 10),
				strconv.FormatInt(micros, 10))
			if err != nil {
				t.Fatalf("EVAL: %v", err)
			}
			result, ok := parseScanReply(reply)
			if !ok {
				t.Fatalf("unexpected reply: %v", reply)
			}
			return result
		}

		if result := run(10000); result.reject {
			t.Fatalf("first scan was rejected: %+v", result)
		}
		if result := run(2000); result.reject {
			t.Fatalf("second scan was rejected: %+v", result)
		}
		if count := fixture.intReply("ZCARD", scans); count != 2 {
			t.Fatalf("scan count = %d, want 2", count)
		}
		result := run(10000)
		if !result.reject || !result.blocked || !result.newBlock || result.remaining != time.Hour {
			t.Fatalf("third scan = %+v, want a new block lasting %s", result, time.Hour)
		}
	})

	t.Run("durations", func(t *testing.T) {
		fixture := newRedisFixture(t, "durations", 3)
		store := fixture.storage()

		result := store.recordScan(testKey("durations-short", 1), 1, time.Nanosecond, time.Nanosecond)
		if !result.reject || !result.blocked || !result.newBlock || result.remaining != time.Millisecond {
			t.Fatalf("sub-millisecond ban = %+v, want a new block lasting %s", result, time.Millisecond)
		}

		const maximum = time.Duration(1<<63 - 1)
		result = store.recordScan(testKey("durations-max", 2), 1, maximum, maximum)
		if !result.reject || !result.blocked || !result.newBlock || result.remaining != maximum {
			t.Fatalf("maximum ban = %+v, want a new block lasting %s", result, maximum)
		}
	})

	t.Run("wrong-scan-type", func(t *testing.T) {
		fixture := newRedisFixture(t, "wrong-type", 3)
		store := fixture.storage()
		key := testKey("wrong-type", 1)
		scans, _ := store.keys(key)

		if _, err := fixture.admin.do("SET", scans, "not-a-sorted-set"); err != nil {
			t.Fatal(err)
		}
		result := store.recordScan(key, 2, time.Minute, time.Hour)
		if result.reject || result.budget != 0 {
			t.Fatalf("failed write result = %+v, want the first memory scan", result)
		}
		if store.fallback == nil {
			t.Fatal("the wrong key type did not trigger the fallback")
		}
		reply, err := fixture.admin.do("GET", scans)
		if err != nil {
			t.Fatal(err)
		}
		if data, ok := reply.([]byte); !ok || string(data) != "not-a-sorted-set" {
			t.Fatalf("conflicting value = %v, want it left intact", reply)
		}
		if result := store.recordScan(key, 2, time.Minute, time.Hour); !result.reject || !result.blocked {
			t.Fatalf("second memory scan = %+v, want a block", result)
		}
	})

	t.Run("persistent-ban", func(t *testing.T) {
		fixture := newRedisFixture(t, "persistent-ban", 3)
		store := fixture.storage()
		key := testKey("persistent-ban", 1)
		_, ban := store.keys(key)

		if _, err := fixture.admin.do("SET", ban, "1"); err != nil {
			t.Fatal(err)
		}
		result := store.recordScan(key, 2, time.Minute, time.Hour)
		if result.reject || result.budget != 0 {
			t.Fatalf("persistent ban result = %+v, want the first memory scan", result)
		}
		if store.fallback == nil {
			t.Fatal("the persistent ban did not trigger the fallback")
		}
		reply, err := fixture.admin.do("GET", ban)
		if err != nil {
			t.Fatal(err)
		}
		if data, ok := reply.([]byte); !ok || string(data) != "1" {
			t.Fatalf("persistent ban value = %v, want it left intact", reply)
		}
	})
}
