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

var forbiddenBody = []byte("Forbidden\n")

const forwardedFor = "X-Forwarded-For"

func writeForbidden(w http.ResponseWriter) {
	header := w.Header()
	// Use one allocation, but keep appending to either header from changing the other.
	values := [2]string{"text/plain; charset=utf-8", "nosniff"}
	header["Content-Type"] = values[:1:1]
	header["X-Content-Type-Options"] = values[1:]
	delete(header, "Content-Length")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write(forbiddenBody)
}

// Config sets the scan policy and the optional client IP header.
type Config struct {
	Threshold        int      `json:"threshold"`
	Window           string   `json:"window"`
	BlockDuration    string   `json:"blockDuration"`
	IPHeader         string   `json:"ipHeader"`
	Rules            []string `json:"rules,omitempty"`
	DisabledBuiltins []string `json:"disabledBuiltins,omitempty"`
}

// CreateConfig returns the default middleware configuration.
func CreateConfig() *Config {
	return &Config{Threshold: 5, Window: "1h", BlockDuration: "24h"}
}

type middleware struct {
	next          http.Handler
	name          string
	threshold     int
	window        time.Duration
	blockDuration time.Duration
	rules         scanRules
	ipHeaders     []string
	tracker       *tracker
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

	rules, err := newScanRules(config.Rules, config.DisabledBuiltins)
	if err != nil {
		return nil, err
	}

	ipHeaders := make([]string, 0, 2)
	if custom := http.CanonicalHeaderKey(strings.TrimSpace(config.IPHeader)); custom != "" && custom != forwardedFor {
		ipHeaders = append(ipHeaders, custom)
	}

	ipHeaders = append(ipHeaders, forwardedFor)

	return &middleware{
		next:          next,
		name:          name,
		threshold:     config.Threshold,
		window:        window,
		blockDuration: blockDuration,
		rules:         rules,
		ipHeaders:     ipHeaders,
		tracker:       sharedTracker,
	}, nil
}

func positiveDuration(name, value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, got %q", name, value)
	}

	return d, nil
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

func (m *middleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hasEntries := m.tracker.hasEntries()
	if !hasEntries && !m.rules.isScan(r.URL.Path) {
		m.next.ServeHTTP(w, r)
		return
	}

	if ip, err := m.clientIP(r); err == nil {
		key := clientKey{m.name, ip.Unmap()}
		if hasEntries {
			if blocked, remaining := m.tracker.isBlocked(key); blocked {
				logBlocked(key.ip, remaining)
				writeForbidden(w)
				return
			}
		}
		// With an empty tracker, the path already matched above.
		if !hasEntries || m.rules.isScan(r.URL.Path) {
			result := m.recordScan(key)
			if result.reject {
				if result.blocked {
					logBlocked(key.ip, result.remaining)
				} else {
					log.Printf("gtfo: dropped scan from %s: tracker is full", key.ip)
				}
				writeForbidden(w)
				return
			}
			log.Printf("gtfo: scan matched %s, budget remaining %d", key.ip, result.budget)
		}
	}

	m.next.ServeHTTP(w, r)
}
