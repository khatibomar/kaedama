package api

import (
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/khatibomar/kaedama/cache"
	"github.com/khatibomar/kaedama/proxy"
)

type api struct {
	proxyService *proxy.Service
	cache        *cache.Cache
	cacheMu      sync.Mutex
	cacheEpoch   uint64
	cacheFills   map[string]*cacheFill
	maxCacheSize int64
}

func New(
	log *slog.Logger,
	proxyService *proxy.Service,
	corsOrigins string,
	cacheTTL time.Duration,
	maxCacheSize int64,
) http.Handler {
	api := &api{
		proxyService: proxyService,
		cache:        cache.New(cacheTTL, maxCacheSize),
		maxCacheSize: maxCacheSize,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", api.handleHealth)
	mux.Handle("GET /proxy", proxyOriginMiddleware(corsOrigins)(http.HandlerFunc(api.handleProxy)))
	mux.HandleFunc("GET /cache/clear", api.handleCacheClear)

	loggingMiddleware := loggingMiddleware(log)
	cors := corsMiddleware(corsOrigins)
	handler := http.Handler(mux)
	handler = cors(loggingMiddleware(handler))

	return handler
}
