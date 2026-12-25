package proxy

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

const (
	outboundTimeout = 30 * time.Second

	// browserAcceptEncoding matches what Firefox sends and avoids Go's
	// automatic gzip-only Accept-Encoding.
	browserAcceptEncoding = "gzip, deflate, br, zstd"

	banBaseCooldown     = 10 * time.Minute
	banMaxCooldown      = time.Hour
	failureBaseCooldown = 30 * time.Second
	failureMaxCooldown  = 5 * time.Minute

	// LevelCritical is a slog level above ERROR used for events that need
	// immediate attention, such as an outbound proxy being banned upstream.
	LevelCritical slog.Level = slog.LevelError + 4
)

var browserHeaderOrder = []string{
	"host",
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"content-type",
	"content-length",
	"origin",
	"referer",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"priority",
	"te",
	"connection",
}

type proxyEntry struct {
	url           *url.URL
	cooldownUntil time.Time
	failures      int
}

// outboundProxyPool rotates across the configured outbound proxies and keeps
// track of each proxy's ban/failure cooldown so a banned proxy is skipped
// until it has had time to recover.
type outboundProxyPool struct {
	entries []*proxyEntry
	hosts   []string
	next    atomic.Uint64
	mu      sync.Mutex
	log     *slog.Logger
	now     func() time.Time
}

func newOutboundProxyPool(proxyList, hostsList string, log *slog.Logger) (*outboundProxyPool, error) {
	proxies, err := parseProxyList(proxyList)
	if err != nil {
		return nil, err
	}
	if len(proxies) == 0 {
		return nil, nil
	}
	if log == nil {
		log = slog.Default()
	}

	entries := make([]*proxyEntry, 0, len(proxies))
	for _, proxyURL := range proxies {
		entries = append(entries, &proxyEntry{url: proxyURL})
	}
	return &outboundProxyPool{
		entries: entries,
		hosts:   parseHostList(hostsList),
		log:     log,
		now:     time.Now,
	}, nil
}

func parseProxyList(list string) ([]*url.URL, error) {
	var proxies []*url.URL
	for part := range strings.SplitSeq(list, ",") {
		raw := strings.TrimSpace(part)
		if raw == "" {
			continue
		}

		target, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid OUTBOUND_PROXY entry %q: %w", raw, err)
		}
		if target.Host == "" {
			return nil, fmt.Errorf("invalid OUTBOUND_PROXY entry %q: must include a host", raw)
		}
		switch target.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, fmt.Errorf("invalid OUTBOUND_PROXY scheme %q: expected http, https, socks5 or socks5h", target.Scheme)
		}
		proxies = append(proxies, target)
	}
	return proxies, nil
}

func parseHostList(list string) []string {
	var hosts []string
	for part := range strings.SplitSeq(list, ",") {
		if h := strings.TrimSuffix(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(part), ".")), "."); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

func matchesAnyHost(hostname string, hosts []string) bool {
	hostname = strings.TrimSuffix(strings.ToLower(hostname), ".")
	for _, host := range hosts {
		if hostname == host || strings.HasSuffix(hostname, "."+host) {
			return true
		}
	}
	return false
}

func (p *outboundProxyPool) matches(req *http.Request) bool {
	return len(p.hosts) == 0 || matchesAnyHost(req.URL.Hostname(), p.hosts)
}

// acquire returns the next available proxy in round-robin order. When every
// proxy is cooling down it returns ok=false together with how long until the
// first one becomes available again.
func (p *outboundProxyPool) acquire() (int, *proxyEntry, time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	count := len(p.entries)
	start := int(p.next.Load() % uint64(count))
	var earliest time.Time

	for i := range count {
		idx := (start + i) % count
		entry := p.entries[idx]
		if now.Before(entry.cooldownUntil) {
			if earliest.IsZero() || entry.cooldownUntil.Before(earliest) {
				earliest = entry.cooldownUntil
			}
			continue
		}
		p.next.Store(uint64(idx + 1)) //nolint:gosec // idx is a small non-negative slice index.
		return idx, entry, 0, true
	}

	return 0, nil, earliest.Sub(now), false
}

// markBanned puts a proxy in cooldown after the upstream rejected it. It
// reports whether this is a new ban (not already cooling down) and the applied
// cooldown duration.
func (p *outboundProxyPool) markBanned(idx int) (bool, time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()

	entry := p.entries[idx]
	now := p.now()
	wasCooling := now.Before(entry.cooldownUntil)
	entry.failures++
	cooldown := proxyCooldown(banBaseCooldown, banMaxCooldown, entry.failures)
	entry.cooldownUntil = now.Add(cooldown)
	return !wasCooling, cooldown
}

func (p *outboundProxyPool) markFailed(idx int) (bool, time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()

	entry := p.entries[idx]
	now := p.now()
	wasCooling := now.Before(entry.cooldownUntil)
	entry.failures++
	cooldown := proxyCooldown(failureBaseCooldown, failureMaxCooldown, entry.failures)
	entry.cooldownUntil = now.Add(cooldown)
	return !wasCooling, cooldown
}

func (p *outboundProxyPool) markHealthy(idx int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	entry := p.entries[idx]
	entry.failures = 0
	entry.cooldownUntil = time.Time{}
}

func proxyCooldown(base, limit time.Duration, failures int) time.Duration {
	cooldown := base
	for i := 1; i < failures && cooldown < limit; i++ {
		cooldown *= 2
	}
	return min(cooldown, limit)
}

// browserTransport is an http.RoundTripper that performs upstream requests
// through a browser-emulating TLS client (Firefox TLS/HTTP2 fingerprint)
// instead of Go's default client fingerprint. One client is kept per proxy so
// each egress IP keeps its own connection pool and cookies.
type browserTransport struct {
	pool     *outboundProxyPool
	logger   *slog.Logger
	notifier *discordNotifier

	mu      sync.Mutex
	clients map[string]tls_client.HttpClient
}

func newBrowserTransport(pool *outboundProxyPool, logger *slog.Logger, notifier *discordNotifier) *browserTransport {
	if logger == nil {
		logger = slog.Default()
	}
	return &browserTransport{
		pool:     pool,
		logger:   logger,
		notifier: notifier,
		clients:  make(map[string]tls_client.HttpClient),
	}
}

func (t *browserTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.pool != nil && t.pool.matches(req) {
		return t.roundTripPool(req)
	}

	proxyURL, err := http.ProxyFromEnvironment(req)
	if err != nil {
		return nil, fmt.Errorf("select outbound proxy: %w", err)
	}

	key := ""
	if proxyURL != nil {
		key = proxyURL.String()
	}

	client, err := t.clientFor(key)
	if err != nil {
		return nil, err
	}
	return doBrowserRequest(client, req)
}

func (t *browserTransport) roundTripPool(req *http.Request) (*http.Response, error) {
	for {
		idx, entry, retryAfter, ok := t.pool.acquire()
		if !ok {
			return allProxiesUnavailableResponse(req, retryAfter), nil
		}

		client, err := t.clientFor(entry.url.String())
		if err != nil {
			return nil, err
		}

		resp, err := doBrowserRequest(client, req)
		if err != nil {
			if req.Context().Err() != nil {
				return nil, err
			}
			newly, cooldown := t.pool.markFailed(idx)
			if newly {
				t.logger.Log(req.Context(), slog.LevelError, "outbound proxy request failed",
					"proxy", entry.url.Redacted(),
					"host", req.URL.Hostname(),
					"error", err,
					"cooldown", cooldown.String(),
				)
			}
			if canRetry(req) {
				continue
			}
			return nil, err
		}

		if isBanStatus(resp.StatusCode) {
			newly, cooldown := t.pool.markBanned(idx)
			if newly {
				redacted := entry.url.Redacted()
				t.logger.Log(req.Context(), LevelCritical, "outbound proxy banned by upstream",
					"proxy", redacted,
					"host", req.URL.Hostname(),
					"status", resp.StatusCode,
					"cooldown", cooldown.String(),
				)
				t.notifier.notifyBan(redacted, req.URL.Hostname(), resp.StatusCode, cooldown)
			}
			if canRetry(req) {
				_ = resp.Body.Close()
				continue
			}
			return resp, nil
		}

		t.pool.markHealthy(idx)
		return resp, nil
	}
}

func isBanStatus(status int) bool {
	switch status {
	case http.StatusForbidden, http.StatusTooManyRequests, http.StatusUnavailableForLegalReasons:
		return true
	default:
		return false
	}
}

func canRetry(req *http.Request) bool {
	return req.Body == nil || req.GetBody != nil
}

func allProxiesUnavailableResponse(req *http.Request, retryAfter time.Duration) *http.Response {
	seconds := int64((retryAfter + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	const message = "all outbound proxies are temporarily banned or unavailable"
	return &http.Response{
		Status:        "503 Service Unavailable",
		StatusCode:    http.StatusServiceUnavailable,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Retry-After": {strconv.FormatInt(seconds, 10)}, "Cache-Control": {"no-store"}},
		Body:          io.NopCloser(strings.NewReader(message)),
		ContentLength: int64(len(message)),
		Request:       req,
	}
}

func (t *browserTransport) clientFor(proxyURL string) (tls_client.HttpClient, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if client, ok := t.clients[proxyURL]; ok {
		return client, nil
	}

	opts := []tls_client.HttpClientOption{
		tls_client.WithClientProfile(profiles.Firefox_147),
		tls_client.WithInsecureSkipVerify(), // preserves the previous TLS config
		tls_client.WithNotFollowRedirects(),
		tls_client.WithDisableHttp3(),
		tls_client.WithCookieJar(tls_client.NewCookieJar()),
		tls_client.WithTimeoutMilliseconds(int(outboundTimeout.Milliseconds())),
	}
	if proxyURL != "" {
		opts = append(opts, tls_client.WithProxyUrl(proxyURL))
	}

	client, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), opts...)
	if err != nil {
		return nil, fmt.Errorf("create browser client: %w", err)
	}
	t.clients[proxyURL] = client
	return client, nil
}

func doBrowserRequest(client tls_client.HttpClient, req *http.Request) (*http.Response, error) {
	browserReq := &fhttp.Request{
		Method:        req.Method,
		URL:           req.URL,
		Host:          req.Host,
		Header:        make(fhttp.Header, len(req.Header)+2),
		Body:          req.Body,
		ContentLength: req.ContentLength,
	}
	browserReq = browserReq.WithContext(req.Context())

	for key, values := range req.Header {
		if strings.EqualFold(key, headerHost) {
			continue
		}
		browserReq.Header[fhttp.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
	if browserReq.Header.Get("Accept-Encoding") == "" {
		browserReq.Header.Set("Accept-Encoding", browserAcceptEncoding)
	}
	browserReq.Header[fhttp.HeaderOrderKey] = headerOrderFor(browserReq.Header)

	resp, err := client.Do(browserReq)
	if err != nil {
		return nil, err
	}

	header := make(http.Header, len(resp.Header))
	for key, values := range resp.Header {
		if key == fhttp.HeaderOrderKey {
			continue
		}
		header[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}

	return &http.Response{
		Status:           resp.Status,
		StatusCode:       resp.StatusCode,
		Proto:            resp.Proto,
		ProtoMajor:       resp.ProtoMajor,
		ProtoMinor:       resp.ProtoMinor,
		Header:           header,
		Body:             resp.Body,
		ContentLength:    resp.ContentLength,
		TransferEncoding: resp.TransferEncoding,
		Close:            resp.Close,
		Uncompressed:     resp.Uncompressed,
		Request:          req,
	}, nil
}

func headerOrderFor(header fhttp.Header) []string {
	order := make([]string, 0, len(header))
	seen := make(map[string]struct{}, len(header))
	for _, key := range browserHeaderOrder {
		if _, ok := header[fhttp.CanonicalHeaderKey(key)]; !ok {
			continue
		}
		order = append(order, key)
		seen[key] = struct{}{}
	}

	var rest []string
	for key := range header {
		if key == fhttp.HeaderOrderKey {
			continue
		}
		lower := strings.ToLower(key)
		if _, ok := seen[lower]; ok {
			continue
		}
		rest = append(rest, lower)
	}
	sort.Strings(rest)
	return append(order, rest...)
}
