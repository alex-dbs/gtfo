// Package gtfo blocks clients that repeatedly request scan paths.
package gtfo

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const forwardedFor = "X-Forwarded-For"

func (m *middleware) writeBlock(w http.ResponseWriter) {
	header := w.Header()
	// Use one allocation, but keep appending to either header from changing the other.
	values := [2]string{"text/plain; charset=utf-8", "nosniff"}
	header["Content-Type"] = values[:1:1]
	header["X-Content-Type-Options"] = values[1:]
	delete(header, "Content-Length")
	w.WriteHeader(m.statusCode)
	_, _ = w.Write(m.blockBody)
}

// Config sets the scan policy and the optional client IP header.
type Config struct {
	Threshold        int          `json:"threshold"`
	Window           string       `json:"window"`
	BlockDuration    string       `json:"blockDuration"`
	StatusCode       int          `json:"statusCode,omitempty"`
	IPHeader         string       `json:"ipHeader"`
	Rules            []string     `json:"rules,omitempty"`
	DisabledBuiltins []string     `json:"disabledBuiltins,omitempty"`
	IgnoredIPs       []string     `json:"ignoredIPs,omitempty"`
	IgnoredCIDRs     []string     `json:"ignoredCIDRs,omitempty"`
	Storage          string       `json:"storage"`
	Redis            *RedisConfig `json:"redis,omitempty"`
}

// RedisConfig holds the Redis backend settings. URL is required when Storage is REDIS.
type RedisConfig struct {
	URL       string `json:"url"`
	Timeout   string `json:"timeout,omitempty"`
	KeyPrefix string `json:"keyPrefix,omitempty"`
}

// CreateConfig returns the default middleware configuration.
func CreateConfig() *Config {
	return &Config{
		Threshold:     5,
		Window:        "1h",
		BlockDuration: "24h",
		StatusCode:    http.StatusForbidden,
		Storage:       storageMemory,
	}
}

type middleware struct {
	next          http.Handler
	name          string
	threshold     int
	window        time.Duration
	blockDuration time.Duration
	statusCode    int
	blockBody     []byte
	rules         scanRules
	ipHeaders     []string
	ignored       ignoreList
	storage       storage
}

// New creates a Traefik middleware. Routers using the same name share bans.
func New(_ context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	if config.Threshold < 1 {
		return nil, fmt.Errorf("threshold must be at least 1, got %d", config.Threshold)
	}

	window, err := positiveDuration("window", config.Window)
	if err != nil {
		return nil, err
	}

	blockDuration, err := positiveDuration("blockDuration", config.BlockDuration)
	if err != nil {
		return nil, err
	}

	statusCode := config.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusForbidden
	}
	if statusCode < 400 || statusCode > 599 {
		return nil, fmt.Errorf("statusCode must be a client or server error status (400-599), got %d", statusCode)
	}

	rules, err := newScanRules(config.Rules, config.DisabledBuiltins)
	if err != nil {
		return nil, err
	}

	ignored, err := newIgnoreList(config.IgnoredIPs, config.IgnoredCIDRs)
	if err != nil {
		return nil, err
	}

	ipHeaders := make([]string, 0, 2)
	if custom := http.CanonicalHeaderKey(strings.TrimSpace(config.IPHeader)); custom != "" && custom != forwardedFor {
		ipHeaders = append(ipHeaders, custom)
	}

	ipHeaders = append(ipHeaders, forwardedFor)

	store, err := newStorage(config)
	if err != nil {
		return nil, err
	}

	return &middleware{
		next:          next,
		name:          name,
		threshold:     config.Threshold,
		window:        window,
		blockDuration: blockDuration,
		statusCode:    statusCode,
		blockBody:     []byte(http.StatusText(statusCode) + "\n"),
		rules:         rules,
		ipHeaders:     ipHeaders,
		ignored:       ignored,
		storage:       store,
	}, nil
}

func positiveDuration(name, value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, got %q", name, value)
	}

	return d, nil
}

type ignoreList struct {
	ips      []netip.Addr
	prefixes []netip.Prefix
}

func newIgnoreList(ips, cidrs []string) (ignoreList, error) {
	list := ignoreList{
		ips:      make([]netip.Addr, 0, len(ips)),
		prefixes: make([]netip.Prefix, 0, len(cidrs)),
	}
	for _, value := range ips {
		addr, err := netip.ParseAddr(strings.TrimSpace(value))
		if err != nil {
			return ignoreList{}, fmt.Errorf("ignoredIPs: invalid IP address %q", value)
		}

		addr = addr.Unmap()
		list.ips = append(list.ips, addr)
	}

	for _, value := range cidrs {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil {
			return ignoreList{}, fmt.Errorf("ignoredCIDRs: invalid CIDR %q", value)
		}

		// Match the IPv4 form used for client addresses.
		if prefix.Addr().Is4In6() {
			if prefix.Bits() < 96 {
				log.Printf("gtfo: WARN ignoredCIDRs: skipping %q: IPv4-mapped prefix must be /96 or longer", value)
				continue
			}
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}

		list.prefixes = append(list.prefixes, prefix.Masked())
	}

	return list, nil
}

func (m *middleware) clientIP(r *http.Request) (netip.Addr, error) {
	for _, header := range m.ipHeaders {
		values := r.Header[header]
		if len(values) == 0 || values[0] == "" {
			continue
		}
		value := values[0]
		if header == forwardedFor {
			value, _, _ = strings.Cut(value, ",")
		}

		if ip, err := netip.ParseAddr(strings.TrimSpace(value)); err == nil {
			return ip, nil
		}
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr // Also accept a bare IP.
	}

	return netip.ParseAddr(host)
}

func logBlocked(ip netip.Addr, remaining time.Duration) {
	log.Printf("gtfo: blocked %s for %s", ip, remaining.Round(time.Second))
}

func (m *middleware) isIgnored(ip netip.Addr) bool {
	for _, addr := range m.ignored.ips {
		if addr == ip {
			return true
		}
	}

	ip = ip.WithZone("")
	for _, prefix := range m.ignored.prefixes {
		if prefix.Contains(ip) {
			return true
		}
	}

	return false
}

func (m *middleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ip, err := m.clientIP(r)
	if err != nil {
		m.next.ServeHTTP(w, r)
		return
	}

	ip = ip.Unmap()
	if m.isIgnored(ip) {
		m.next.ServeHTTP(w, r)
		return
	}

	key := clientKey{m.name, ip}
	if m.storage.hasEntries() {
		if blocked, remaining := m.storage.isBlocked(key); blocked {
			logBlocked(key.ip, remaining)
			m.writeBlock(w)
			return
		}
	}

	if m.rules.isScan(r.URL.Path) {
		result := m.storage.recordScan(key, m.threshold, m.window, m.blockDuration)
		if result.reject {
			if result.blocked {
				logBlocked(key.ip, result.remaining)
			} else {
				log.Printf("gtfo: dropped scan from %s: tracker is full", key.ip)
			}
			m.writeBlock(w)
			return
		}
		log.Printf("gtfo: scan matched %s, budget remaining %d", key.ip, result.budget)
	}

	m.next.ServeHTTP(w, r)
}
