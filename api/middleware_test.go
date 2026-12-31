package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func TestProxyOriginMiddleware(t *testing.T) {
	t.Parallel()

	const allowed = "https://allowed.example, https://other.example"
	tests := []struct {
		name       string
		allowed    string
		origin     string
		referer    string
		wantStatus int
	}{
		{name: "wildcard allows foreign origin", allowed: "*", origin: "https://evil.example", wantStatus: http.StatusOK},
		{name: "allowed origin", allowed: allowed, origin: "https://allowed.example", wantStatus: http.StatusOK},
		{name: "foreign origin", allowed: allowed, origin: "https://evil.example", wantStatus: http.StatusForbidden},
		{
			name:       "look-alike suffix domain",
			allowed:    allowed,
			origin:     "https://allowed.example.evil.com",
			wantStatus: http.StatusForbidden,
		},
		{name: "null origin", allowed: allowed, origin: "null", wantStatus: http.StatusForbidden},
		{name: "allowed referer only", allowed: allowed, referer: "https://allowed.example/path/page.html", wantStatus: http.StatusOK},
		{name: "foreign referer", allowed: allowed, referer: "https://evil.example/page.html", wantStatus: http.StatusForbidden},
		{
			name:       "look-alike referer",
			allowed:    allowed,
			referer:    "https://allowed.example.evil.com/page.html",
			wantStatus: http.StatusForbidden,
		},
		{name: "neither header", allowed: allowed, wantStatus: http.StatusForbidden},
		{
			name:       "foreign origin with allowed referer",
			allowed:    allowed,
			origin:     "https://evil.example",
			referer:    "https://allowed.example/",
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			nextCalled := false
			handler := proxyOriginMiddleware(tt.allowed)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/proxy", nil)
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			if tt.referer != "" {
				req.Header.Set("Referer", tt.referer)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tt.wantStatus)
			}
			if tt.wantStatus == http.StatusForbidden {
				if nextCalled {
					t.Error("next handler called for forbidden request")
				}
				if recorder.Header().Get("Cache-Control") != "no-store" {
					t.Errorf("Cache-Control = %q, want no-store", recorder.Header().Get("Cache-Control"))
				}
			}
		})
	}
}

func TestOriginMiddlewareOnlyAppliesToProxyRoute(t *testing.T) {
	t.Parallel()

	const allowed = "https://allowed.example"
	logger := slog.New(slog.DiscardHandler)
	handler := New(logger, nil, allowed, time.Minute, 1<<20)

	tests := []struct {
		name       string
		path       string
		origin     string
		wantStatus int
	}{
		{name: "health ignores foreign origin", path: "/health", origin: "https://evil.example", wantStatus: http.StatusOK},
		{name: "cache clear ignores foreign origin", path: "/cache/clear", origin: "https://evil.example", wantStatus: http.StatusOK},
		{name: "proxy rejects foreign origin", path: "/proxy", origin: "https://evil.example", wantStatus: http.StatusForbidden},
		{name: "proxy passes allowed origin", path: "/proxy", origin: "https://allowed.example", wantStatus: http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, nil)
			req.Header.Set("Origin", tt.origin)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tt.wantStatus)
			}
		})
	}
}

func TestCORSVaryHeadersSurviveRemoteVary(t *testing.T) {
	t.Parallel()

	handler := corsMiddleware("https://allowed.example")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stripRemoteHeaders(w, map[string]string{"Vary": "Accept-Encoding"})
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil)
	req.Header.Set("Origin", "https://allowed.example")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	values := recorder.Header().Values("Vary")
	for _, want := range []string{"Origin", "Referer", "Accept-Encoding"} {
		if !slices.Contains(values, want) {
			t.Errorf("Vary values = %v, missing %q", values, want)
		}
	}
}
