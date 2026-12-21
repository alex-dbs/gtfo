package gtfo

import (
	"bytes"
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const fallbackWarning = "gtfo: Redis storage failed; using MEMORY"

func TestStorageConfiguration(t *testing.T) {
	t.Run("memory-ignores-redis", func(t *testing.T) {
		for _, selector := range []string{"", storageMemory} {
			config := &Config{
				Threshold:     1,
				Window:        "1m",
				BlockDuration: "1h",
				Storage:       selector,
				Redis:         &RedisConfig{URL: "not a redis URL"},
			}
			handler, err := New(context.Background(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}), config, "storage-memory-"+selector)
			if err != nil {
				t.Fatalf("selector %q: %v", selector, err)
			}
			if got := testRequest(handler, "/health", "192.0.2.9:1", nil).Code; got != http.StatusNoContent {
				t.Fatalf("selector %q: status = %d, want %d", selector, got, http.StatusNoContent)
			}
		}
	})

	t.Run("invalid", func(t *testing.T) {
		cases := []struct {
			name      string
			storage   string
			redis     *RedisConfig
			threshold int
			want      string
		}{
			{"unsupported-selector", "S3", nil, 1, `storage must be MEMORY or REDIS, got "S3"`},
			{"missing-config", storageRedis, nil, 1, "redis.url is required when storage is REDIS"},
			{"empty-url", storageRedis, &RedisConfig{}, 1, "redis.url is required when storage is REDIS"},
			{"unsupported-scheme", storageRedis, &RedisConfig{URL: "http://default:hunter2@127.0.0.1:6379/0"}, 1, errRedisURL.Error()},
			{"missing-host", storageRedis, &RedisConfig{URL: "redis://default:hunter2@/3"}, 1, errRedisURL.Error()},
			{"empty-port", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:/3"}, 1, errRedisURL.Error()},
			{"empty-ipv6-port", storageRedis, &RedisConfig{URL: "redis://default:hunter2@[::1]:/3"}, 1, errRedisURL.Error()},
			{"port-zero", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:0/3"}, 1, errRedisURL.Error()},
			{"port-too-high", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:70000/3"}, 1, errRedisURL.Error()},
			{"negative-database", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:6379/-1"}, 1, errRedisURL.Error()},
			{"malformed-database", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:6379/three"}, 1, errRedisURL.Error()},
			{"extra-path", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:6379/3/4"}, 1, errRedisURL.Error()},
			{"overflowing-database", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:6379/99999999999999999999"}, 1, errRedisURL.Error()},
			{"query", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:6379/3?timeout=1s"}, 1, errRedisURL.Error()},
			{"fragment", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:6379/3#part"}, 1, errRedisURL.Error()},
			{"zero-timeout", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:6379/3", Timeout: "0s"}, 1, `redis.timeout must be a positive duration, got "0s"`},
			{"negative-timeout", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:6379/3", Timeout: "-1s"}, 1, "redis.timeout must be a positive duration"},
			{"malformed-timeout", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:6379/3", Timeout: "soon"}, 1, "redis.timeout must be a positive duration"},
			{"inexact-threshold", storageRedis, &RedisConfig{URL: "redis://default:hunter2@127.0.0.1:1/3"}, maxLuaInteger + 1, "threshold must not exceed 9007199254740991 when storage is REDIS"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				config := &Config{
					Threshold:     tc.threshold,
					Window:        "1m",
					BlockDuration: "1h",
					Storage:       tc.storage,
					Redis:         tc.redis,
				}
				_, err := New(context.Background(), http.NotFoundHandler(), config, "storage-invalid")
				if err == nil {
					t.Fatal("invalid configuration was accepted")
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error = %q, want %q", err, tc.want)
				}
				if strings.Contains(err.Error(), "hunter2") {
					t.Fatalf("error leaked the password: %q", err)
				}
				if tc.redis != nil && tc.redis.URL != "" && strings.Contains(err.Error(), tc.redis.URL) {
					t.Fatalf("error leaked the URL: %q", err)
				}
			})
		}
	})

	t.Run("parse", func(t *testing.T) {
		parsed, err := parseRedisConfig(&RedisConfig{
			URL:       "redis://user:p%40ss@[2001:db8::1]:6380/5",
			Timeout:   "2s",
			KeyPrefix: "app",
		})
		if err != nil {
			t.Fatal(err)
		}
		want := redisConfig{
			addr:      "[2001:db8::1]:6380",
			username:  "user",
			password:  "p@ss",
			auth:      true,
			database:  5,
			timeout:   2 * time.Second,
			keyPrefix: "app",
		}
		if parsed != want {
			t.Fatalf("parsed = %+v, want %+v", parsed, want)
		}

		parsed, err = parseRedisConfig(&RedisConfig{URL: "rediss://[::1]/"})
		if err != nil {
			t.Fatal(err)
		}
		want = redisConfig{
			addr:      "[::1]:6379",
			tls:       true,
			timeout:   time.Second,
			keyPrefix: defaultRedisPrefix,
		}
		if parsed != want {
			t.Fatalf("parsed = %+v, want %+v", parsed, want)
		}

		parsed, err = parseRedisConfig(&RedisConfig{URL: "redis://:hunter2@127.0.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		want = redisConfig{
			addr:      "127.0.0.1:6379",
			password:  "hunter2",
			auth:      true,
			timeout:   time.Second,
			keyPrefix: defaultRedisPrefix,
		}
		if parsed != want {
			t.Fatalf("parsed = %+v, want %+v", parsed, want)
		}

		parsed, err = parseRedisConfig(&RedisConfig{URL: "redis://127.0.0.1:6379/0"})
		if err != nil {
			t.Fatal(err)
		}
		if parsed.database != 0 || parsed.auth || parsed.tls {
			t.Fatalf("parsed = %+v, want database 0 without auth or TLS", parsed)
		}
	})

	t.Run("exact-threshold-boundary", func(t *testing.T) {
		config := &Config{
			Threshold:     maxLuaInteger,
			Window:        "1m",
			BlockDuration: "1h",
			Storage:       storageRedis,
			Redis:         &RedisConfig{URL: "redis://" + reserveAddress(t) + "/3", KeyPrefix: "threshold-boundary"},
		}
		handler, err := New(context.Background(), http.NotFoundHandler(), config, "storage-threshold")
		if err != nil {
			t.Fatalf("threshold boundary was rejected: %v", err)
		}
		if got := handler.(*middleware).threshold; got != maxLuaInteger {
			t.Fatalf("threshold = %d, want %d", got, maxLuaInteger)
		}
	})

	t.Run("conversions", func(t *testing.T) {
		if got := durationMilliseconds(time.Nanosecond); got != 1 {
			t.Fatalf("durationMilliseconds(1ns) = %d, want 1", got)
		}
		const maximum = time.Duration(1<<63 - 1)
		if got := durationMilliseconds(maximum); got != 9223372036855 {
			t.Fatalf("durationMilliseconds(max) = %d, want 9223372036855", got)
		}
		if got := millisecondsDuration(9223372036855); got != maximum {
			t.Fatalf("millisecondsDuration(9223372036855) = %d, want %d", got, maximum)
		}
	})
}

func reserveAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func fallbackHandler(t *testing.T, config *Config, name string) http.Handler {
	t.Helper()
	handler, err := New(context.Background(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), config, name)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return handler
}

func fallbackConfig(t *testing.T, rawURL, prefix string, threshold int, timeout string) *Config {
	t.Helper()
	config := CreateConfig()
	config.Threshold = threshold
	config.Window = "1m"
	config.BlockDuration = "1h"
	config.Storage = storageRedis
	config.Rules = []string{"^/(a|b)/marker$"}
	config.Redis = &RedisConfig{URL: rawURL, KeyPrefix: prefix, Timeout: timeout}
	return config
}

func requireScanStatus(t *testing.T, handler http.Handler, remote, path string, want int, label string) {
	t.Helper()
	if got := testRequest(handler, path, remote, nil).Code; got != want {
		t.Fatalf("%s status = %d, want %d", label, got, want)
	}
}

func requireFallbackBan(t *testing.T, handler http.Handler, remote, firstScanLabel string) {
	t.Helper()
	requireScanStatus(t, handler, remote, "/a/marker", http.StatusNoContent, firstScanLabel)
	requireScanStatus(t, handler, remote, "/a/marker", http.StatusForbidden, "threshold scan")
	requireScanStatus(t, handler, remote, "/a/ok", http.StatusForbidden, "benign request after the ban")
}

func TestRedisFallback(t *testing.T) {
	client := "192.0.2.101:1"

	t.Run("read-failure", func(t *testing.T) {
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := conn.Write([]byte("+PONG\r\n"))
				return err
			}
			return errFakeStop
		})
		config := fallbackConfig(t, server.url(0), "fallback-read", 2, "")
		handler := fallbackHandler(t, config, "fallback-read")

		requireFallbackBan(t, handler, client, "first scan after the read failure")
	})

	t.Run("write-failure", func(t *testing.T) {
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			switch args[0] {
			case "PING":
				_, err := conn.Write([]byte("+PONG\r\n"))
				return err
			case "PTTL":
				_, err := conn.Write([]byte(":-2\r\n"))
				return err
			default:
				return errFakeStop
			}
		})
		config := fallbackConfig(t, server.url(0), "fallback-write", 2, "")
		handler := fallbackHandler(t, config, "fallback-write")

		requireFallbackBan(t, handler, client, "first scan after the write failure")
	})

	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := conn.Write([]byte("+PONG\r\n"))
				return err
			}
			<-release
			return errFakeStop
		})
		t.Cleanup(func() { close(release) })

		config := fallbackConfig(t, server.url(0), "fallback-timeout", 2, "100ms")
		handler := fallbackHandler(t, config, "fallback-timeout")

		requireFallbackBan(t, handler, client, "first scan after the timeout")
	})

	t.Run("malformed-reply", func(t *testing.T) {
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			reply := "+PONG\r\n"
			if args[0] != "PING" {
				reply = "?junk\r\n"
			}
			_, err := conn.Write([]byte(reply))
			return err
		})
		config := fallbackConfig(t, server.url(0), "fallback-malformed", 2, "")
		handler := fallbackHandler(t, config, "fallback-malformed")

		requireFallbackBan(t, handler, client, "first scan after the malformed reply")
	})

	t.Run("concurrent-failures", func(t *testing.T) {
		server := startFakeRedis(t, func(conn net.Conn, args []string) error {
			if args[0] == "PING" {
				_, err := conn.Write([]byte("+PONG\r\n"))
				return err
			}
			return errFakeStop
		})
		config := fallbackConfig(t, server.url(0), "fallback-concurrent", 8, "")
		handler := fallbackHandler(t, config, "fallback-concurrent")

		const burst = 32
		var wait sync.WaitGroup
		statuses := make(chan int, burst)
		for range burst {
			wait.Add(1)
			go func() {
				defer wait.Done()
				statuses <- testRequest(handler, "/a/marker", client, nil).Code
			}()
		}
		wait.Wait()
		close(statuses)

		passed, rejected := 0, 0
		for status := range statuses {
			switch status {
			case http.StatusNoContent:
				passed++
			case http.StatusForbidden:
				rejected++
			default:
				t.Fatalf("unexpected status %d", status)
			}
		}
		if passed != 7 || rejected != 25 {
			t.Fatalf("passed = %d, rejected = %d, want 7 and 25", passed, rejected)
		}
	})

	t.Run("startup-failure-is-shared", func(t *testing.T) {
		address := reserveAddress(t)
		config := fallbackConfig(t, "redis://default:hunter2@"+address+"/0", "fallback-startup", 2, "")

		var logs bytes.Buffer
		log.SetOutput(&logs)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })

		first := fallbackHandler(t, config, "fallback-startup")
		second := fallbackHandler(t, config, "fallback-startup")
		if got := strings.Count(logs.String(), fallbackWarning); got != 1 {
			t.Fatalf("warning count = %d, want 1", got)
		}
		if strings.Contains(logs.String(), "hunter2") {
			t.Fatal("the warning leaked the password")
		}

		requireScanStatus(t, first, client, "/a/marker", http.StatusNoContent, "first scan on the first handler")
		requireScanStatus(t, second, client, "/a/marker", http.StatusForbidden, "threshold scan on the second handler")
		requireScanStatus(t, first, client, "/a/ok", http.StatusForbidden, "benign request on the first handler")
		requireScanStatus(t, second, client, "/a/ok", http.StatusForbidden, "benign request on the second handler")

		server := startFakeRedisAt(t, address, func(net.Conn, []string) error {
			return errFakeStop
		})
		third := fallbackHandler(t, config, "fallback-startup")

		requireScanStatus(t, third, client, "/a/ok", http.StatusForbidden, "benign request on the new handler")
		requireScanStatus(t, first, client, "/b/ok", http.StatusForbidden, "existing ban on the first handler")
		if commands := server.seenCommands(); len(commands) != 0 {
			t.Fatalf("new handler retried Redis before the first minute: %v", commands)
		}
	})
}

func TestRedisReconnect(t *testing.T) {
	// Keep the TCP listener outside the virtual clock so Accept does not stall it.
	var online atomic.Bool
	server := startFakeRedis(t, func(conn net.Conn, args []string) error {
		if !online.Load() {
			return errFakeStop
		}
		switch args[0] {
		case "PING":
			_, err := conn.Write([]byte("+PONG\r\n"))
			return err
		case "PTTL":
			_, err := conn.Write([]byte(":-2\r\n"))
			return err
		default:
			return errFakeStop
		}
	})
	config := fallbackConfig(t, server.url(0), "reconnect", 2, "")
	synctest.Test(t, func(t *testing.T) {
		const client = "192.0.2.102:1"
		handler := fallbackHandler(t, config, "reconnect")
		requireFallbackBan(t, handler, client, "first scan while Redis is down at startup")

		time.Sleep(time.Minute)
		synctest.Wait()
		requireCommands(t, server.seenCommands(), [][]string{{"PING"}, {"PING"}})
		requireScanStatus(t, handler, client, "/a/ok", http.StatusForbidden, "ban after failed retry")

		online.Store(true)
		time.Sleep(time.Minute)
		synctest.Wait()
		requireCommands(t, server.seenCommands(), [][]string{{"PING"}, {"PING"}, {"PING"}})
		requireScanStatus(t, handler, client, "/a/ok", http.StatusNoContent, "memory ban after reconnect")

		online.Store(false)
		requireFallbackBan(t, handler, client, "first scan after losing the connection again")
		online.Store(true)
		time.Sleep(time.Minute)
		synctest.Wait()
		requireScanStatus(t, handler, client, "/a/ok", http.StatusNoContent, "memory ban after second reconnect")
	})
}
