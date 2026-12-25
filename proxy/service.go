package proxy

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

type Service struct {
	client *http.Client
}

func New(outboundProxyURL, outboundProxyHosts string) (*Service, error) {
	proxyFunc, err := outboundProxy(outboundProxyURL, outboundProxyHosts)
	if err != nil {
		return nil, err
	}

	// Create HTTP client with custom transport for better performance
	transport := &http.Transport{
		Proxy: proxyFunc,
		//nolint:gosec // Disable SSL certificate verification
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // This ignores SSL certificate errors
		},
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 30,
		IdleConnTimeout:     90 * time.Second,
	}

	client := &http.Client{
		Transport: &anikotoTransport{
			upstream: transport,
			slot:     make(chan struct{}, 1),
		},
		Timeout: 30 * time.Second,
	}

	return &Service{
		client: client,
	}, nil
}

// outboundProxy builds the proxy selector for the upstream transport.
// An optional proxy URL applies to the hosts listed in outboundProxyHosts
// (comma-separated; a domain also matches its subdomains). If no hosts are
// listed, it applies to all requests. Requests not routed to the proxy follow
// the standard HTTP_PROXY/HTTPS_PROXY/NO_PROXY variables.
func outboundProxy(proxyURL, hostsList string) (func(*http.Request) (*url.URL, error), error) {
	raw := strings.TrimSpace(proxyURL)
	if raw == "" {
		return http.ProxyFromEnvironment, nil
	}

	target, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid OUTBOUND_PROXY: %w", err)
	}
	if target.Host == "" {
		return nil, fmt.Errorf("invalid OUTBOUND_PROXY %q: must include a host", raw)
	}
	switch target.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("invalid OUTBOUND_PROXY scheme %q: expected http, https, socks5 or socks5h", target.Scheme)
	}

	var hosts []string
	for part := range strings.SplitSeq(hostsList, ",") {
		if h := strings.TrimSuffix(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(part), ".")), "."); h != "" {
			hosts = append(hosts, h)
		}
	}

	return func(req *http.Request) (*url.URL, error) {
		if len(hosts) == 0 || matchesAnyHost(req.URL.Hostname(), hosts) {
			return target, nil
		}
		return http.ProxyFromEnvironment(req)
	}, nil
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

type ValidationError struct {
	err error
}

func (e ValidationError) Error() string {
	if e.err == nil {
		return ""
	}

	return e.err.Error()
}

type Result struct {
	ContentType string
	Headers     map[string]string
	Status      int
	Content     []byte
	Body        io.ReadCloser
}

var privateIPRanges = buildPrivateIPRanges()

func buildPrivateIPRanges() []*net.IPNet {
	cidrs := []string{
		"0.0.0.0/8",      // "This" network
		"10.0.0.0/8",     // RFC 1918 private
		"100.64.0.0/10",  // CGNAT (RFC 6598)
		"127.0.0.0/8",    // Loopback
		"169.254.0.0/16", // Link-local (incl. AWS/GCP/Azure metadata)
		"172.16.0.0/12",  // RFC 1918 private
		"192.168.0.0/16", // RFC 1918 private
		"::1/128",        // IPv6 loopback
		"fc00::/7",       // IPv6 unique local
		"fe80::/10",      // IPv6 link-local
	}
	ranges := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, block, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(fmt.Sprintf("invalid CIDR %s: %v", cidr, err))
		}
		ranges = append(ranges, block)
	}
	return ranges
}

func isPrivateIP(ip net.IP) bool {
	for _, block := range privateIPRanges {
		if block.Contains(ip) {
			return true
		}
	}
	return false
}

func validateURL(ctx context.Context, u *url.URL) error {
	if u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS {
		return &ValidationError{err: fmt.Errorf("invalid scheme %q: only http and https are allowed", u.Scheme)}
	}

	host := u.Hostname()
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return &ValidationError{err: fmt.Errorf("failed to resolve host: %w", err)}
	}

	for _, addr := range addrs {
		ip := net.ParseIP(addr)
		if ip == nil {
			continue
		}
		if isPrivateIP(ip) {
			return &ValidationError{err: errors.New("target URL resolves to a private or reserved address")}
		}
	}

	return nil
}

func (s *Service) URL(ctx context.Context, requestURL *url.URL, customOrigin, customReferer string) (*Result, error) {
	if err := validateURL(ctx, requestURL); err != nil {
		return nil, err
	}

	targetURL := requestURL.String()

	headers := GenerateHeaders(requestURL)

	if customOrigin != "" {
		headers["origin"] = customOrigin
	}
	if customReferer != "" {
		headers["referer"] = customReferer
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	for key, value := range headers {
		req.Header.Set(key, value)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("proxy request failed: %w", err)
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	headers = make(map[string]string)
	for key, values := range resp.Header {
		if len(values) > 0 {
			headers[key] = values[0]
		}
	}
	if values := resp.Header.Values("Cache-Control"); len(values) > 1 {
		headers["Cache-Control"] = strings.Join(values, ", ")
	}

	isM3U8 := IsM3U8ContentType(contentType) || IsM3U8URL(targetURL)
	isVTT := IsVTTContentType(contentType) || IsVTTURL(targetURL)
	if !isM3U8 && !isVTT {
		return &Result{
			ContentType: contentType,
			Headers:     headers,
			Status:      resp.StatusCode,
			Body:        resp.Body,
		}, nil
	}

	defer resp.Body.Close()

	content, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	encoding := resp.Header.Get("Content-Encoding")
	if encoding != "" {
		decompressed, err := s.DecompressContent(content, encoding)
		if err == nil {
			content = decompressed
			delete(headers, "Content-Encoding")
		}
	}

	return &Result{
		ContentType: contentType,
		Headers:     headers,
		Status:      resp.StatusCode,
		Content:     content,
	}, nil
}

// normalizeURL fixes malformed protocol-relative-looking URLs like
// "https//host/path" → "https://host/path"
func normalizeURL(rawURL string) string {
	for _, scheme := range []string{"https", "http"} {
		malformed := scheme + "//"
		if strings.HasPrefix(rawURL, malformed) {
			return scheme + "://" + rawURL[len(malformed):]
		}
	}
	return rawURL
}

var uriRegex = regexp.MustCompile(`URI="([^"]+)"`)

func (s *Service) ProcessM3U8(content []byte, baseURL *url.URL, proxyURL string, customOrigin, customReferer string) string {
	basePath := baseURL.String()

	if strings.HasSuffix(basePath, ".m3u8") {
		basePath = basePath[:strings.LastIndex(basePath, "/")+1]
	} else if !strings.HasSuffix(basePath, "/") {
		basePath += "/"
	}

	querySuffix := proxyQuerySuffix(customOrigin, customReferer)

	var buf strings.Builder
	buf.Grow(len(content) + len(content)/2)

	strContent := string(content)

	first := true
	for len(strContent) > 0 {
		var line string
		idx := strings.IndexByte(strContent, '\n')
		if idx >= 0 {
			line = strContent[:idx]
			strContent = strContent[idx+1:]
		} else {
			line = strContent
			strContent = ""
		}

		if !first {
			buf.WriteByte('\n')
		}
		first = false

		trimmedLine := strings.TrimSpace(line)

		if strings.HasPrefix(trimmedLine, "#") {
			matches := uriRegex.FindAllStringSubmatch(line, -1)

			if len(matches) == 0 {
				buf.WriteString(line)
				continue
			}

			for _, match := range matches {
				rawURI := match[1]
				originalURI := normalizeURL(rawURI)

				if strings.HasPrefix(originalURI, proxyURL) {
					continue
				}

				var absoluteURI string
				if strings.HasPrefix(originalURI, "http://") || strings.HasPrefix(originalURI, "https://") {
					absoluteURI = originalURI
				} else if strings.HasPrefix(originalURI, "//") {
					absoluteURI = fmt.Sprintf("%s:%s", baseURL.Scheme, originalURI)
				} else {
					absoluteURI = fmt.Sprintf("%s%s", basePath, originalURI)
				}

				proxiedURL := fmt.Sprintf("%s?url=%s%s", proxyURL, url.QueryEscape(absoluteURI), querySuffix)
				line = strings.ReplaceAll(line,
					fmt.Sprintf(`URI="%s"`, rawURI),
					fmt.Sprintf(`URI="%s"`, proxiedURL),
				)
			}
			buf.WriteString(line)
			continue
		}

		if len(trimmedLine) > 0 {
			trimmedLine = normalizeURL(trimmedLine)

			if strings.HasPrefix(trimmedLine, proxyURL) {
				buf.WriteString(line)
				continue
			}

			var absoluteURL string
			if strings.HasPrefix(trimmedLine, "http://") || strings.HasPrefix(trimmedLine, "https://") {
				absoluteURL = trimmedLine
			} else if strings.HasPrefix(trimmedLine, "//") {
				absoluteURL = fmt.Sprintf("%s:%s", baseURL.Scheme, trimmedLine)
			} else {
				absoluteURL = fmt.Sprintf("%s%s", basePath, trimmedLine)
			}

			proxiedURL := fmt.Sprintf("%s?url=%s%s", proxyURL, url.QueryEscape(absoluteURL), querySuffix)
			buf.WriteString(proxiedURL)
			continue
		}

		buf.WriteString(line)
	}

	result := buf.String()
	return result
}

// DecompressContent decompresses content if needed (gzip, deflate, zlib,
// brotli, zstd).
func (s *Service) DecompressContent(content []byte, encoding string) ([]byte, error) {
	if encoding == "" {
		return content, nil
	}

	switch strings.ToLower(encoding) {
	case "gzip":
		reader, err := gzip.NewReader(bytes.NewReader(content))
		if err != nil {
			return content, err
		}
		defer reader.Close()

		decompressed, err := io.ReadAll(reader)
		if err != nil {
			return content, err
		}
		return decompressed, nil

	case "deflate":
		reader := flate.NewReader(bytes.NewReader(content))
		defer reader.Close()

		decompressed, err := io.ReadAll(reader)
		if err != nil {
			return content, err
		}
		return decompressed, nil

	case "zlib":
		reader, err := zlib.NewReader(bytes.NewReader(content))
		if err != nil {
			return content, err
		}
		defer reader.Close()

		decompressed, err := io.ReadAll(reader)
		if err != nil {
			return content, err
		}
		return decompressed, nil

	case "br":
		reader := brotli.NewReader(bytes.NewReader(content))

		decompressed, err := io.ReadAll(reader)
		if err != nil {
			return content, err
		}
		return decompressed, nil

	case "zstd", "zst":
		decoder, err := zstd.NewReader(bytes.NewReader(content))
		if err != nil {
			return content, err
		}
		defer decoder.Close()

		decompressed, err := io.ReadAll(decoder)
		if err != nil {
			return content, err
		}
		return decompressed, nil
	default:
		return content, nil
	}
}

func IsM3U8URL(url string) bool {
	url = strings.ToLower(url)
	return strings.HasSuffix(url, ".m3u8") ||
		strings.Contains(url, ".m3u8?")
}

func IsM3U8ContentType(contentType string) bool {
	contentType = strings.ToLower(contentType)
	switch contentType {
	case "application/vnd.apple.mpegurl",
		"application/x-mpegurl",
		"audio/mpegurl",
		"audio/x-mpegurl":
		return true
	}
	return false
}

func IsActualM3U8Content(content []byte) bool {
	contentStr := strings.TrimSpace(string(content))
	res := strings.HasPrefix(contentStr, "#EXTM3U") || strings.HasPrefix(contentStr, "#EXT-X-STREAM-INF")
	return res
}
