package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/domain"
)

type fakeStore struct {
	snapshot         json.RawMessage
	orderID          string
	activationHeight uint64
	replayed         bool
	called           bool
	key              string
	lookupFound      bool
	lookupKey        string
	lookupErr        error
}

func (f *fakeStore) ReadSnapshot(context.Context) (json.RawMessage, error) { return f.snapshot, nil }
func (f *fakeStore) ReadDepositPage(context.Context, *int64, *int32) (json.RawMessage, error) {
	return json.RawMessage(`{"items":[],"hasMore":false}`), nil
}
func (f *fakeStore) LookupActivation(_ context.Context, key string) (string, uint64, bool, error) {
	f.lookupKey = key
	return f.orderID, f.activationHeight, f.lookupFound, f.lookupErr
}
func (f *fakeStore) ActivateOrder(_ context.Context, key string, _ chain.ActivationAnchor) (string, uint64, bool, error) {
	f.called = true
	f.key = key
	return f.orderID, f.activationHeight, f.replayed, nil
}

type fakeChain struct{}

func (fakeChain) LatestHeader(context.Context) (chain.ActivationAnchor, error) {
	return chain.ActivationAnchor{Header: chain.Header{Number: 123, Hash: domain.Hash{1}}, Source: "rpc-a", ProviderAHeight: 123, ProviderBHeight: 122, ObservedAt: time.Now().UTC()}, nil
}

type unavailableChain struct{}

func (unavailableChain) LatestHeader(context.Context) (chain.ActivationAnchor, error) {
	return chain.ActivationAnchor{}, errors.New("RPC unavailable")
}

func newTestServer(t *testing.T, store *fakeStore) http.Handler {
	t.Helper()
	server, err := New(store, fakeChain{}, "127.0.0.1:8080", nil)
	if err != nil {
		t.Fatal(err)
	}
	return server.Handler()
}

func TestIndexSetsCSRFAndSecurityHeaders(t *testing.T) {
	store := &fakeStore{snapshot: json.RawMessage(`{"scanner":{"status":"READY"}}`)}
	handler := newTestServer(t, store)
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	req.Host = "127.0.0.1:8080"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", response.Code)
	}
	if response.Header().Get("Content-Security-Policy") == "" || response.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("security headers missing")
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != "ledger_csrf" || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected CSRF cookie: %#v", cookies)
	}
}

func TestHostAndCrossOriginAreRejected(t *testing.T) {
	store := &fakeStore{snapshot: json.RawMessage(`{}`)}
	handler := newTestServer(t, store)
	wrongHost := httptest.NewRequest(http.MethodGet, "http://evil.example/", nil)
	wrongHost.Host = "evil.example"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, wrongHost)
	if response.Code != http.StatusMisdirectedRequest {
		t.Fatalf("wrong Host status = %d", response.Code)
	}

	wrongOrigin := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/orders", strings.NewReader(`{}`))
	wrongOrigin.Host = "127.0.0.1:8080"
	wrongOrigin.Header.Set("Origin", "https://evil.example")
	wrongOrigin.Header.Set("Sec-Fetch-Site", "cross-site")
	wrongOrigin.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, wrongOrigin)
	if response.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d", response.Code)
	}
	if store.called {
		t.Fatal("cross-origin request reached activation store")
	}
}

func TestActivationRequiresCSRFAndRejectsExtraFields(t *testing.T) {
	store := &fakeStore{snapshot: json.RawMessage(`{}`), orderID: "a6e2c3e1-6e7c-4b4a-8f14-5b0c7c5a1000", activationHeight: 122}
	handler := newTestServer(t, store)

	get := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	get.Host = "127.0.0.1:8080"
	getResponse := httptest.NewRecorder()
	handler.ServeHTTP(getResponse, get)
	cookie := getResponse.Result().Cookies()[0]

	badCSRF := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/orders", strings.NewReader(`{}`))
	badCSRF.Host = "127.0.0.1:8080"
	badCSRF.Header.Set("Origin", "http://127.0.0.1:8080")
	badCSRF.Header.Set("Sec-Fetch-Site", "same-origin")
	badCSRF.Header.Set("Content-Type", "application/json")
	badCSRF.Header.Set("Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000")
	badCSRF.AddCookie(cookie)
	badCSRF.Header.Set("X-CSRF-Token", "wrong")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, badCSRF)
	if response.Code != http.StatusForbidden || store.called {
		t.Fatalf("invalid CSRF status=%d storeCalled=%v", response.Code, store.called)
	}

	extraField := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/orders", strings.NewReader(`{"amount":"99"}`))
	extraField.Host = "127.0.0.1:8080"
	extraField.Header.Set("Origin", "http://127.0.0.1:8080")
	extraField.Header.Set("Sec-Fetch-Site", "same-origin")
	extraField.Header.Set("Content-Type", "application/json")
	extraField.Header.Set("Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000")
	extraField.AddCookie(cookie)
	extraField.Header.Set("X-CSRF-Token", cookie.Value)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, extraField)
	if response.Code != http.StatusBadRequest || store.called {
		t.Fatalf("extra fields status=%d storeCalled=%v", response.Code, store.called)
	}
}

func TestActivationUsesIdempotencyKey(t *testing.T) {
	store := &fakeStore{snapshot: json.RawMessage(`{}`), orderID: "a6e2c3e1-6e7c-4b4a-8f14-5b0c7c5a1000", activationHeight: 122}
	handler := newTestServer(t, store)
	get := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	get.Host = "127.0.0.1:8080"
	getResponse := httptest.NewRecorder()
	handler.ServeHTTP(getResponse, get)
	cookie := getResponse.Result().Cookies()[0]
	key := "550e8400-e29b-41d4-a716-446655440000"

	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/orders", strings.NewReader(`{}`))
	request.Host = "127.0.0.1:8080"
	request.Header.Set("Origin", "http://127.0.0.1:8080")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", key)
	request.Header.Set("X-CSRF-Token", cookie.Value)
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || !store.called || store.key != key {
		t.Fatalf("activation status=%d called=%v key=%q", response.Code, store.called, store.key)
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["activationHeight"] != "122" || response.Header().Get("X-Request-ID") == "" {
		t.Fatalf("response did not preserve idempotent activation anchor/request ID: %#v", payload)
	}
}

func TestActivationReplayDoesNotDependOnRPC(t *testing.T) {
	const (
		key     = "550e8400-e29b-41d4-a716-446655440000"
		orderID = "a6e2c3e1-6e7c-4b4a-8f14-5b0c7c5a1000"
	)
	store := &fakeStore{snapshot: json.RawMessage(`{}`), orderID: orderID, activationHeight: 122, lookupFound: true}
	server, err := New(store, unavailableChain{}, "127.0.0.1:8080", nil)
	if err != nil {
		t.Fatal(err)
	}
	server.SetProcessReadyCheck(func() bool { return false })
	handler := server.Handler()
	get := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	get.Host = "127.0.0.1:8080"
	getResponse := httptest.NewRecorder()
	handler.ServeHTTP(getResponse, get)
	cookie := getResponse.Result().Cookies()[0]

	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/orders", strings.NewReader(`{}`))
	request.Host = "127.0.0.1:8080"
	request.Header.Set("Origin", "http://127.0.0.1:8080")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", key)
	request.Header.Set("X-CSRF-Token", cookie.Value)
	request.Header.Set("X-Request-ID", "attacker-controlled")
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || store.called || store.lookupKey != key {
		t.Fatalf("replay status=%d activateCalled=%v lookupKey=%q", response.Code, store.called, store.lookupKey)
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["orderId"] != orderID || payload["activationHeight"] != "122" || payload["replayed"] != true {
		t.Fatalf("unexpected replay response: %#v", payload)
	}
	if response.Header().Get("X-Request-ID") == "" || response.Header().Get("X-Request-ID") == "attacker-controlled" {
		t.Fatalf("request ID was not replaced by the server: %q", response.Header().Get("X-Request-ID"))
	}
}

func TestProcessGateBlocksNewActivationAndReadinessButAllowsReplay(t *testing.T) {
	store := &fakeStore{snapshot: json.RawMessage(`{"scanner":{"status":"READY"}}`), orderID: "a6e2c3e1-6e7c-4b4a-8f14-5b0c7c5a1000", activationHeight: 122}
	server, err := New(store, fakeChain{}, "127.0.0.1:8080", nil)
	if err != nil {
		t.Fatal(err)
	}
	server.SetProcessReadyCheck(func() bool { return false })
	handler := server.Handler()

	ready := httptest.NewRecorder()
	handler.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/readyz", nil))
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz status while process gate closed = %d", ready.Code)
	}

	index := httptest.NewRecorder()
	handler.ServeHTTP(index, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil))
	cookie := index.Result().Cookies()[0]
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/orders", strings.NewReader(`{}`))
	request.Header.Set("Origin", "http://127.0.0.1:8080")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000")
	request.Header.Set("X-CSRF-Token", cookie.Value)
	request.AddCookie(cookie)
	blocked := httptest.NewRecorder()
	handler.ServeHTTP(blocked, request)
	if blocked.Code != http.StatusServiceUnavailable || store.called || store.lookupKey == "" {
		t.Fatalf("new activation bypassed process gate: status=%d activated=%v lookup=%q", blocked.Code, store.called, store.lookupKey)
	}
}

func TestDepositPageStrictCursor(t *testing.T) {
	for _, tc := range []struct {
		query string
		code  int
	}{
		{"", 200}, {"?beforeBlock=1&beforeIndex=0", 200}, {"?beforeBlock=1", 400}, {"?beforeBlock=1&beforeIndex=-1", 400}, {"?beforeBlock=01&beforeIndex=0", 400}, {"?beforeBlock=9223372036854775808&beforeIndex=0", 400}, {"?beforeBlock=1&beforeIndex=2147483648", 400}, {"?beforeBlock=1&beforeBlock=2&beforeIndex=0", 400}, {"?beforeBlock=1&beforeIndex=0&other=1", 400}, {"?beforeBlock=%ZZ&beforeIndex=0", 400},
	} {
		t.Run(tc.query, func(t *testing.T) {
			h := newTestServer(t, &fakeStore{})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/deposits"+tc.query, nil))
			if w.Code != tc.code {
				t.Fatalf("got %d want %d", w.Code, tc.code)
			}
		})
	}
}

func TestActivationRequestBoundaryMatrix(t *testing.T) {
	for _, tc := range []struct {
		name  string
		want  int
		alter func(*http.Request)
		body  string
	}{
		{"wrong method", 405, func(r *http.Request) { r.Method = http.MethodPut }, "{}"},
		{"query", 400, func(r *http.Request) { r.URL.RawQuery = "amount=1" }, "{}"},
		{"form content", 415, func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }, "amount=1"},
		{"duplicate content type", 415, func(r *http.Request) { r.Header.Add("Content-Type", "application/json") }, "{}"},
		{"missing origin", 403, func(r *http.Request) { r.Header.Del("Origin") }, "{}"},
		{"null origin", 403, func(r *http.Request) { r.Header.Set("Origin", "null") }, "{}"},
		{"cross site", 403, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, "{}"},
		{"duplicate token", 403, func(r *http.Request) { r.Header.Add("X-CSRF-Token", "other") }, "{}"},
		{"duplicate cookie", 403, func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "ledger_csrf", Value: "other"}) }, "{}"},
		{"missing key", 400, func(r *http.Request) { r.Header.Del("Idempotency-Key") }, "{}"},
		{"invalid key", 400, func(r *http.Request) { r.Header.Set("Idempotency-Key", "not-a-uuid") }, "{}"},
		{"duplicate key", 400, func(r *http.Request) { r.Header.Add("Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000") }, "{}"},
		{"empty body", 400, nil, ""}, {"null body", 400, nil, "null"}, {"array body", 400, nil, "[]"}, {"trailing JSON", 400, nil, "{}{}"},
		{"transaction hash forbidden", 400, nil, `{"txHash":"not-accepted"}`},
		{"oversize", 413, nil, strings.Repeat(" ", 1025) + "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{snapshot: json.RawMessage(`{}`)}
			handler := newTestServer(t, store)
			initial := httptest.NewRecorder()
			handler.ServeHTTP(initial, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil))
			cookie := initial.Result().Cookies()[0]
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/orders", strings.NewReader(tc.body))
			r.Header.Set("Origin", "http://127.0.0.1:8080")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Idempotency-Key", "550e8400-e29b-41d4-a716-446655440000")
			r.Header.Set("X-CSRF-Token", cookie.Value)
			r.AddCookie(cookie)
			if tc.alter != nil {
				tc.alter(r)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.want || store.called {
				t.Fatalf("invalid request status=%d want=%d storeCalled=%v", w.Code, tc.want, store.called)
			}
			if w.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatal("unexpected CORS permission")
			}
		})
	}
	handler := newTestServer(t, &fakeStore{})
	r := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:8080/api/v1/orders", nil)
	r.Header.Set("Origin", "https://example.invalid")
	r.Header.Set("Access-Control-Request-Method", "POST")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code < 400 || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("cross-origin preflight accepted: %d", w.Code)
	}
}
