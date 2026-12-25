package proxy

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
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

// outboundProxy builds the proxy selector for the upstream transport.
// outboundProxyList is a comma-separated list of proxy URLs that are used
// round-robin for requests to the hosts listed in outboundProxyHosts
// (comma-separated; a domain also matches its subdomains). If no hosts are
// listed, the proxies apply to all requests. Requests not routed to a listed
// proxy follow the standard HTTP_PROXY/HTTPS_PROXY/NO_PROXY variables.
func outboundProxy(outboundProxyList, outboundProxyHosts string) (func(*http.Request) (*url.URL, error), error) {
	proxies, err := parseProxyList(outboundProxyList)
	if err != nil {
		return nil, err
	}
	if len(proxies) == 0 {
		return http.ProxyFromEnvironment, nil
	}

	hosts := parseHostList(outboundProxyHosts)
	var next atomic.Uint64

	return func(req *http.Request) (*url.URL, error) {
		if len(hosts) > 0 && !matchesAnyHost(req.URL.Hostname(), hosts) {
			return http.ProxyFromEnvironment(req)
		}
		idx := next.Add(1) - 1
		return proxies[idx%uint64(len(proxies))], nil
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

// browserTransport is an http.RoundTripper that performs upstream requests
// through a browser-emulating TLS client (Firefox TLS/HTTP2 fingerprint)
// instead of Go's default client fingerprint. One client is kept per proxy so
// each egress IP keeps its own connection pool and cookies.
type browserTransport struct {
	selectProxy func(*http.Request) (*url.URL, error)

	mu      sync.Mutex
	clients map[string]tls_client.HttpClient
}

func newBrowserTransport(selectProxy func(*http.Request) (*url.URL, error)) *browserTransport {
	return &browserTransport{
		selectProxy: selectProxy,
		clients:     make(map[string]tls_client.HttpClient),
	}
}

func (t *browserTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxyURL, err := t.selectProxy(req)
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
