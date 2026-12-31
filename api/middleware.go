package api

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func loggingMiddleware(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			log.DebugContext(r.Context(),
				"Request started",
				slog.String("method", r.Method),
				slog.String("uri", r.RequestURI),
				slog.String("host", r.Host),
				slog.String("remote", r.RemoteAddr),
			)

			lrw := &loggingResponseWriter{ResponseWriter: w, status: http.StatusOK}
			defer func() {
				log.DebugContext(r.Context(),
					"Request completed",
					slog.String("method", r.Method),
					slog.String("uri", r.RequestURI),
					slog.Int("status", lrw.status),
					slog.Int("size", lrw.size),
					slog.String("latency", time.Since(start).String()),
				)
			}()
			next.ServeHTTP(lrw, r)
		})
	}
}

type loggingResponseWriter struct {
	http.ResponseWriter
	status int
	size   int
}

func (lrw *loggingResponseWriter) WriteHeader(code int) {
	lrw.status = code
	lrw.ResponseWriter.WriteHeader(code)
}

func (lrw *loggingResponseWriter) Write(b []byte) (int, error) {
	n, err := lrw.ResponseWriter.Write(b)
	lrw.size += n
	return n, err
}

func matchesAllowedOrigin(allowedOrigins, origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" || origin == "null" {
		return false
	}
	for allowedOrigin := range strings.SplitSeq(allowedOrigins, ",") {
		if origin == strings.TrimSpace(allowedOrigin) {
			return true
		}
	}
	return false
}

func refererOrigin(referer string) string {
	u, err := url.Parse(strings.TrimSpace(referer))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func proxyOriginMiddleware(allowedOrigins string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if allowedOrigins != "*" && !proxyRequestOriginAllowed(allowedOrigins, r) {
				w.Header().Set("Cache-Control", "no-store")
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func proxyRequestOriginAllowed(allowedOrigins string, r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" {
		return matchesAllowedOrigin(allowedOrigins, origin)
	}
	referer := r.Header.Get("Referer")
	if referer == "" {
		return false
	}
	return matchesAllowedOrigin(allowedOrigins, refererOrigin(referer))
}

func corsMiddleware(allowedOrigins string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")

			// Set CORS headers
			if allowedOrigins == "*" {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				w.Header().Add("Vary", "Origin")
				w.Header().Add("Vary", "Referer")
				if matchesAllowedOrigin(allowedOrigins, origin) {
					w.Header().Set("Access-Control-Allow-Origin", strings.TrimSpace(origin))
				}
			}

			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS, HEAD")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Requested-With, Accept, Origin")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Max-Age", "3600")

			// Handle preflight requests
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
