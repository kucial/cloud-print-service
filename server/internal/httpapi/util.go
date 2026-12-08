package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

func contextWithTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}

type reqMeta struct {
	requestID  string
	route      string
	clientID   string
	authReason string
}

type reqMetaKey struct{}

func reqMetaFrom(ctx context.Context) *reqMeta {
	m, _ := ctx.Value(reqMetaKey{}).(*reqMeta)
	return m
}

// RequestIDFrom returns the X-Request-ID assigned to this HTTP request, if any.
func RequestIDFrom(ctx context.Context) string {
	if m := reqMetaFrom(ctx); m != nil {
		return m.requestID
	}
	return ""
}

func extractOrGenRequestID(r *http.Request) string {
	if id := strings.TrimSpace(r.Header.Get("X-Request-ID")); id != "" && len(id) <= 128 {
		return id
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "req_" + hex.EncodeToString(b[:])
}

// logRequests emits one structured line per request (no business payload data), attaches
// X-Request-ID for correlation, and recovers handler panics with full stack traces.
func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := extractOrGenRequestID(r)
		w.Header().Set("X-Request-ID", reqID)
		meta := &reqMeta{requestID: reqID}
		r = r.WithContext(context.WithValue(r.Context(), reqMetaKey{}, meta))
		rec := &statusRecorder{ResponseWriter: w, status: 200}

		defer func() {
			if rv := recover(); rv != nil {
				route := meta.route
				if route == "" {
					route = routeLabelOf(r)
				}
				if log != nil {
					log.Error("http.panic",
						"request_id", reqID,
						"method", r.Method,
						"route", route,
						"remote", r.RemoteAddr,
						"client_id", meta.clientID,
						"panic", rv,
						"stack", string(debug.Stack()),
					)
				}
				if !rec.wroteHeader {
					writeErr(rec, http.StatusInternalServerError, "internal_error", "internal server error")
				}
			}
		}()

		next.ServeHTTP(rec, r)
		if log == nil {
			return
		}
		lvl := slog.LevelInfo
		if rec.status >= 500 {
			lvl = slog.LevelError
		} else if rec.status >= 400 {
			lvl = slog.LevelWarn
		}
		route := meta.route
		if route == "" {
			route = routeLabelOf(r)
		}
		attrs := []any{
			"request_id", reqID,
			"method", r.Method,
			"route", route,
			"status", rec.status,
			"ms", time.Since(start).Milliseconds(),
			"remote", r.RemoteAddr,
		}
		if meta.clientID != "" {
			attrs = append(attrs, "client_id", meta.clientID)
		}
		if meta.authReason != "" {
			attrs = append(attrs, "reason", meta.authReason)
		}
		log.Log(r.Context(), lvl, "http", attrs...)
	})
}

func routeLabelOf(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	return "unmatched"
}
