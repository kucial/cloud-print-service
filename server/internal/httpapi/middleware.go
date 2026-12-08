package httpapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kucial/cloud-print-service/server/internal/observ"
	"github.com/kucial/cloud-print-service/server/internal/token"
)

type ctxKey int

const (
	ctxClient ctxKey = iota
)

// Client is the authenticated caller identity.
type Client struct {
	ID      string
	Role    string // client | admin
	TokenID string // set when authenticated with an issued token ("" for bootstrap keys)
	Kind    string // business | agent | agent-bootstrap | bootstrap
	AgentID string // set for agent / agent-bootstrap tokens
}

func (c Client) IsAdmin() bool { return c.Role == "admin" }

type keyEntry struct {
	token  string
	client Client
}

// Auth authenticates bearer tokens from two sources, checked in order:
//
//  1. bootstrap keys from config — break-glass access, works even with an empty store
//  2. issued tokens from the token service — what business systems actually use
//
// Only a SHA-256 hash of an issued token is stored, so the database never holds a
// usable credential.
type Auth struct {
	keys   []keyEntry
	tokens *token.Service
	rl     *rateLimiter
	met    *observ.Registry
}

// KeySpec is one bootstrap API key identity.
type KeySpec struct {
	ClientID string
	Role     string // client | admin
}

func NewAuth(keys map[string]KeySpec, tokens *token.Service, rps float64, burst int, met *observ.Registry) *Auth {
	a := &Auth{met: met, tokens: tokens}
	for secret, k := range keys {
		a.keys = append(a.keys, keyEntry{token: secret, client: Client{ID: k.ClientID, Role: k.Role}})
	}
	if rps > 0 {
		a.rl = newRateLimiter(rps, burst)
	}
	return a
}

// authenticate resolves a client from the Authorization header.
func (a *Auth) authenticate(r *http.Request) (Client, string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return Client{}, "missing_token", false
	}
	secret := strings.TrimSpace(h[len(prefix):])

	// 1. Bootstrap keys: constant-time comparison against every configured key.
	found := Client{}
	ok := false
	for _, k := range a.keys {
		if subtle.ConstantTimeCompare([]byte(secret), []byte(k.token)) == 1 {
			found = k.client
			ok = true
		}
	}
	if ok {
		found.Kind = token.KindBootstrap
		return found, "", true
	}

	// 2. Issued tokens.
	if a.tokens != nil {
		t, err := a.tokens.Verify(r.Context(), secret)
		if err == nil {
			// Carry the token's own kind through: it, not the role, decides what the
			// credential may reach (agent vs agent-bootstrap vs business).
			kind := t.Kind
			if kind == "" {
				kind = token.KindBusiness
			}
			return Client{ID: t.ClientID, Role: t.Role, TokenID: t.ID, Kind: kind, AgentID: t.AgentID}, "", true
		}
		// Metrics distinguish revoked/expired/unknown; the HTTP response does not,
		// so probing cannot tell a dead token from a nonexistent one.
		reason := tokenErrReason(err)
		a.met.Inc("cps_auth_failures_total", "reason", reason)
		return Client{}, reason, false
	}
	return Client{}, "unknown", false
}

func tokenErrReason(err error) string {
	switch {
	case errors.Is(err, token.ErrRevoked):
		return "revoked"
	case errors.Is(err, token.ErrExpired):
		return "expired"
	default:
		return "unknown"
	}
}

// Middleware returns a handler chain: rate limit → auth → metrics.
// It takes the mux so it can resolve the matched route pattern for a low-cardinality
// metric label (r.Pattern is empty before the mux runs).
func (a *Auth) Middleware(mux *http.ServeMux) http.Handler {
	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		meta := reqMetaFrom(r.Context())
		if meta != nil {
			meta.route = routeLabel(mux, r)
		}
		client, reason, ok := a.authenticate(r)
		if !ok {
			if meta != nil {
				meta.authReason = reason
			}
			writeErr(w, http.StatusUnauthorized, "unauthorized", "a valid bearer API key is required")
			return
		}
		if meta != nil {
			meta.clientID = client.ID
		}
		if a.rl != nil && !a.rl.allow(client.ID) {
			if meta != nil {
				meta.authReason = "rate_limited"
			}
			w.Header().Set("Retry-After", "1")
			writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many requests for client "+client.ID)
			return
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxClient, client)))
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		start := time.Now()
		guarded.ServeHTTP(rec, r)
		a.met.Inc("cps_http_requests_total", "route", routeLabel(mux, r), "status", itoa(rec.status))
		a.met.Observe("cps_http_request_seconds", time.Since(start).Seconds(), "route", routeLabel(mux, r))
	})
}

// RequireAdmin wraps admin-only handlers.
func RequireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := ClientFrom(r.Context())
		if !c.IsAdmin() || c.Kind == token.KindAgent || c.Kind == token.KindAgentBootstrap {
			writeErr(w, http.StatusForbidden, "forbidden", "this endpoint requires an admin API key")
			return
		}
		next(w, r)
	}
}

// RequireBusiness rejects edge-agent credentials from business/dispatch/event routes.
func RequireBusiness(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := ClientFrom(r.Context())
		if c.Kind == token.KindAgent || c.Kind == token.KindAgentBootstrap {
			writeErr(w, http.StatusForbidden, "forbidden", "agent credentials cannot access business endpoints")
			return
		}
		next(w, r)
	}
}

func ClientFrom(ctx context.Context) Client {
	c, _ := ctx.Value(ctxClient).(Client)
	return c
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.wroteHeader = true
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.wroteHeader = true
	return s.ResponseWriter.Write(b)
}

// Flush lets SSE work through the wrapping ResponseWriter.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// routeLabel returns a low-cardinality route label for metrics.
func routeLabel(mux *http.ServeMux, r *http.Request) string {
	if r.Pattern != "" { // already matched
		return r.Pattern
	}
	if _, pattern := mux.Handler(r); pattern != "" {
		return pattern
	}
	return "unmatched"
}

// rateLimiter is a per-client token bucket.
type rateLimiter struct {
	mu      sync.Mutex
	rps     float64
	burst   float64
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(rps float64, burst int) *rateLimiter {
	if burst <= 0 {
		burst = int(rps) * 3
	}
	if burst < 1 {
		burst = 1
	}
	return &rateLimiter{rps: rps, burst: float64(burst), buckets: map[string]*bucket{}}
}

func (l *rateLimiter) allow(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b, ok := l.buckets[id]
	if !ok {
		l.buckets[id] = &bucket{tokens: l.burst - 1, last: now}
		return true
	}
	b.tokens += now.Sub(b.last).Seconds() * l.rps
	if b.tokens > l.burst {
		b.tokens = l.burst
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// RequireEnroll guards the agent enrollment endpoint: an operator's admin key, or the
// one-time bootstrap token minted for that purpose. Nothing else in the API accepts a
// bootstrap token.
func RequireEnroll(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := ClientFrom(r.Context())
		if c.Kind == token.KindAgentBootstrap {
			next(w, r)
			return
		}
		if !c.IsAdmin() {
			writeErr(w, http.StatusForbidden, "forbidden",
				"enrollment requires an admin key or an agent bootstrap token (cpsctl agent enroll)")
			return
		}
		next(w, r)
	}
}

// RequireAgent gates the edge-agent surface. Agent credentials are a separate token class
// (kind=agent): they may register and report status, nothing else — an agent that could
// dispatch a job or read business data would be a much bigger blast radius than it needs.
func RequireAgent(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := ClientFrom(r.Context())
		if c.Kind != token.KindAgent && c.Kind != token.KindAgentBootstrap {
			writeErr(w, http.StatusForbidden, "forbidden",
				"this endpoint requires an agent credential (cpsctl agent enroll)")
			return
		}
		next(w, r)
	}
}
