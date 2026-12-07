package gtfo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func testHandler(t *testing.T, cfg *Config, name string, now func() time.Time, calls *atomic.Int32) http.Handler {
	t.Helper()
	h, err := New(context.Background(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}), cfg, name)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if now != nil {
		h.(*middleware).tracker = newTracker(now)
	}
	return h
}

func testRequest(h http.Handler, path, remote string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil)
	r.RemoteAddr = remote
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func requireStatus(t *testing.T, got, want int, label string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s status = %d, want %d", label, got, want)
	}
}

func TestDefaultThresholdBlocksForFixed24Hours(t *testing.T) {
	now := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	var calls atomic.Int32
	h := testHandler(t, CreateConfig(), "default-expiry", func() time.Time { return now }, &calls)
	for i := 0; i < 4; i++ {
		if got := testRequest(h, "/prod.env", "192.0.2.1:1000", nil).Code; got != http.StatusNoContent {
			t.Fatalf("request %d status = %d", i+1, got)
		}
	}
	requireStatus(t, testRequest(h, "/prod.env", "192.0.2.1:2000", nil).Code, http.StatusForbidden, "threshold request")
	now = now.Add(24*time.Hour - time.Nanosecond)
	requireStatus(t, testRequest(h, "/health", "192.0.2.1:3000", nil).Code, http.StatusForbidden, "status before expiry")
	now = now.Add(time.Nanosecond)
	requireStatus(t, testRequest(h, "/health", "192.0.2.1:4000", nil).Code, http.StatusNoContent, "status at expiry")
	if got := calls.Load(); got != 5 {
		t.Fatalf("next handler calls = %d, want 5", got)
	}
}

func TestScanSuffixesAndQueryMatching(t *testing.T) {
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: 2, Window: "1m", BlockDuration: "1m"}, "suffixes", time.Now, &calls)
	requireStatus(t, testRequest(h, "/prod%2eenv?download=1", "192.0.2.2:1", nil).Code, http.StatusNoContent, "first matching request")
	for _, path := range []string{"/env", "/prod.envx", "/prod.ENV", "/prod.env.vaultx", "/prod.env/", "/prod.txt?next=.env"} {
		if got := testRequest(h, path, "192.0.2.2:1", nil).Code; got != http.StatusNoContent {
			t.Errorf("non-matching path %q status = %d", path, got)
		}
	}
	requireStatus(t, testRequest(h, "/prod.env.vault?x=.txt", "192.0.2.2:1", nil).Code, http.StatusForbidden, "second matching request")
	requireStatus(t, testRequest(h, "/.env", "192.0.2.3:1", nil).Code, http.StatusNoContent, "matching path on independent client")
	if calls.Load() != 8 {
		t.Fatalf("next handler calls = %d, want 8", calls.Load())
	}
}

func TestRollingWindowBoundaryRetainsLaterEvents(t *testing.T) {
	now := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
	var calls atomic.Int32
	cfg := CreateConfig()
	cfg.Threshold = 3
	h := testHandler(t, cfg, "rolling", func() time.Time { return now }, &calls)
	request := func() int { return testRequest(h, "/x.env", "192.0.2.4:1", nil).Code }
	requireStatus(t, request(), http.StatusNoContent, "first event")
	now = now.Add(2 * time.Second)
	requireStatus(t, request(), http.StatusNoContent, "second event")
	now = now.Add(time.Hour - 2*time.Second)
	requireStatus(t, request(), http.StatusNoContent, "event at exact window boundary")
	now = now.Add(time.Second)
	requireStatus(t, request(), http.StatusForbidden, "threshold request")
}

func TestClientsAndNamedRoutersShareExpectedState(t *testing.T) {
	cfg := &Config{Threshold: 2, Window: "1m", BlockDuration: "1m"}
	var calls atomic.Int32
	oldTracker := sharedTracker
	sharedTracker = newTracker(time.Now)
	defer func() { sharedTracker = oldTracker }()
	first := testHandler(t, cfg, "shared-name", nil, &calls)
	second := testHandler(t, cfg, "shared-name", nil, &calls)
	separate := testHandler(t, cfg, "another-name", nil, &calls)
	requireStatus(t, testRequest(first, "/x.env", "192.0.2.10:1", nil).Code, http.StatusNoContent, "first client request")
	requireStatus(t, testRequest(first, "/x.env", "192.0.2.11:1", nil).Code, http.StatusNoContent, "independent client request")
	requireStatus(t, testRequest(second, "/x.env", "192.0.2.10:2", nil).Code, http.StatusForbidden, "same-name router request")
	requireStatus(t, testRequest(second, "/health", "192.0.2.11:2", nil).Code, http.StatusNoContent, "other client request")
	requireStatus(t, testRequest(separate, "/health", "192.0.2.10:3", nil).Code, http.StatusNoContent, "separately named middleware request")
}

func TestClientIPFallbackOrder(t *testing.T) {
	tests := []struct {
		name        string
		ipHeader    string
		headers     map[string]string
		remote      string
		retryRemote string
		blocked     string
		free        []string
	}{
		{
			name:     "custom header wins",
			ipHeader: "X-Real-IP",
			headers: map[string]string{
				"X-Real-IP":       "198.51.100.1",
				"X-Forwarded-For": "198.51.100.2",
			},
			remote:  "192.0.2.1:1000",
			blocked: "198.51.100.1",
			free:    []string{"198.51.100.2", "192.0.2.1"},
		},
		{
			name:    "unset custom header uses XFF leftmost",
			headers: map[string]string{"X-Forwarded-For": " 198.51.100.3 , 198.51.100.4 "},
			remote:  "192.0.2.2:1000",
			blocked: "198.51.100.3",
			free:    []string{"198.51.100.4", "192.0.2.2"},
		},
		{
			name:     "absent custom header uses XFF",
			ipHeader: "X-Real-IP",
			headers:  map[string]string{"X-Forwarded-For": "198.51.100.5, 198.51.100.6"},
			remote:   "192.0.2.3:1000",
			blocked:  "198.51.100.5",
			free:     []string{"198.51.100.6", "192.0.2.3"},
		},
		{
			name:     "blank custom header uses XFF",
			ipHeader: "X-Real-IP",
			headers: map[string]string{
				"X-Real-IP":       "  ",
				"X-Forwarded-For": "198.51.100.7, 198.51.100.8",
			},
			remote:  "192.0.2.4:1000",
			blocked: "198.51.100.7",
			free:    []string{"198.51.100.8", "192.0.2.4"},
		},
		{
			name:     "invalid custom header uses XFF",
			ipHeader: "X-Real-IP",
			headers: map[string]string{
				"X-Real-IP":       "not-an-ip",
				"X-Forwarded-For": "198.51.100.9, 198.51.100.10",
			},
			remote:  "192.0.2.5:1000",
			blocked: "198.51.100.9",
			free:    []string{"198.51.100.10", "192.0.2.5"},
		},
		{
			name:    "default XFF uses leftmost",
			headers: map[string]string{"X-Forwarded-For": " 198.51.100.11 , 198.51.100.12 "},
			remote:  "192.0.2.6:1000",
			blocked: "198.51.100.11",
			free:    []string{"198.51.100.12", "192.0.2.6"},
		},
		{
			name:     "lowercase XFF uses leftmost",
			ipHeader: "x-forwarded-for",
			headers:  map[string]string{"X-Forwarded-For": " 198.51.100.13 , 198.51.100.14 "},
			remote:   "192.0.2.7:1000",
			blocked:  "198.51.100.13",
			free:     []string{"198.51.100.14", "192.0.2.7"},
		},
		{
			name:     "mixed-case XFF uses leftmost",
			ipHeader: "X-FoRwArDeD-FoR",
			headers:  map[string]string{"X-Forwarded-For": " 198.51.100.15 , 198.51.100.16 "},
			remote:   "192.0.2.8:1000",
			blocked:  "198.51.100.15",
			free:     []string{"198.51.100.16", "192.0.2.8"},
		},
		{
			name:     "empty XFF uses peer",
			ipHeader: "X-Forwarded-For",
			headers:  map[string]string{"X-Forwarded-For": "  "},
			remote:   "192.0.2.9:1000",
			blocked:  "192.0.2.9",
			free:     []string{"198.51.100.17"},
		},
		{
			name:     "malformed XFF uses peer",
			ipHeader: "X-Forwarded-For",
			headers:  map[string]string{"X-Forwarded-For": "not-an-ip, 198.51.100.18"},
			remote:   "192.0.2.10:1000",
			blocked:  "192.0.2.10",
			free:     []string{"198.51.100.18"},
		},
		{
			name:        "IPv6 peer ports do not change the client",
			remote:      "[2001:db8::1]:1000",
			retryRemote: "[2001:db8::1]:2000",
			blocked:     "2001:db8::1",
			free:        []string{"2001:db8::2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			cfg := &Config{Threshold: 2, Window: "1m", BlockDuration: "1m", IPHeader: tt.ipHeader}
			h := testHandler(t, cfg, "client-ip", time.Now, &calls)
			retryRemote := tt.retryRemote
			if retryRemote == "" {
				retryRemote = tt.remote
			}
			requireStatus(t, testRequest(h, "/x.env", tt.remote, tt.headers).Code, http.StatusNoContent, "first scan")
			requireStatus(t, testRequest(h, "/x.env", retryRemote, tt.headers).Code, http.StatusForbidden, "second scan")
			requireStatus(t, testRequest(h, "/health", tt.blocked, nil).Code, http.StatusForbidden, "blocked client "+tt.blocked)
			for _, ip := range tt.free {
				requireStatus(t, testRequest(h, "/health", ip, nil).Code, http.StatusNoContent, "free client "+ip)
			}
		})
	}
}

func TestPositiveNonDefaultConfigurationAndValidation(t *testing.T) {
	cfg := &Config{Threshold: 2, Window: "7s", BlockDuration: "3m"}
	var calls atomic.Int32
	now := time.Now()
	h := testHandler(t, cfg, "non-default", func() time.Time { return now }, &calls)
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.30:1", nil).Code, http.StatusNoContent, "first scan")
	now = now.Add(7 * time.Second)
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.30:1", nil).Code, http.StatusNoContent, "first scan after the configured window")
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.30:1", nil).Code, http.StatusForbidden, "configured threshold request")
	now = now.Add(3*time.Minute - time.Nanosecond)
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.30:1", nil).Code, http.StatusForbidden, "request before configured ban expiry")
	now = now.Add(time.Nanosecond)
	requireStatus(t, testRequest(h, "/health", "192.0.2.30:1", nil).Code, http.StatusNoContent, "status at configured ban expiry")
	for _, bad := range []*Config{
		{Threshold: 0, Window: "1s", BlockDuration: "1s"},
		{Threshold: -1, Window: "1s", BlockDuration: "1s"},
		{Threshold: 1, Window: "0s", BlockDuration: "1s"},
		{Threshold: 1, Window: "bad", BlockDuration: "1s"},
		{Threshold: 1, Window: "1s", BlockDuration: "-1s"},
		{Threshold: 1, Window: "1s", BlockDuration: "bad"},
	} {
		if _, err := New(context.Background(), http.NotFoundHandler(), bad, "invalid"); err == nil {
			t.Errorf("New accepted invalid configuration: %+v", bad)
		}
	}
}

func TestConcurrentBurstBlocksAfterThreshold(t *testing.T) {
	const threshold, burst = 8, 32
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: threshold, Window: "1m", BlockDuration: "1m"}, "burst", time.Now, &calls)
	start := make(chan struct{})
	statuses := make(chan int, burst)
	for i := 0; i < burst; i++ {
		go func() {
			<-start
			statuses <- testRequest(h, "/x.env", "192.0.2.40:1", nil).Code
		}()
	}
	close(start)
	blocked := 0
	for i := 0; i < burst; i++ {
		status := <-statuses
		if status == http.StatusForbidden {
			blocked++
		} else if status != http.StatusNoContent {
			t.Errorf("unexpected status %d", status)
		}
	}
	if want := burst - (threshold - 1); blocked != want {
		t.Fatalf("blocked requests = %d, want %d", blocked, want)
	}
	if got := calls.Load(); got != threshold-1 {
		t.Fatalf("next handler calls = %d, want %d", got, threshold-1)
	}
}
