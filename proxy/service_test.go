package proxy

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

func newTestService(t *testing.T) *Service {
	t.Helper()

	service, err := New(testLogger(), "", "", "", 30*time.Second)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}
	return service
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func TestOutboundProxyPool(t *testing.T) {
	t.Parallel()

	t.Run("matches listed hosts and subdomains", func(t *testing.T) {
		t.Parallel()

		pool, err := newOutboundProxyPool("socks5://127.0.0.1:1080", "nexabloom.top, .Example.COM", testLogger())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		for _, rawURL := range []string{
			"https://nexabloom.top/segment.ts",
			"https://cdn.nexabloom.top/segment.ts",
			"https://sub.example.com/segment.ts",
		} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
			if !pool.matches(req) {
				t.Errorf("pool should match %s", rawURL)
			}
		}

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://notnexabloom.top/segment.ts", nil)
		if pool.matches(req) {
			t.Error("pool should not match unrelated host")
		}
	})

	t.Run("rotates through a proxy list", func(t *testing.T) {
		t.Parallel()

		pool, err := newOutboundProxyPool(
			"http://127.0.0.1:8080, socks5://user:pass@127.0.0.1:1080,http://127.0.0.1:8888",
			"nexabloom.top",
			testLogger(),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		want := []string{
			"http://127.0.0.1:8080",
			"socks5://user:pass@127.0.0.1:1080",
			"http://127.0.0.1:8888",
			"http://127.0.0.1:8080",
		}
		for i, wantProxy := range want {
			_, entry, _, ok := pool.acquire()
			if !ok {
				t.Fatalf("acquire %d: no proxy available", i)
			}
			if entry.url.String() != wantProxy {
				t.Errorf("proxy %d = %v, want %s", i, entry.url, wantProxy)
			}
		}
	})

	t.Run("banned proxy is skipped until cooldown expires", func(t *testing.T) {
		t.Parallel()

		pool, err := newOutboundProxyPool(
			"http://127.0.0.1:8080,http://127.0.0.1:8888",
			"",
			testLogger(),
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		now := time.Unix(1700000000, 0)
		pool.now = func() time.Time { return now }

		idx, _, _, ok := pool.acquire()
		if !ok {
			t.Fatal("expected first proxy")
		}
		newly, cooldown := pool.markBanned(idx)
		if !newly || cooldown != banBaseCooldown {
			t.Fatalf("markBanned = (%v, %v), want (true, %v)", newly, cooldown, banBaseCooldown)
		}

		_, entry, _, ok := pool.acquire()
		if !ok || entry.url.String() != "http://127.0.0.1:8888" {
			t.Fatalf("expected second proxy while first is banned, got %v (ok=%v)", entry, ok)
		}

		now = now.Add(banBaseCooldown)
		_, entry, _, ok = pool.acquire()
		if !ok || entry.url.String() != "http://127.0.0.1:8080" {
			t.Fatalf("expected first proxy after cooldown, got %v (ok=%v)", entry, ok)
		}
	})

	t.Run("repeat ban escalates cooldown", func(t *testing.T) {
		t.Parallel()

		pool, err := newOutboundProxyPool("http://127.0.0.1:8080", "", testLogger())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		now := time.Unix(1700000000, 0)
		pool.now = func() time.Time { return now }

		idx, _, _, _ := pool.acquire()
		newly, firstCooldown := pool.markBanned(idx)
		if !newly || firstCooldown != banBaseCooldown {
			t.Fatalf("first ban = (%v, %v), want (true, %v)", newly, firstCooldown, banBaseCooldown)
		}
		if newly, _ := pool.markBanned(idx); newly {
			t.Error("repeat markBanned while cooling should not report a new ban")
		}

		now = now.Add(2 * banBaseCooldown)
		idx, _, _, ok := pool.acquire()
		if !ok {
			t.Fatal("expected proxy after cooldown")
		}
		_, secondCooldown := pool.markBanned(idx)
		if secondCooldown <= firstCooldown {
			t.Errorf("second cooldown = %v, want > %v", secondCooldown, firstCooldown)
		}
	})

	t.Run("all proxies cooling down reports retry after", func(t *testing.T) {
		t.Parallel()

		pool, err := newOutboundProxyPool("http://127.0.0.1:8080", "", testLogger())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		now := time.Unix(1700000000, 0)
		pool.now = func() time.Time { return now }

		idx, _, _, _ := pool.acquire()
		pool.markBanned(idx)

		_, _, retryAfter, ok := pool.acquire()
		if ok {
			t.Fatal("expected no available proxy")
		}
		if retryAfter != banBaseCooldown {
			t.Errorf("retryAfter = %v, want %v", retryAfter, banBaseCooldown)
		}
	})

	t.Run("empty proxy list returns nil pool", func(t *testing.T) {
		t.Parallel()

		pool, err := newOutboundProxyPool("  ", "nexabloom.top", testLogger())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if pool != nil {
			t.Fatal("expected nil pool")
		}
	})

	invalid := []string{
		"://missing-scheme",
		"http://",
		"ftp://proxy.example.com:21",
		"127.0.0.1:8080",
	}
	for _, raw := range invalid {
		t.Run("invalid "+raw, func(t *testing.T) {
			t.Parallel()

			if _, err := newOutboundProxyPool(raw, "", testLogger()); err == nil {
				t.Errorf("expected error for %q", raw)
			}
		})
	}
}

func TestBrowserTransportFailsOverOnBan(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))

	// First upstream rejects the request as a banned IP; second serves it.
	bannedUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer bannedUpstream.Close()
	goodUpstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer goodUpstream.Close()

	bannedProxy := newTunnelProxy(t, bannedUpstream.Listener.Addr().String())
	defer bannedProxy.Close()
	goodProxy := newTunnelProxy(t, goodUpstream.Listener.Addr().String())
	defer goodProxy.Close()

	webhookReceived := make(chan string, 1)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		_, _ = io.Copy(&body, r.Body)
		webhookReceived <- body.String()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhook.Close()

	pool, err := newOutboundProxyPool(bannedProxy.URL+","+goodProxy.URL, "", logger)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	notifier, err := newDiscordNotifier(webhook.URL, logger)
	if err != nil {
		t.Fatalf("create notifier: %v", err)
	}
	transport := newBrowserTransport(pool, logger, notifier)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://upstream.example/segment.ts", nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("response = %d %q, want 200 %q", resp.StatusCode, body, "ok")
	}
	if !strings.Contains(logs.String(), "outbound proxy banned by upstream") {
		t.Errorf("expected critical ban log, got %s", logs.String())
	}

	select {
	case payload := <-webhookReceived:
		for _, want := range []string{"Outbound proxy banned", bannedProxy.URL, "403", "upstream.example"} {
			if !strings.Contains(payload, want) {
				t.Errorf("webhook payload missing %q: %s", want, payload)
			}
		}
	case <-time.After(2 * time.Second):
		t.Error("expected discord webhook notification")
	}

	// Banned proxy must be skipped for the next request as well.
	pool.mu.Lock()
	bannedUntil := pool.entries[0].cooldownUntil
	pool.mu.Unlock()
	if bannedUntil.IsZero() {
		t.Error("expected banned proxy cooldown to be recorded")
	}

	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "https://upstream.example/segment2.ts", nil)
	if err != nil {
		t.Fatalf("create second request: %v", err)
	}
	resp, err = transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("second round trip: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("second response status = %d, want 200", resp.StatusCode)
	}
}

// newTunnelProxy starts a minimal HTTP CONNECT proxy that always tunnels to
// targetAddr, regardless of the requested host.
func newTunnelProxy(t *testing.T, targetAddr string) *httptest.Server {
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

func TestValidateURL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("invalid scheme", func(t *testing.T) {
		t.Parallel()
		u, _ := url.Parse("ftp://example.com")
		err := validateURL(ctx, u)
		if err == nil {
			t.Error("expected error for invalid scheme")
		}
	})

	t.Run("private IP", func(t *testing.T) {
		t.Parallel()
		u, _ := url.Parse("http://127.0.0.1")
		err := validateURL(ctx, u)
		if err == nil {
			t.Error("expected error for private IP")
		}
	})
}

func TestService_URL(t *testing.T) {
	origRanges := privateIPRanges
	privateIPRanges = []*net.IPNet{}
	defer func() { privateIPRanges = origRanges }()

	service := newTestService(t)
	ctx := context.Background()

	t.Run("non-m3u8 proxy", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("hello world"))
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL)
		res, err := service.URL(ctx, u, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.ContentType != "text/plain" {
			t.Errorf("expected text/plain, got %v", res.ContentType)
		}
		if res.Body == nil {
			t.Fatal("expected Body to be non-nil")
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		if string(body) != "hello world" {
			t.Errorf("expected 'hello world', got %v", string(body))
		}
	})

	t.Run("m3u8 proxy uncompressed", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("#EXTM3U\n#EXTINF:10.0,\nhttp://example.com/segment.ts"))
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL)
		res, err := service.URL(ctx, u, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Body != nil {
			t.Error("expected Body to be nil for m3u8")
		}
		if string(res.Content) != "#EXTM3U\n#EXTINF:10.0,\nhttp://example.com/segment.ts" {
			t.Errorf("unexpected content: %v", string(res.Content))
		}
	})

	t.Run("m3u8 proxy gzip compressed", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)

			var b bytes.Buffer
			gz := gzip.NewWriter(&b)
			gz.Write([]byte("#EXTM3U"))
			gz.Close()
			w.Write(b.Bytes())
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL)
		res, err := service.URL(ctx, u, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(res.Content) != "#EXTM3U" {
			t.Errorf("expected uncompressed content, got %v", string(res.Content))
		}
		if _, ok := res.Headers["Content-Encoding"]; ok {
			t.Error("expected Content-Encoding header to be removed")
		}
	})

	t.Run("m3u8 proxy deflate compressed", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Encoding", "deflate")
			w.WriteHeader(http.StatusOK)

			var b bytes.Buffer
			fl, _ := flate.NewWriter(&b, flate.DefaultCompression)
			fl.Write([]byte("#EXTM3U"))
			fl.Close()
			w.Write(b.Bytes())
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL)
		res, err := service.URL(ctx, u, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(res.Content) != "#EXTM3U" {
			t.Errorf("expected uncompressed content, got %v", string(res.Content))
		}
	})

	t.Run("m3u8 proxy zlib compressed", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Encoding", "zlib")
			w.WriteHeader(http.StatusOK)

			var b bytes.Buffer
			zl := zlib.NewWriter(&b)
			zl.Write([]byte("#EXTM3U"))
			zl.Close()
			w.Write(b.Bytes())
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL)
		res, err := service.URL(ctx, u, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(res.Content) != "#EXTM3U" {
			t.Errorf("expected uncompressed content, got %v", string(res.Content))
		}
	})

	t.Run("m3u8 proxy br compressed", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)

			var b bytes.Buffer
			br := brotli.NewWriter(&b)
			br.Write([]byte("#EXTM3U"))
			br.Close()
			w.Write(b.Bytes())
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL)
		res, err := service.URL(ctx, u, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(res.Content) != "#EXTM3U" {
			t.Errorf("expected uncompressed content, got %v", string(res.Content))
		}
	})

	t.Run("m3u8 proxy zstd compressed", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Content-Encoding", "zstd")
			w.WriteHeader(http.StatusOK)

			var b bytes.Buffer
			z, _ := zstd.NewWriter(&b)
			z.Write([]byte("#EXTM3U"))
			z.Close()
			w.Write(b.Bytes())
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL)
		res, err := service.URL(ctx, u, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(res.Content) != "#EXTM3U" {
			t.Errorf("expected uncompressed content, got %v", string(res.Content))
		}
	})

	t.Run("m3u8 URL suffix but generic content type", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("#EXTM3U"))
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL + "/playlist.m3u8")
		res, err := service.URL(ctx, u, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Body != nil {
			t.Error("expected Body to be nil because URL is recognized as m3u8")
		}
		if string(res.Content) != "#EXTM3U" {
			t.Errorf("unexpected content: %v", string(res.Content))
		}
	})

	t.Run("server returns error", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL)
		res, err := service.URL(ctx, u, "", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Status != http.StatusInternalServerError {
			t.Errorf("expected status 500, got %d", res.Status)
		}
	})

	t.Run("unreachable server", func(t *testing.T) {
		u, _ := url.Parse("http://127.0.0.1:0") // port 0 should fail to connect
		_, err := service.URL(ctx, u, "", "")
		if err == nil {
			t.Error("expected error for unreachable server")
		}
	})
}

func TestNewRejectsNonPositiveRequestTimeout(t *testing.T) {
	t.Parallel()

	for _, timeout := range []time.Duration{0, -time.Second} {
		if _, err := New(testLogger(), "", "", "", timeout); err == nil {
			t.Errorf("New timeout %v: expected error", timeout)
		}
	}
}

type stalledBody struct {
	done  <-chan struct{}
	cause func() error
}

func (b stalledBody) Read([]byte) (int, error) {
	<-b.done
	return 0, b.cause()
}

func (b stalledBody) Close() error { return nil }

type pacedBody struct {
	chunks [][]byte
	delay  time.Duration
}

func (b *pacedBody) Read(p []byte) (int, error) {
	if len(b.chunks) == 0 {
		return 0, io.EOF
	}
	time.Sleep(b.delay)
	chunk := b.chunks[0]
	b.chunks = b.chunks[1:]
	return copy(p, chunk), nil
}

func (b *pacedBody) Close() error { return nil }

func TestService_URL_Timeout(t *testing.T) {
	t.Parallel()

	target, _ := url.Parse("http://192.0.2.1/stream")

	t.Run("stalled headers", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			service := &Service{
				client: &http.Client{Transport: anikotoTestTransport(func(req *http.Request) (*http.Response, error) {
					<-req.Context().Done()
					return nil, req.Context().Err()
				})},
				requestTimeout: time.Second,
			}

			if _, err := service.URL(t.Context(), target, "", ""); !errors.Is(err, ErrUpstreamTimeout) {
				t.Fatalf("URL error = %v, want ErrUpstreamTimeout", err)
			}
		})
	})

	t.Run("stalled body", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			service := &Service{
				client: &http.Client{Transport: anikotoTestTransport(func(req *http.Request) (*http.Response, error) {
					reqCtx := req.Context()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/octet-stream"}},
						Body: stalledBody{
							done:  reqCtx.Done(),
							cause: func() error { return context.Cause(reqCtx) },
						},
						Request: req,
					}, nil
				})},
				requestTimeout: time.Second,
			}

			res, err := service.URL(t.Context(), target, "", "")
			if err != nil {
				t.Fatalf("URL error = %v", err)
			}
			defer res.Body.Close()

			if _, err := io.ReadAll(res.Body); !errors.Is(err, ErrUpstreamTimeout) {
				t.Fatalf("Read error = %v, want ErrUpstreamTimeout", err)
			}
		})
	})

	t.Run("active body outlives request timeout", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			chunks := [][]byte{[]byte("one"), []byte("two"), []byte("three"), []byte("four")}
			service := &Service{
				client: &http.Client{Transport: anikotoTestTransport(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/octet-stream"}},
						Body:       &pacedBody{chunks: chunks, delay: 60 * time.Millisecond},
						Request:    req,
					}, nil
				})},
				requestTimeout: 100 * time.Millisecond,
			}

			res, err := service.URL(t.Context(), target, "", "")
			if err != nil {
				t.Fatalf("URL error = %v", err)
			}
			defer res.Body.Close()

			content, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatalf("ReadAll error = %v", err)
			}
			if string(content) != "onetwothreefour" {
				t.Errorf("content = %q, want %q", content, "onetwothreefour")
			}
		})
	})
}

func TestService_ProcessM3U8(t *testing.T) {
	t.Parallel()
	service := newTestService(t)
	proxyURL := "http://proxy.local/proxy"

	tests := []struct {
		name     string
		content  string
		baseURL  string
		expected string
	}{
		{
			name:     "absolute url",
			content:  "#EXTM3U\nhttp://example.com/segment.ts",
			baseURL:  "http://example.com/playlist.m3u8",
			expected: fmt.Sprintf("#EXTM3U\n%s?url=%s", proxyURL, url.QueryEscape("http://example.com/segment.ts")),
		},
		{
			name:     "relative url",
			content:  "#EXTM3U\nsegment.ts",
			baseURL:  "http://example.com/path/playlist.m3u8",
			expected: fmt.Sprintf("#EXTM3U\n%s?url=%s", proxyURL, url.QueryEscape("http://example.com/path/segment.ts")),
		},
		{
			name:     "relative url with trailing slash base",
			content:  "#EXTM3U\nsegment.ts",
			baseURL:  "http://example.com/path/",
			expected: fmt.Sprintf("#EXTM3U\n%s?url=%s", proxyURL, url.QueryEscape("http://example.com/path/segment.ts")),
		},
		{
			name:     "protocol relative url",
			content:  "#EXTM3U\n//example.com/segment.ts",
			baseURL:  "https://other.com/playlist.m3u8",
			expected: fmt.Sprintf("#EXTM3U\n%s?url=%s", proxyURL, url.QueryEscape("https://example.com/segment.ts")),
		},
		{
			name:     "url with URI attribute",
			content:  `#EXT-X-KEY:METHOD=AES-128,URI="http://example.com/key.bin"`,
			baseURL:  "http://example.com/playlist.m3u8",
			expected: fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI="%s?url=%s"`, proxyURL, url.QueryEscape("http://example.com/key.bin")),
		},
		{
			name:     "relative url with URI attribute",
			content:  `#EXT-X-KEY:METHOD=AES-128,URI="key.bin"`,
			baseURL:  "http://example.com/path/playlist.m3u8",
			expected: fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI="%s?url=%s"`, proxyURL, url.QueryEscape("http://example.com/path/key.bin")),
		},
		{
			name:     "already proxied URL",
			content:  fmt.Sprintf("#EXTM3U\n%s?url=http%%3A%%2F%%2Fexample.com", proxyURL),
			baseURL:  "http://example.com/playlist.m3u8",
			expected: fmt.Sprintf("#EXTM3U\n%s?url=http%%3A%%2F%%2Fexample.com", proxyURL),
		},
		{
			name:     "already proxied URI attribute",
			content:  fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI="%s?url=http%%3A%%2F%%2Fexample.com"`, proxyURL),
			baseURL:  "http://example.com/playlist.m3u8",
			expected: fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI="%s?url=http%%3A%%2F%%2Fexample.com"`, proxyURL),
		},
		{
			name:     "normalize malformed URL",
			content:  "#EXTM3U\nhttps//example.com/segment.ts",
			baseURL:  "http://example.com/playlist.m3u8",
			expected: fmt.Sprintf("#EXTM3U\n%s?url=%s", proxyURL, url.QueryEscape("https://example.com/segment.ts")),
		},
		{
			name:     "normalize malformed URL in URI",
			content:  `#EXT-X-KEY:METHOD=AES-128,URI="https//example.com/key.bin"`,
			baseURL:  "http://example.com/playlist.m3u8",
			expected: fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI="%s?url=%s"`, proxyURL, url.QueryEscape("https://example.com/key.bin")),
		},
		{
			name:     "base url no trailing slash",
			content:  "#EXTM3U\nsegment.ts",
			baseURL:  "http://example.com/path",
			expected: fmt.Sprintf("#EXTM3U\n%s?url=%s", proxyURL, url.QueryEscape("http://example.com/path/segment.ts")),
		},
		{
			name:     "empty lines",
			content:  "#EXTM3U\n\nsegment.ts\n\n",
			baseURL:  "http://example.com/playlist.m3u8",
			expected: fmt.Sprintf("#EXTM3U\n\n%s?url=%s\n", proxyURL, url.QueryEscape("http://example.com/segment.ts")),
		},
		{
			name:     "protocol relative URI attribute",
			content:  `#EXT-X-KEY:METHOD=AES-128,URI="//example.com/key.bin"`,
			baseURL:  "https://other.com/playlist.m3u8",
			expected: fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI="%s?url=%s"`, proxyURL, url.QueryEscape("https://example.com/key.bin")),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			u, _ := url.Parse(tt.baseURL)
			result := service.ProcessM3U8([]byte(tt.content), u, proxyURL, "", "")
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestService_ProcessM3U8_OriginReferer(t *testing.T) {
	t.Parallel()
	service := newTestService(t)
	proxyURL := "/proxy"

	origin := "https://megaplay.buzz"
	referer := "https://megaplay.buzz/"
	suffix := "&origin=" + url.QueryEscape(origin) + "&referer=" + url.QueryEscape(referer)

	t.Run("inner segments carry origin and referer", func(t *testing.T) {
		t.Parallel()

		content := "#EXTM3U\n#EXTINF:4.004000,\nhttps://cdn.example.com/seg-00000.ts\n"
		base, _ := url.Parse("https://cdn.example.com/path/index-f1.m3u8")

		result := service.ProcessM3U8([]byte(content), base, proxyURL, origin, referer)

		expected := "#EXTM3U\n#EXTINF:4.004000,\n" + proxyURL + "?url=" +
			url.QueryEscape("https://cdn.example.com/seg-00000.ts") + suffix
		if result != expected {
			t.Errorf("expected %q, got %q", expected, result)
		}
	})

	t.Run("sub playlists carry origin and referer", func(t *testing.T) {
		t.Parallel()

		content := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=5500000,RESOLUTION=1920x1080,NAME=\"1080p\"\n" +
			"https://cdn.example.com/path/index-f1.m3u8\n"
		base, _ := url.Parse("https://cdn.example.com/path/master.m3u8")

		result := service.ProcessM3U8([]byte(content), base, proxyURL, origin, referer)

		if !strings.Contains(result, suffix) {
			t.Errorf("expected sub playlist to carry %q, got %q", suffix, result)
		}
	})

	t.Run("uri attributes carry origin and referer", func(t *testing.T) {
		t.Parallel()

		content := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://cdn.example.com/key.bin\"\n"
		base, _ := url.Parse("https://cdn.example.com/path/playlist.m3u8")

		result := service.ProcessM3U8([]byte(content), base, proxyURL, origin, referer)

		expected := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"" + proxyURL + "?url=" +
			url.QueryEscape("https://cdn.example.com/key.bin") + suffix + "\""
		if result != expected {
			t.Errorf("expected %q, got %q", expected, result)
		}
	})

	t.Run("no origin or referer adds no suffix", func(t *testing.T) {
		t.Parallel()

		content := "#EXTM3U\nhttps://cdn.example.com/seg-00000.ts\n"
		base, _ := url.Parse("https://cdn.example.com/path/playlist.m3u8")

		result := service.ProcessM3U8([]byte(content), base, proxyURL, "", "")

		expected := "#EXTM3U\n" + proxyURL + "?url=" +
			url.QueryEscape("https://cdn.example.com/seg-00000.ts")
		if result != expected {
			t.Errorf("expected %q, got %q", expected, result)
		}
	})
}

func TestDecompressContent(t *testing.T) {
	t.Parallel()
	service := newTestService(t)

	t.Run("empty encoding", func(t *testing.T) {
		t.Parallel()
		res, err := service.DecompressContent([]byte("test"), "")
		if err != nil {
			t.Fatal(err)
		}
		if string(res) != "test" {
			t.Errorf("expected test, got %s", res)
		}
	})

	t.Run("unknown encoding", func(t *testing.T) {
		t.Parallel()
		res, err := service.DecompressContent([]byte("test"), "unknown")
		if err != nil {
			t.Fatal(err)
		}
		if string(res) != "test" {
			t.Errorf("expected test, got %s", res)
		}
	})

	t.Run("invalid gzip data", func(t *testing.T) {
		t.Parallel()
		_, err := service.DecompressContent([]byte("not gzip"), "gzip")
		if err == nil {
			t.Error("expected error for invalid gzip data")
		}
	})
}

func TestValidationError(t *testing.T) {
	t.Parallel()
	err := &ValidationError{err: errors.New("test error")}
	if err.Error() != "test error" {
		t.Errorf("expected 'test error', got %v", err.Error())
	}

	errEmpty := &ValidationError{err: nil}
	if errEmpty.Error() != "" {
		t.Errorf("expected empty string, got %v", errEmpty.Error())
	}
}

func TestIsActualM3U8Content(t *testing.T) {
	t.Parallel()
	if !IsActualM3U8Content([]byte("#EXTM3U\n...")) {
		t.Error("expected true for #EXTM3U")
	}
	if !IsActualM3U8Content([]byte("#EXT-X-STREAM-INF\n...")) {
		t.Error("expected true for #EXT-X-STREAM-INF")
	}
	if IsActualM3U8Content([]byte("hello world")) {
		t.Error("expected false for random text")
	}
}

func TestDecompressContent_InvalidData(t *testing.T) {
	t.Parallel()
	service := newTestService(t)
	invalidData := []byte("this is not compressed data")

	t.Run("invalid deflate", func(t *testing.T) {
		t.Parallel()
		_, err := service.DecompressContent(invalidData, "deflate")
		if err == nil {
			t.Error("expected error for invalid deflate data")
		}
	})

	t.Run("invalid zlib", func(t *testing.T) {
		t.Parallel()
		_, err := service.DecompressContent(invalidData, "zlib")
		if err == nil {
			t.Error("expected error for invalid zlib data")
		}
	})

	t.Run("invalid zstd", func(t *testing.T) {
		t.Parallel()
		_, err := service.DecompressContent(invalidData, "zstd")
		if err == nil {
			t.Error("expected error for invalid zstd data")
		}
	})
}

func TestValidateURL_LookupFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("nonexistent host", func(t *testing.T) {
		t.Parallel()
		u, _ := url.Parse("http://this-host-surely-does-not-exist.local")
		err := validateURL(ctx, u)
		if err == nil {
			t.Error("expected error for nonexistent host")
		}
	})
}

func TestService_URL_ContextCanceled(t *testing.T) {
	t.Parallel()
	service := newTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	u, _ := url.Parse("http://example.com")
	_, err := service.URL(ctx, u, "", "")
	if err == nil {
		t.Error("expected error due to canceled context")
	}
}
