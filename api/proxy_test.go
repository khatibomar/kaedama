package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/khatibomar/kaedama/cache"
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
