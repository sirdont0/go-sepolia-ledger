package chain

import (
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRPCTransportFailClosed(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Store(true) }))
	defer target.Close()
	for _, tc := range []struct {
		name    string
		tls     bool
		handler http.HandlerFunc
	}{
		{"timeout", false, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(300 * time.Millisecond):
			}
		}},
		{"redirect", false, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		}},
		{"untrusted TLS", true, func(w http.ResponseWriter, r *http.Request) { t.Error("untrusted TLS handler reached") }},
		{"decompressed oversize", false, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			z := gzip.NewWriter(w)
			_, _ = z.Write([]byte(strings.Repeat("x", 16384)))
			_ = z.Close()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var srv *httptest.Server
			if tc.tls {
				srv = httptest.NewTLSServer(tc.handler)
			} else {
				srv = httptest.NewServer(tc.handler)
			}
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			ep, err := DialEndpoint(ctx, "audit", srv.URL, 80*time.Millisecond, 1024)
			if err != nil {
				t.Fatal(err)
			}
			defer ep.Close()
			_, err = ep.Identity(ctx)
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("expected fail closed, got %v", err)
			}
		})
	}
	if redirected.Load() {
		t.Fatal("RPC followed redirect")
	}
}
