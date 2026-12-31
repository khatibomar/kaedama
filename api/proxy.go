package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/khatibomar/kaedama/proxy"
)

// CachedResponse represents a cached HTTP response
type CachedResponse struct {
	ContentType string
	Headers     map[string]string
	Status      int
	Body        []byte
	StoredAt    time.Time
	InitialAge  time.Duration
}

type cacheFill struct {
	done       chan struct{}
	epoch      uint64
	retryAfter *string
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
		if strings.EqualFold(k, "Vary") {
			w.Header().Add("Vary", v)
			continue
		}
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

	cacheKey := buildCacheKey(targetURL, customOrigin, customReferer)

	api.serveProxyCache(w, r, cacheKey, func(fill *cacheFill) {
		api.fetchProxy(w, r, parsedOriginalURL, targetURL, customOrigin, customReferer, cacheKey, fill)
	})
}

func (api *api) serveProxyCache(w http.ResponseWriter, r *http.Request, key string, fetch func(*cacheFill)) {
	for r.Context().Err() == nil {
		if api.writeCachedResponse(w, key) {
			return
		}

		fill, waiting := api.startCacheFill(key)
		if !waiting {
			defer api.finishCacheFill(key, fill)

			if !api.writeCachedResponse(w, key) {
				fetch(fill)
			}
			return
		}

		// Elect another fill if the previous request did not store a response.
		select {
		case <-fill.done:
			if fill.retryAfter != nil {
				setRateLimitHeaders(w.Header(), *fill.retryAfter)
				http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

func setRateLimitHeaders(headers http.Header, retryAfter string) {
	headers.Set("Cache-Control", "no-store")
	if retryAfter != "" {
		headers.Set("Retry-After", retryAfter)
		headers.Add("Access-Control-Expose-Headers", "Retry-After")
	}
}

func (api *api) startCacheFill(key string) (*cacheFill, bool) {
	api.cacheMu.Lock()
	defer api.cacheMu.Unlock()

	if fill, ok := api.cacheFills[key]; ok {
		return fill, true
	}

	fill := &cacheFill{done: make(chan struct{}), epoch: api.cacheEpoch}
	if api.cacheFills == nil {
		api.cacheFills = make(map[string]*cacheFill)
	}
	api.cacheFills[key] = fill
	return fill, false
}

func (api *api) finishCacheFill(key string, fill *cacheFill) {
	api.cacheMu.Lock()
	defer api.cacheMu.Unlock()

	if api.cacheFills[key] == fill {
		delete(api.cacheFills, key)
	}
	close(fill.done)
}

func (api *api) storeProxyResponse(key string, fill *cacheFill, response *CachedResponse, expires time.Time) {
	api.cacheMu.Lock()
	defer api.cacheMu.Unlock()

	if fill.epoch == api.cacheEpoch {
		api.cache.SetUntil(key, response, int64(len(response.Body)), expires)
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
	if !cachedResp.StoredAt.IsZero() {
		age := cachedResp.InitialAge + time.Since(cachedResp.StoredAt)
		w.Header().Set("Age", strconv.FormatInt(int64(age/time.Second), 10))
	}
	w.WriteHeader(cachedResp.Status)
	_, _ = w.Write(cachedResp.Body) //nolint:gosec // G705: proxy passthrough by design

	return true
}

func (api *api) fetchProxy(
	w http.ResponseWriter,
	r *http.Request,
	parsedOriginalURL *url.URL,
	targetURL, customOrigin, customReferer, cacheKey string,
	fill *cacheFill,
) {
	requestStarted := time.Now()
	resp, err := api.proxyService.URL(r.Context(), parsedOriginalURL, customOrigin, customReferer)
	if err != nil {
		if errors.Is(err, proxy.ErrUpstreamTimeout) {
			http.Error(w, err.Error(), http.StatusGatewayTimeout)
			return
		}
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
		fill.retryAfter = new(resp.Headers["Retry-After"])
		setRateLimitHeaders(w.Header(), *fill.retryAfter)
	}

	if resp.Body != nil {
		defer resp.Body.Close()
	}

	cacheable, received, age, expires := proxyCacheLifetime(resp, requestStarted)
	cachedResp := &CachedResponse{
		ContentType: resp.ContentType,
		Headers:     resp.Headers,
		Status:      resp.Status,
		StoredAt:    received,
		InitialAge:  age,
	}

	if resp.Content != nil {
		var responseBody []byte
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

		if cacheable {
			cachedResp.ContentType = resp.ContentType
			cachedResp.Body = responseBody
			api.storeProxyResponse(cacheKey, fill, cachedResp, expires)
		}

		_, _ = w.Write(responseBody) //nolint:gosec // proxy passthrough by design
		return
	}

	w.WriteHeader(resp.Status)

	if !cacheable {
		if _, err := io.Copy(w, resp.Body); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}

	var buf bytes.Buffer
	lw := &limitedWriter{
		w:       w,
		buf:     &buf,
		maxSize: api.maxCacheSize,
	}

	if _, err := io.Copy(lw, resp.Body); err != nil {
		panic(http.ErrAbortHandler)
	}

	if !lw.dropped {
		cachedResp.Body = buf.Bytes()
		api.storeProxyResponse(cacheKey, fill, cachedResp, expires)
	}
}

func buildCacheKey(targetURL, customOrigin, customReferer string) string {
	return strconv.Quote(targetURL) + strconv.Quote(customOrigin) + strconv.Quote(customReferer)
}

func (api *api) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	cacheSize := api.cache.Size()
	response := fmt.Sprintf(`{"status":"ok","cache_entries":%d}`, cacheSize)
	_, _ = w.Write([]byte(response))
}

func (api *api) handleCacheClear(w http.ResponseWriter, r *http.Request) {
	api.cacheMu.Lock()
	api.cacheEpoch++
	api.cache.Clear()
	clear(api.cacheFills)
	api.cacheMu.Unlock()

	w.Header().Set("Cache-Control", "no-store")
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
