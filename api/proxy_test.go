package api

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/khatibomar/kaedama/cache"
	"github.com/khatibomar/kaedama/proxy"
)

func TestServeProxyCacheCoalescesConcurrentMisses(t *testing.T) {
	t.Parallel()

	handler := &api{cache: cache.New(time.Minute, 1024)}
	synctest.Test(t, func(t *testing.T) {
		const key = "https://example.com/segment.png?mod=1"
		const body = "segment"

		release := make(chan struct{})
		fetches := 0
		var mu sync.Mutex
		var requests sync.WaitGroup
		responses := make([]*httptest.ResponseRecorder, 3)
		for i := range responses {
			recorder := httptest.NewRecorder()
			responses[i] = recorder
			requests.Go(func() {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/proxy", nil)
				handler.serveProxyCache(recorder, req, key, func(fill *cacheFill) {
					mu.Lock()
					fetches++
					mu.Unlock()
					<-release

					handler.storeProxyResponse(key, fill, &CachedResponse{
						Status: http.StatusOK,
						Body:   []byte(body),
					}, time.Time{})
					recorder.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(recorder, body)
				})
			})
		}

		synctest.Wait()
		close(release)
		requests.Wait()

		if fetches != 1 {
			t.Errorf("upstream requests = %d, want 1", fetches)
		}
		for _, response := range responses {
			if response.Code != http.StatusOK || response.Body.String() != body {
				t.Errorf("response = %d %q, want 200 %q", response.Code, response.Body, body)
			}
		}
	})
}

func TestBuildCacheKey(t *testing.T) {
	t.Parallel()

	const target = "https://example.com/stream.m3u8"

	t.Run("overrides scope the key", func(t *testing.T) {
		t.Parallel()

		base := buildCacheKey(target, "", "")
		withOrigin := buildCacheKey(target, "https://a.example", "")
		withReferer := buildCacheKey(target, "", "https://b.example/")
		withBoth := buildCacheKey(target, "https://a.example", "https://b.example/")

		keys := map[string]struct{}{
			base:        {},
			withOrigin:  {},
			withReferer: {},
			withBoth:    {},
		}
		if len(keys) != 4 {
			t.Errorf("expected 4 distinct cache keys, got %d", len(keys))
		}
	})

	t.Run("same overrides produce the same key", func(t *testing.T) {
		t.Parallel()

		a := buildCacheKey(target, "https://a.example", "https://b.example/")
		b := buildCacheKey(target, "https://a.example", "https://b.example/")
		if a != b {
			t.Errorf("expected %q, got %q", a, b)
		}
	})
}

func TestServeProxyCacheSharesRateLimitWithWaiters(t *testing.T) {
	t.Parallel()

	handler := &api{cache: cache.New(time.Minute, 1024)}
	synctest.Test(t, func(t *testing.T) {
		const key = "segment"
		const retryAfter = "12"

		release := make(chan struct{})
		var requests sync.WaitGroup
		leader, waiter := httptest.NewRecorder(), httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/proxy", nil)
		requests.Go(func() {
			handler.serveProxyCache(leader, req, key, func(fill *cacheFill) {
				<-release
				fill.retryAfter = new(retryAfter)
				leader.WriteHeader(http.StatusTooManyRequests)
			})
		})
		synctest.Wait()
		requests.Go(func() {
			handler.serveProxyCache(waiter, req, key, func(*cacheFill) {
				t.Error("waiter made another upstream request")
			})
		})
		synctest.Wait()
		close(release)
		requests.Wait()

		if waiter.Code != http.StatusTooManyRequests || waiter.Header().Get("Retry-After") != retryAfter {
			t.Errorf("waiter status = %d, headers = %v", waiter.Code, waiter.Header())
		}
		if waiter.Header().Get("Cache-Control") != "no-store" || handler.cache.Size() != 0 {
			t.Error("rate-limit response must not be stored")
		}
	})
}

func TestFetchProxyAbortsFailedBodyCopy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		cacheControl string
	}{
		{name: "cacheable", cacheControl: "max-age=60"},
		{name: "non-cacheable", cacheControl: "no-store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const contentLength = 1 << 20
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Cache-Control", tc.cacheControl)
				w.Header().Set("Content-Length", strconv.Itoa(contentLength))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(bytes.Repeat([]byte("a"), 64<<10))
				panic(http.ErrAbortHandler)
			}))
			defer upstream.Close()

			tunnel := newTestTunnelProxy(t, upstream.Listener.Addr().String())
			defer tunnel.Close()

			logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
			service, err := proxy.New(logger, tunnel.URL, "192.0.2.1", "", time.Second)
			if err != nil {
				t.Fatalf("create proxy service: %v", err)
			}

			handler := &api{
				proxyService: service,
				cache:        cache.New(time.Minute, 1<<20),
				maxCacheSize: 1 << 20,
			}
			server := httptest.NewServer(http.HandlerFunc(handler.handleProxy))
			defer server.Close()

			target := url.QueryEscape("https://192.0.2.1/stream")
			resp, err := server.Client().Get(server.URL + "/proxy?url=" + target)
			if err != nil {
				t.Fatalf("request proxy: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if _, err := io.ReadAll(resp.Body); err == nil {
				t.Fatal("expected read error from truncated body")
			}
			if handler.cache.Size() != 0 {
				t.Errorf("cache size = %d, want 0", handler.cache.Size())
			}
		})
	}
}

// newTestTunnelProxy starts an HTTP CONNECT proxy that tunnels to targetAddr.
func newTestTunnelProxy(t *testing.T, targetAddr string) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "connect only", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.Dial("tcp", targetAddr)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			upstream.Close()
			http.Error(w, "hijacking not supported", http.StatusInternalServerError)
			return
		}
		client, buf, err := hijacker.Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		if _, err := buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			client.Close()
			upstream.Close()
			return
		}
		if err := buf.Flush(); err != nil {
			client.Close()
			upstream.Close()
			return
		}
		go func() {
			defer upstream.Close()
			defer client.Close()
			_, _ = io.Copy(upstream, buf)
		}()
		go func() {
			defer upstream.Close()
			defer client.Close()
			_, _ = io.Copy(client, upstream)
		}()
	}))
}

func TestCacheClearDiscardsOldFill(t *testing.T) {
	t.Parallel()

	handler := &api{cache: cache.New(time.Minute, 1024)}
	const key = "segment"
	oldFill, _ := handler.startCacheFill(key)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/cache/clear", nil)
	handler.handleCacheClear(httptest.NewRecorder(), req)
	newFill, waiting := handler.startCacheFill(key)
	if waiting {
		t.Fatal("request after the clear joined the old fill")
	}

	response := &CachedResponse{Status: http.StatusOK, Body: []byte("segment")}
	handler.storeProxyResponse(key, oldFill, response, time.Time{})
	handler.finishCacheFill(key, oldFill)
	if _, ok := handler.cache.Get(key); ok {
		t.Fatal("old fill repopulated the cleared cache")
	}
	if active, waiting := handler.startCacheFill(key); !waiting || active != newFill {
		t.Fatal("finishing the old fill removed the new fill")
	}
	handler.storeProxyResponse(key, newFill, response, time.Time{})
	handler.finishCacheFill(key, newFill)
	if cached, ok := handler.cache.Get(key); !ok || cached != response {
		t.Fatal("fill started after clear did not populate the cache")
	}
}
