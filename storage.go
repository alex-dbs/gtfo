package gtfo

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	storageMemory = "MEMORY"
	storageRedis  = "REDIS"

	maxLuaInteger = 9007199254740991

	defaultRedisTimeout = time.Second
	defaultRedisPrefix  = "traefik:gtfo"
	defaultRedisPort    = "6379"
)

// storage keeps counters and bans for one middleware instance.
type storage interface {
	hasEntries() bool
	isBlocked(key clientKey) (bool, time.Duration)
	recordScan(key clientKey, threshold int, window, blockDuration time.Duration) scanResult
}

var errRedisURL = errors.New("redis.url must be a valid redis:// or rediss:// URL without query parameters or fragments")

func newStorage(config *Config) (storage, error) {
	switch config.Storage {
	case "", storageMemory:
		return sharedTracker, nil
	case storageRedis:
		return newRedisStorage(config)
	default:
		return nil, fmt.Errorf("storage must be MEMORY or REDIS, got %q", config.Storage)
	}
}

// redisConfig is the normalized form. Equal values share one connection and one fallback tracker.
type redisConfig struct {
	addr      string
	tls       bool
	username  string
	password  string
	auth      bool
	database  int64
	timeout   time.Duration
	keyPrefix string
}

func newRedisStorage(config *Config) (storage, error) {
	if config.Threshold > maxLuaInteger {
		return nil, fmt.Errorf("threshold must not exceed %d when storage is REDIS", int64(maxLuaInteger))
	}

	normalized, err := parseRedisConfig(config.Redis)
	if err != nil {
		return nil, err
	}

	redisRegistryMu.Lock()
	defer redisRegistryMu.Unlock()
	if entry := redisRegistry[normalized]; entry != nil {
		return entry, nil
	}

	entry := &redisStorage{config: normalized, sha: redisScanSHA}
	client, err := dialRedis(normalized)
	if err != nil {
		entry.mu.Lock()
		entry.useMemoryLocked()
		entry.mu.Unlock()
	} else {
		entry.client = client
	}
	redisRegistry[normalized] = entry

	return entry, nil
}

func parseRedisConfig(config *RedisConfig) (redisConfig, error) {
	var normalized redisConfig
	if config == nil || config.URL == "" {
		return normalized, errors.New("redis.url is required when storage is REDIS")
	}

	parsed, err := url.Parse(config.URL)
	if err != nil {
		return normalized, errRedisURL
	}
	if parsed.Scheme != "redis" && parsed.Scheme != "rediss" {
		return normalized, errRedisURL
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return normalized, errRedisURL
	}

	host := parsed.Hostname()
	if host == "" {
		return normalized, errRedisURL
	}
	port := parsed.Port()
	if port == "" {
		if strings.HasSuffix(parsed.Host, ":") {
			return normalized, errRedisURL // An explicitly empty port such as redis://host:
		}
		port = defaultRedisPort
	} else if number, err := strconv.Atoi(port); err != nil || number < 1 || number > 65535 {
		return normalized, errRedisURL
	}
	normalized.addr = net.JoinHostPort(host, port)
	normalized.tls = parsed.Scheme == "rediss"

	if parsed.User != nil {
		normalized.auth = true
		normalized.username = parsed.User.Username()
		normalized.password, _ = parsed.User.Password()
	}

	if path := parsed.Path; path != "" && path != "/" {
		raw := strings.TrimPrefix(path, "/")
		if raw == "" || !isDecimal(raw) {
			return normalized, errRedisURL
		}
		database, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return normalized, errRedisURL
		}
		normalized.database = database
	}

	normalized.timeout = defaultRedisTimeout
	if config.Timeout != "" {
		timeout, err := positiveDuration("redis.timeout", config.Timeout)
		if err != nil {
			return normalized, err
		}
		normalized.timeout = timeout
	}

	normalized.keyPrefix = defaultRedisPrefix
	if config.KeyPrefix != "" {
		normalized.keyPrefix = config.KeyPrefix
	}

	return normalized, nil
}

func isDecimal(value string) bool {
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return value != ""
}

// durationMilliseconds rounds a duration up to whole milliseconds.
func durationMilliseconds(d time.Duration) int64 {
	milliseconds := int64(d / time.Millisecond)
	if d%time.Millisecond > 0 {
		milliseconds++
	}
	return milliseconds
}

// millisecondsDuration converts milliseconds to a duration and saturates instead of overflowing.
func millisecondsDuration(milliseconds int64) time.Duration {
	if milliseconds > int64(1<<63-1)/int64(time.Millisecond) {
		return time.Duration(1<<63 - 1)
	}
	return time.Duration(milliseconds) * time.Millisecond
}

var redisScanSHA = func() string {
	sum := sha1.Sum([]byte(redisScanScript))
	return hex.EncodeToString(sum[:])
}()

var (
	redisRegistryMu sync.Mutex
	redisRegistry   = make(map[redisConfig]*redisStorage)
)
