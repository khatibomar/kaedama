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
				handler.serveProxyCache(recorder, req, key, func() {
					mu.Lock()
					fetches++
					mu.Unlock()
					<-release

					handler.cache.Set(key, &CachedResponse{
						Status: http.StatusOK,
						Body:   []byte(body),
					}, int64(len(body)))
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

	t.Run("no overrides keeps the bare target", func(t *testing.T) {
		t.Parallel()

		if got := buildCacheKey(target, "", ""); got != target {
			t.Errorf("expected %q, got %q", target, got)
		}
	})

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
