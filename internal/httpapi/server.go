package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/sirdont0/sepolia-ledger/internal/chain"
	"github.com/sirdont0/sepolia-ledger/internal/postgres"
)

//go:embed web/*
var webFiles embed.FS

type Store interface {
	ReadSnapshot(context.Context) (json.RawMessage, error)
	ReadDepositPage(context.Context, *int64, *int32) (json.RawMessage, error)
	LookupActivation(context.Context, string) (string, uint64, bool, error)
	ActivateOrder(context.Context, string, chain.ActivationAnchor) (string, uint64, bool, error)
}

type Chain interface {
	LatestHeader(context.Context) (chain.ActivationAnchor, error)
}

type Server struct {
	store         Store
	chain         Chain
	processReady  func() bool
	allowedHost   map[string]struct{}
	allowedOrigin map[string]struct{}
	logger        *slog.Logger
	template      *template.Template
	crossOrigin   *http.CrossOriginProtection
	stateLimiter  *fixedWindowLimiter
	orderLimiter  *fixedWindowLimiter
}

// SetProcessReadyCheck installs a process-local startup/lifecycle gate. A nil
// check preserves the standalone server behavior used by isolated handlers;
// the production entry point always installs the scanner-owned gate.
func (s *Server) SetProcessReadyCheck(check func() bool) {
	s.processReady = check
}

func (s *Server) isProcessReady() bool {
	return s.processReady == nil || s.processReady()
}

func New(store Store, chainClient Chain, listenAddr string, logger *slog.Logger) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil || (host != "127.0.0.1" && host != "0.0.0.0") {
		return nil, errors.New("HTTP server must bind to loopback or the explicitly loopback-published container interface")
	}
	parsedPort, err := strconv.Atoi(port)
	if err != nil || parsedPort < 1 || parsedPort > 65535 {
		return nil, errors.New("invalid HTTP listener port")
	}
	tmpl, err := template.ParseFS(webFiles, "web/index.html")
	if err != nil {
		return nil, fmt.Errorf("parse web template: %w", err)
	}
	cop := http.NewCrossOriginProtection()
	if err := cop.AddTrustedOrigin("http://127.0.0.1:" + port); err != nil {
		return nil, fmt.Errorf("configure loopback origin: %w", err)
	}
	if err := cop.AddTrustedOrigin("http://localhost:" + port); err != nil {
		return nil, fmt.Errorf("configure localhost origin: %w", err)
	}
	return &Server{
		store: store, chain: chainClient, logger: logger, template: tmpl,
		allowedHost:   map[string]struct{}{"127.0.0.1:" + port: {}, "localhost:" + port: {}},
		allowedOrigin: map[string]struct{}{"http://127.0.0.1:" + port: {}, "http://localhost:" + port: {}},
		crossOrigin:   cop,
		stateLimiter:  newFixedWindowLimiter(30, time.Minute),
		orderLimiter:  newFixedWindowLimiter(5, time.Minute),
	}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /assets/app.js", s.handleAsset("web/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /assets/styles.css", s.handleAsset("web/styles.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /api/v1/state", s.handleState)
	mux.HandleFunc("GET /api/v1/deposits", s.handleDepositPage)
	mux.HandleFunc("GET /favicon.ico", s.handleAsset("web/favicon.svg", "image/svg+xml"))
	mux.Handle("POST /api/v1/orders", s.crossOrigin.Handler(http.HandlerFunc(s.handleActivateOrder)))
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	return s.requestID(s.securityHeaders(s.hostGuard(mux)))
}

func (s *Server) HTTPServer(listenAddr string) *http.Server {
	return &http.Server{
		Addr: listenAddr, Handler: s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}

func (s *Server) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.allowedHost[r.Host]; !ok {
			http.Error(w, "invalid host", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw [16]byte
		if _, err := rand.Read(raw[:]); err == nil {
			requestID := hex.EncodeToString(raw[:])
			w.Header().Set("X-Request-ID", requestID)
			r.Header.Set("X-Request-ID", requestID)
		} else {
			w.Header().Set("X-Request-ID", "unavailable")
			r.Header.Set("X-Request-ID", "unavailable")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		header.Set("Cross-Origin-Resource-Policy", "same-origin")
		header.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	token := ""
	if cookie, err := r.Cookie("ledger_csrf"); err == nil && validCSRFToken(cookie.Value) {
		token = cookie.Value
	} else {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			http.Error(w, "temporarily unavailable", http.StatusInternalServerError)
			return
		}
		token = base64.RawURLEncoding.EncodeToString(raw[:])
	}
	// The demo intentionally uses plain HTTP on a loopback-only listener. This
	// is a CSRF nonce, not an authentication/session credential. A TLS deployment
	// must set Secure=true; Host/Origin and SameSite/HttpOnly are checked here.
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- loopback-only HTTP CSRF nonce
		Name: "ledger_csrf", Value: token, Path: "/", MaxAge: 8 * 60 * 60,
		HttpOnly: true, Secure: false, SameSite: http.SameSiteStrictMode,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.template.Execute(w, struct{ CSRF string }{CSRF: token}); err != nil {
		s.logger.Error("render index failed", "error", err)
	}
}

func (s *Server) handleAsset(path, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := webFiles.ReadFile(path)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeAPIError(w, r, http.StatusBadRequest, "UNKNOWN_QUERY_PARAMETER", "query parameters are not supported")
		return
	}
	if !s.stateLimiter.Allow(time.Now()) {
		writeAPIError(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "state request rate limit exceeded")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	snapshot, err := s.store.ReadSnapshot(ctx)
	if err != nil {
		s.logger.Warn("state snapshot unavailable", "error", safeError(err))
		writeAPIError(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "ledger state temporarily unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(snapshot)
}

func (s *Server) handleDepositPage(w http.ResponseWriter, r *http.Request) {
	var block *int64
	var index *int32
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err == nil && r.URL.RawQuery != "" {
		if len(q) != 2 || len(q["beforeBlock"]) != 1 || len(q["beforeIndex"]) != 1 {
			err = errors.New("invalid cursor")
		} else {
			b, be := strconv.ParseInt(q.Get("beforeBlock"), 10, 64)
			i, ie := strconv.ParseInt(q.Get("beforeIndex"), 10, 32)
			if be != nil || ie != nil || b < 0 || i < 0 || strconv.FormatInt(b, 10) != q.Get("beforeBlock") || strconv.FormatInt(i, 10) != q.Get("beforeIndex") {
				err = errors.New("invalid cursor")
			} else {
				ix := int32(i)
				block, index = &b, &ix
			}
		}
	}
	if err != nil {
		writeAPIError(w, r, 400, "INVALID_CURSOR", "provide both canonical beforeBlock and beforeIndex, or neither")
		return
	}
	if !s.stateLimiter.Allow(time.Now()) {
		writeAPIError(w, r, 429, "RATE_LIMITED", "read request rate limit exceeded")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	page, err := s.store.ReadDepositPage(ctx, block, index)
	if err != nil {
		s.logger.Warn("deposit page unavailable", "error", safeError(err))
		writeAPIError(w, r, 503, "STATE_UNAVAILABLE", "ledger history temporarily unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(page)
}

func (s *Server) handleActivateOrder(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeAPIError(w, r, http.StatusBadRequest, "UNKNOWN_QUERY_PARAMETER", "query parameters are not supported")
		return
	}
	if !s.validOrigin(r) {
		writeAPIError(w, r, http.StatusForbidden, "ORIGIN_REJECTED", "same-origin request required")
		return
	}
	if !s.orderLimiter.Allow(time.Now()) {
		writeAPIError(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "order activation rate limit exceeded")
		return
	}
	contentTypes := r.Header.Values("Content-Type")
	contentType, _, contentTypeErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(contentTypes) != 1 || contentTypeErr != nil || contentType != "application/json" {
		writeAPIError(w, r, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "application/json required")
		return
	}
	cookie, err := r.Cookie("ledger_csrf")
	csrfHeaders := r.Header.Values("X-CSRF-Token")
	csrfCookies := 0
	for _, candidate := range r.Cookies() {
		if candidate.Name == "ledger_csrf" {
			csrfCookies++
		}
	}
	if err != nil || csrfCookies != 1 || len(csrfHeaders) != 1 || !validCSRFToken(cookie.Value) || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(csrfHeaders[0])) != 1 {
		writeAPIError(w, r, http.StatusForbidden, "CSRF_REJECTED", "invalid request token")
		return
	}
	idempotencyHeaders := r.Header.Values("Idempotency-Key")
	if len(idempotencyHeaders) != 1 || !postgres.ParseUUID(idempotencyHeaders[0]) {
		writeAPIError(w, r, http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", "Idempotency-Key must contain one UUID")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIError(w, r, http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "request body exceeds 1 KiB")
		} else {
			writeAPIError(w, r, http.StatusBadRequest, "INVALID_BODY", "could not read request body")
		}
		return
	}
	var emptyObject map[string]json.RawMessage
	if err := json.Unmarshal(body, &emptyObject); err != nil || emptyObject == nil || len(emptyObject) != 0 {
		writeAPIError(w, r, http.StatusBadRequest, "INVALID_BODY", "request body must be an empty JSON object")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	existingID, existingHeight, found, err := s.store.LookupActivation(ctx, idempotencyHeaders[0])
	if err != nil {
		s.logger.Warn("order idempotency lookup failed", "error", safeError(err))
		writeAPIError(w, r, http.StatusServiceUnavailable, "ORDER_LOOKUP_UNAVAILABLE", "order state temporarily unavailable")
		return
	}
	if found {
		writeJSON(w, http.StatusOK, map[string]any{"orderId": existingID, "activationHeight": strconv.FormatUint(existingHeight, 10), "replayed": true})
		return
	}
	// Existing idempotency keys remain replayable during recovery, but a new
	// order must never be activated until this process has completed startup
	// verification and the scanner has persisted a fresh READY state.
	if !s.isProcessReady() {
		writeAPIError(w, r, http.StatusServiceUnavailable, "LEDGER_NOT_READY", "ledger process is still verifying or recovering")
		return
	}
	anchor, err := s.chain.LatestHeader(ctx)
	if err != nil {
		s.logger.Warn("order activation head unavailable", "error", safeError(err))
		writeAPIError(w, r, http.StatusServiceUnavailable, "CHAIN_HEAD_UNAVAILABLE", "Sepolia head temporarily unavailable")
		return
	}
	orderID, activationHeight, replayed, err := s.store.ActivateOrder(ctx, idempotencyHeaders[0], anchor)
	if err != nil {
		if postgres.IsOrderConflict(err) {
			if postgres.IsLedgerHalted(err) {
				writeAPIError(w, r, http.StatusServiceUnavailable, "LEDGER_HALTED", "ledger is halted; activation is disabled")
			} else if postgres.IsLedgerNotReady(err) {
				writeAPIError(w, r, http.StatusServiceUnavailable, "LEDGER_NOT_READY", "ledger is not synchronized or its heartbeat is stale")
			} else {
				writeAPIError(w, r, http.StatusConflict, "ORDER_CONFLICT", "an active order already exists or the activation request is stale")
			}
			return
		}
		s.logger.Warn("order activation failed", "error", safeError(err))
		writeAPIError(w, r, http.StatusServiceUnavailable, "ORDER_ACTIVATION_UNAVAILABLE", "order activation temporarily unavailable")
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"orderId": orderID, "activationHeight": strconv.FormatUint(activationHeight, 10), "replayed": replayed})
}

func (s *Server) validOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) != 1 {
		return false
	}
	origin := origins[0]
	if _, ok := s.allowedOrigin[origin]; !ok {
		return false
	}
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) > 1 || (len(sites) == 1 && sites[0] != "same-origin") {
		return false
	}
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "http" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

// Keep this freshness bound aligned with the SQL activation guard.
func scannerReady(status string, updatedAt, now time.Time) bool {
	return status == "READY" && !updatedAt.IsZero() &&
		!updatedAt.Before(now.Add(-3*time.Minute)) && !updatedAt.After(now.Add(30*time.Second))
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if !s.isProcessReady() {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	snapshot, err := s.store.ReadSnapshot(ctx)
	if err != nil {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	var state struct {
		Scanner struct {
			Status    string    `json:"status"`
			UpdatedAt time.Time `json:"updatedAt"`
		} `json:"scanner"`
	}
	if err := json.Unmarshal(snapshot, &state); err != nil || !scannerReady(state.Scanner.Status, state.Scanner.UpdatedAt, time.Now()) {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ready\n")
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	snapshot, err := s.store.ReadSnapshot(ctx)
	ready := 0
	var cursor, deposits float64
	if err == nil {
		var data struct {
			Scanner struct {
				Status       string    `json:"status"`
				CursorHeight string    `json:"cursorHeight"`
				UpdatedAt    time.Time `json:"updatedAt"`
			} `json:"scanner"`
			TotalDeposits string `json:"totalDeposits"`
		}
		if json.Unmarshal(snapshot, &data) == nil {
			if scannerReady(data.Scanner.Status, data.Scanner.UpdatedAt, time.Now()) {
				ready = 1
			}
			cursor, _ = strconv.ParseFloat(data.Scanner.CursorHeight, 64)
			deposits, _ = strconv.ParseFloat(data.TotalDeposits, 64)
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprintf(w, "# HELP sepolia_ledger_ready Whether the ledger scanner is ready.\n# TYPE sepolia_ledger_ready gauge\nsepolia_ledger_ready %d\n# HELP sepolia_ledger_cursor_height Last committed block height.\n# TYPE sepolia_ledger_cursor_height gauge\nsepolia_ledger_cursor_height %g\n# HELP sepolia_ledger_deposits_total Total number of committed deposits.\n# TYPE sepolia_ledger_deposits_total gauge\nsepolia_ledger_deposits_total %g\n", ready, cursor, deposits)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeAPIError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"code": code, "error": message, "requestId": r.Header.Get("X-Request-ID"),
	})
}

type fixedWindowLimiter struct {
	limit       int
	window      time.Duration
	windowStart time.Time
	count       int
	mu          sync.Mutex
}

func newFixedWindowLimiter(limit int, window time.Duration) *fixedWindowLimiter {
	return &fixedWindowLimiter{limit: limit, window: window}
}

func (l *fixedWindowLimiter) Allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.windowStart.IsZero() || now.Sub(l.windowStart) >= l.window || now.Before(l.windowStart) {
		l.windowStart = now
		l.count = 0
	}
	if l.count >= l.limit {
		return false
	}
	l.count++
	return true
}

func validCSRFToken(value string) bool {
	if len(value) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(decoded) == 32
}

func safeError(err error) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	if len(message) > 240 {
		message = message[:240]
	}
	return message
}
