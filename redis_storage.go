package gtfo

import (
	"encoding/base64"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// redisScanScript records a scan against the sorted set of pending hits and the ban key.
// KEYS: 1 scan history, 2 ban. ARGV: 1 threshold, 2 window milliseconds, 3 block milliseconds.
// Replies with {reject, block state, remaining, budget}: block state is 0 for no block,
// 1 for an existing ban, and 2 when this call creates the ban.
const redisScanScript = `
local banTTL = redis.call('PTTL', KEYS[2])
if banTTL > 0 then
  return {1, 1, banTTL, 0}
end
if banTTL == -1 then
  return redis.error_reply('gtfo: ban key has no expiry')
end
local timer = redis.call('TIME')
local now = tonumber(timer[1]) * 1000 + math.floor(tonumber(timer[2]) / 1000)
local window = tonumber(ARGV[2])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now - window)
local count = redis.call('ZCARD', KEYS[1])
if count + 1 >= tonumber(ARGV[1]) then
  redis.call('DEL', KEYS[1])
  redis.call('SET', KEYS[2], '1', 'PX', ARGV[3])
  return {1, 2, tonumber(ARGV[3]), 0}
end
local suffix = count
while true do
  local member = timer[1] .. ':' .. timer[2] .. ':' .. suffix
  if redis.call('ZADD', KEYS[1], 'NX', now, member) == 1 then
    break
  end
  suffix = suffix + 1
end
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return {0, 0, 0, tonumber(ARGV[1]) - count - 2}
`

// redisStorage keeps counters and bans in Redis, using memory during outages.
type redisStorage struct {
	mu       sync.Mutex
	client   *redisClient
	config   redisConfig
	sha      string
	fallback *tracker
}

func (s *redisStorage) hasEntries() bool {
	s.mu.Lock()
	fallback := s.fallback
	s.mu.Unlock()
	if fallback != nil {
		return fallback.hasEntries()
	}
	// Another replica can write a ban at any time, so Redis never uses an empty hint.
	return true
}

func (s *redisStorage) isBlocked(key clientKey) (bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fallback := s.fallback; fallback != nil {
		return fallback.isBlocked(key)
	}

	_, ban := s.keys(key)
	reply, err := s.client.do("PTTL", ban)
	ttl, ok := reply.(int64)
	if err != nil || !ok || ttl == -1 {
		return s.useMemoryLocked().isBlocked(key)
	}
	if ttl <= 0 {
		return false, 0
	}
	return true, millisecondsDuration(ttl)
}

func (s *redisStorage) recordScan(key clientKey, threshold int, window, blockDuration time.Duration) scanResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fallback := s.fallback; fallback != nil {
		return fallback.recordScan(key, threshold, window, blockDuration)
	}

	scans, ban := s.keys(key)
	args := []string{
		"2", scans, ban,
		strconv.Itoa(threshold),
		strconv.FormatInt(durationMilliseconds(window), 10),
		strconv.FormatInt(durationMilliseconds(blockDuration), 10),
	}
	reply, err := s.client.do(append([]string{"EVALSHA", s.sha}, args...)...)
	if err != nil && isNoScript(err) {
		// EVALSHA did not run the script, so one EVAL is safe.
		reply, err = s.client.do(append([]string{"EVAL", redisScanScript}, args...)...)
	}

	result, ok := parseScanReply(reply)
	if err != nil || !ok {
		return s.useMemoryLocked().recordScan(key, threshold, window, blockDuration)
	}
	return result
}

// useMemoryLocked starts one retry loop per shared Redis connection.
func (s *redisStorage) useMemoryLocked() *tracker {
	if s.fallback != nil {
		return s.fallback
	}
	if s.client != nil {
		s.client.close()
		s.client = nil
	}
	s.fallback = newTracker()
	log.Print("gtfo: Redis storage failed; using MEMORY and retrying every minute")
	go s.reconnect()
	return s.fallback
}

func (s *redisStorage) reconnect() {
	for {
		time.Sleep(time.Minute)
		// Keep serving requests from memory while Redis connects.
		client, err := dialRedis(s.config)
		if err != nil {
			continue
		}

		s.mu.Lock()
		s.client = client
		s.fallback = nil
		log.Print("gtfo: reconnected to Redis")
		s.mu.Unlock()
		return
	}
}

func (s *redisStorage) keys(key clientKey) (scans, ban string) {
	base := s.config.keyPrefix + ":v1:" + encodeKeyPart(key.middleware) + ":" + encodeKeyPart(key.ip.String())
	return base + ":scans", base + ":ban"
}

func encodeKeyPart(value string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(value))
}

// Traefik's Yaegi runtime panics when errors.As inspects the interpreted
// redisError type because reflection cannot see its methods.
func isNoScript(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "NOSCRIPT")
}

func parseScanReply(reply any) (scanResult, bool) {
	values, ok := reply.([]any)
	if !ok || len(values) != 4 {
		return scanResult{}, false
	}

	var numbers [4]int64
	for i, value := range values {
		number, ok := value.(int64)
		if !ok {
			return scanResult{}, false
		}
		numbers[i] = number
	}

	result := scanResult{
		reject:   numbers[0] != 0,
		blocked:  numbers[1] != 0,
		newBlock: numbers[1] == 2,
	}
	if result.blocked {
		result.remaining = millisecondsDuration(numbers[2])
	} else {
		result.budget = int(numbers[3])
	}
	return result, true
}
