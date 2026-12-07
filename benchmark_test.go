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
	handler.(*middleware).tracker = newTracker()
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
	}{
		{"clean-route", "", http.StatusOK},
		{"clean-route-with-other-ban", "192.0.2.2:12345", http.StatusOK},
		{"already-banned-benign-route", peer, http.StatusForbidden},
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
			req := benchmarkRequest("/marker", peer)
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
			h.(*middleware).tracker = newTracker()
		}
		req.RemoteAddr = addresses[i%trackedClientBatch]
		w.reset()
		h.ServeHTTP(w, req)
	}
}
