package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/khatibomar/kaedama/proxy"
)

// CachedResponse represents a cached HTTP response
type CachedResponse struct {
	ContentType string
	Headers     map[string]string
	Status      int
	Body        []byte
}

// remoteHeaderDenylist contains headers that the remote host must not be
// allowed to set on our responses. These are managed exclusively by our own
// middleware (e.g. corsMiddleware).
var remoteHeaderDenylist = map[string]struct{}{
	"Access-Control-Allow-Origin":      {},
	"Access-Control-Allow-Methods":     {},
	"Access-Control-Allow-Headers":     {},
	"Access-Control-Allow-Credentials": {},
	"Access-Control-Max-Age":           {},
	"Access-Control-Expose-Headers":    {},
	"Content-Type":                     {},
	"Content-Length":                   {},
}

// stripRemoteHeaders copies headers from a remote response map into w,
// skipping any header that we manage ourselves.
func stripRemoteHeaders(w http.ResponseWriter, headers map[string]string) {
	for k, v := range headers {
		if _, denied := remoteHeaderDenylist[k]; !denied {
			w.Header().Set(k, v)
		}
	}
}

func (api *api) handleProxy(w http.ResponseWriter, r *http.Request) {
	urls, ok := r.URL.Query()["url"]
	if !ok {
		http.Error(w, "must provide url", http.StatusBadRequest)
		return
	}

	if len(urls) != 1 {
		http.Error(w, "must contain only one url", http.StatusBadRequest)
		return
	}

	targetURL := urls[0]
	parsedOriginalURL, err := url.Parse(targetURL)
	if err != nil {
		http.Error(w, "invalid url", http.StatusBadRequest)
		return
	}

	customOrigin := r.URL.Query().Get("origin")
	customReferer := r.URL.Query().Get("referer")

	// The same upstream URL is rewritten into different proxy URLs depending
	// on the origin/referer overrides, so cached entries must be scoped to
	// them as well. Otherwise a body cached without overrides would be
	// replayed for a request that has them, and the rewritten inner
	// segments would silently lose their origin/referer.
	cacheKey := buildCacheKey(targetURL, customOrigin, customReferer)

	api.serveProxyCache(w, r, cacheKey, func() {
		api.fetchProxy(w, r, parsedOriginalURL, targetURL, customOrigin, customReferer, cacheKey)
	})
}

func (api *api) serveProxyCache(w http.ResponseWriter, r *http.Request, key string, fetch func()) {
	if api.writeCachedResponse(w, key) {
		return
	}

	done := make(chan struct{})
	active, waiting := api.cacheFills.LoadOrStore(key, done)
	if waiting {
		select {
		case <-active.(chan struct{}):
		case <-r.Context().Done():
			return
		}
	} else {
		defer func() {
			api.cacheFills.Delete(key)
			close(done)
		}()
	}

	// Check again after a concurrent request had a chance to fill the cache.
	if !api.writeCachedResponse(w, key) {
		fetch()
	}
}

func (api *api) writeCachedResponse(w http.ResponseWriter, key string) bool {
	cached, _ := api.cache.Get(key)
	cachedResp, ok := cached.(*CachedResponse)
	if !ok {
		return false
	}

	w.Header().Set("Content-Type", cachedResp.ContentType)
	stripRemoteHeaders(w, cachedResp.Headers)
	w.Header().Set("X-Cache", "HIT")
	w.WriteHeader(cachedResp.Status)
	_, _ = w.Write(cachedResp.Body) //nolint:gosec // G705: proxy passthrough by design

	return true
}

func (api *api) fetchProxy(
	w http.ResponseWriter,
	r *http.Request,
	parsedOriginalURL *url.URL,
	targetURL, customOrigin, customReferer, cacheKey string,
) {
	resp, err := api.proxyService.URL(r.Context(), parsedOriginalURL, customOrigin, customReferer)
	if err != nil {
		if _, ok := errors.AsType[*proxy.ValidationError](err); ok {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", resp.ContentType)
	stripRemoteHeaders(w, resp.Headers)
	w.Header().Set("X-Cache", "MISS")
	if resp.Status == http.StatusTooManyRequests {
		w.Header().Set("Cache-Control", "no-store")
	}

	if resp.Body != nil {
		defer resp.Body.Close()
	}

	var responseBody []byte

	if resp.Content != nil {
		const proxyURI = "/proxy"
		switch {
		case (proxy.IsM3U8ContentType(resp.ContentType) || proxy.IsM3U8URL(targetURL)) && proxy.IsActualM3U8Content(resp.Content):
			processedContent := api.proxyService.ProcessM3U8(resp.Content, parsedOriginalURL, proxyURI, customOrigin, customReferer)
			responseBody = []byte(processedContent)
		case proxy.IsActualVTTContent(resp.Content):
			processedContent := api.proxyService.ProcessVTT(resp.Content, parsedOriginalURL, proxyURI, customOrigin, customReferer)
			responseBody = []byte(processedContent)
			resp.ContentType = proxy.VTTContentType
			w.Header().Set("Content-Type", resp.ContentType)
		default:
			responseBody = resp.Content
		}

		w.WriteHeader(resp.Status)

		if resp.Status >= 200 && resp.Status < 300 {
			cachedResp := &CachedResponse{
				ContentType: resp.ContentType,
				Headers:     resp.Headers,
				Status:      resp.Status,
				Body:        responseBody,
			}
			api.cache.Set(cacheKey, cachedResp, int64(len(responseBody)))
		}

		_, _ = w.Write(responseBody) //nolint:gosec // proxy passthrough by design
		return
	}

	w.WriteHeader(resp.Status)

	if resp.Status < 200 || resp.Status >= 300 {
		_, _ = io.Copy(w, resp.Body)
		return
	}

	var buf bytes.Buffer
	lw := &limitedWriter{
		w:       w,
		buf:     &buf,
		maxSize: api.maxCacheSize,
	}

	if _, err := io.Copy(lw, resp.Body); err != nil {
		return
	}

	if !lw.dropped {
		cachedResp := &CachedResponse{
			ContentType: resp.ContentType,
			Headers:     resp.Headers,
			Status:      resp.Status,
			Body:        buf.Bytes(),
		}
		api.cache.Set(cacheKey, cachedResp, int64(buf.Len()))
	}
}

// buildCacheKey scopes a cache entry to the origin/referer overrides that
// were used to produce it. Requests without overrides keep using the bare
// target URL as the key.
func buildCacheKey(targetURL, customOrigin, customReferer string) string {
	if customOrigin == "" && customReferer == "" {
		return targetURL
	}

	return targetURL + "|origin=" + customOrigin + "|referer=" + customReferer
}

func (api *api) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	cacheSize := api.cache.Size()
	response := fmt.Sprintf(`{"status":"ok","cache_entries":%d}`, cacheSize)
	_, _ = w.Write([]byte(response))
}

func (api *api) handleCacheClear(w http.ResponseWriter, r *http.Request) {
	api.cache.Clear()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	response := `{"status":"ok","message":"cache cleared"}`
	_, _ = w.Write([]byte(response))
}

type limitedWriter struct {
	w       io.Writer
	buf     *bytes.Buffer
	maxSize int64
	dropped bool
}

func (lw *limitedWriter) Write(p []byte) (n int, err error) {
	n, err = lw.w.Write(p)
	if err != nil {
		return n, err
	}
	if !lw.dropped {
		if lw.maxSize > 0 && int64(lw.buf.Len()+n) > lw.maxSize {
			lw.dropped = true
			lw.buf.Reset()
		} else {
			lw.buf.Write(p[:n])
		}
	}
	return n, nil
}
