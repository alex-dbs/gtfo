package gtfo

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

const trackedClientBatch = 1024

type benchmarkResponseWriter struct {
	header http.Header
	status int
}

func (w *benchmarkResponseWriter) Header() http.Header         { return w.header }
func (w *benchmarkResponseWriter) WriteHeader(status int)      { w.status = status }
func (w *benchmarkResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *benchmarkResponseWriter) reset()                      { w.status = http.StatusOK }

func newBenchmarkHandler(b *testing.B, config *Config, name string) http.Handler {
	b.Helper()
	handler, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), config, name)
	if err != nil {
		b.Fatal(err)
	}
	handler.(*middleware).storage = newTracker()
	return handler
}

func benchmarkRequest(path, remoteAddr string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = remoteAddr
	return r
}

func BenchmarkHTTPHandler(b *testing.B) {
	const peer = "192.0.2.1:12345"
	for _, tc := range []struct {
		name       string
		bannedPeer string
		wantStatus int
		path       string
	}{
		{"clean-route", "", http.StatusOK, "/marker"},
		{"clean-route-with-other-ban", "192.0.2.2:12345", http.StatusOK, "/marker"},
		{"already-banned-benign-route", peer, http.StatusForbidden, "/marker"},
		{"clean-route-api-users", "", http.StatusOK, "/api/users/42"},
		{"clean-route-assets-app", "", http.StatusOK, "/assets/app.js"},
		{"clean-route-api-data", "", http.StatusOK, "/api/data.json"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			config := CreateConfig()
			config.Threshold = 1
			h := newBenchmarkHandler(b, config, tc.name)
			w := &benchmarkResponseWriter{header: make(http.Header)}
			if tc.bannedPeer != "" {
				h.ServeHTTP(w, benchmarkRequest("/.env", tc.bannedPeer))
				if w.status != http.StatusForbidden {
					b.Fatalf("setup scan status = %d, want %d", w.status, http.StatusForbidden)
				}
			}
			req := benchmarkRequest(tc.path, peer)
			w.reset()
			h.ServeHTTP(w, req)
			if w.status != tc.wantStatus {
				b.Fatalf("status = %d, want %d", w.status, tc.wantStatus)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				w.reset()
				h.ServeHTTP(w, req)
			}
		})
	}
}

func BenchmarkRuleEvaluation(b *testing.B) {
	builtins, err := newScanRules(nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	custom, err := newScanRules([]string{`^/api/users/[0-9]+$`}, nil)
	if err != nil {
		b.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		path  string
		rules scanRules
		want  bool
	}{
		{"health", "/health", builtins, false},
		{"api-users-42", "/api/users/42", builtins, false},
		{"assets-app-js", "/assets/app.js", builtins, false},
		{"assets-site-css", "/assets/site.css", builtins, false},
		{"api-products", "/api/products", builtins, false},
		{"images-logo-png", "/images/logo.png", builtins, false},
		{"api-data-json", "/api/data.json", builtins, false},
		{"api-secrets-json", "/api/secrets.json", builtins, true},
		{"deep-benign", "/api/v1/organizations/acme/projects/phoenix/environments/prod/deployments/2026-12-12/instances/worker-1/health/status/details", builtins, false},
		{"nested-bash-history", "/home/alice/projects/app/.bash_history", builtins, true},
		{"app-env-production-local", "/app/.env.production.local", builtins, true},
		{"app-actuator-env", "/app/actuator/env", builtins, true},
		{"app-bedrock-credentials", "/app/bedrock-credentials", builtins, true},
		{"app-gcp-credentials-json", "/app/gcp_credentials.json", builtins, true},
		{"custom-dotless-regex", "/api/users/42", custom, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			if got := tc.rules.isScan(tc.path); got != tc.want {
				b.Fatalf("isScan(%q) = %t, want %t", tc.path, got, tc.want)
			}
			b.ReportAllocs()
			for b.Loop() {
				tc.rules.isScan(tc.path)
			}
		})
	}
}

func BenchmarkScanRulesSetup(b *testing.B) {
	for _, tc := range []struct {
		name     string
		disabled []string
	}{
		{name: "default"},
		{name: "disabled", disabled: []string{".env", "cloud-config"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := newScanRules(nil, tc.disabled); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkTrackedClientInsertion(b *testing.B) {
	addresses := make([]string, trackedClientBatch)
	for i := range addresses {
		ip := netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)}).String()
		addresses[i] = net.JoinHostPort(ip, "12345")
	}
	config := CreateConfig()
	config.Rules = []string{"^/marker$"}
	h := newBenchmarkHandler(b, config, "benchmark-tracked-clients")
	req := benchmarkRequest("/marker", addresses[0])
	w := &benchmarkResponseWriter{header: make(http.Header)}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		if i > 0 && i%trackedClientBatch == 0 {
			h.(*middleware).storage = newTracker()
		}
		req.RemoteAddr = addresses[i%trackedClientBatch]
		w.reset()
		h.ServeHTTP(w, req)
	}
}
