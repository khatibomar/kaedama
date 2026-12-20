package proxy

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type anikotoTestTransport func(*http.Request) (*http.Response, error)

func (f anikotoTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAnikotoTransportStopsQueuedRequestsOn429(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var requests sync.WaitGroup
		release := make(chan struct{})
		transport := &anikotoTransport{
			slot: make(chan struct{}, 1),
			upstream: anikotoTestTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/first":
					<-release
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Retry-After": {"3"}},
						Body:       http.NoBody,
					}, nil
				case "/queued":
					t.Error("queued request reached the upstream during cooldown")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}),
		}

		requests.Go(func() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://anikotoapi.site/first", nil)
			checkAnikotoResponse(t, transport, req, http.StatusTooManyRequests, "3")
		})
		synctest.Wait()
		requests.Go(func() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://anikotoapi.site/queued", nil)
			checkAnikotoResponse(t, transport, req, http.StatusTooManyRequests, "3")
		})
		synctest.Wait()

		other := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/independent", nil)
		checkAnikotoResponse(t, transport, other, http.StatusOK, "")
		close(release)
		requests.Wait()

		time.Sleep(3 * time.Second)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://anikotoapi.site/resume", nil)
		checkAnikotoResponse(t, transport, req, http.StatusOK, "")
	})
}

func TestAnikotoTransportPausesWhenBudgetIsExhausted(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		hits := 0
		reset := strconv.FormatInt(time.Now().Add(5*time.Second).Unix(), 10)
		transport := &anikotoTransport{
			slot: make(chan struct{}, 1),
			upstream: anikotoTestTransport(func(req *http.Request) (*http.Response, error) {
				hits++
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       http.NoBody,
					Header: http.Header{
						"X-Ratelimit-Remaining": {"0"},
						"X-Ratelimit-Reset":     {reset},
					},
				}, nil
			}),
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://anikotoapi.site/recent-anime", nil)
		checkAnikotoResponse(t, transport, req, http.StatusOK, "")
		checkAnikotoResponse(t, transport, req, http.StatusTooManyRequests, "5")
		time.Sleep(5 * time.Second)
		checkAnikotoResponse(t, transport, req, http.StatusOK, "")
		if hits != 2 {
			t.Errorf("upstream requests = %d, want 2", hits)
		}
	})
}

func checkAnikotoResponse(t *testing.T, transport http.RoundTripper, req *http.Request, status int, retryAfter string) {
	t.Helper()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Errorf("upstream request: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != status || resp.Header.Get("Retry-After") != retryAfter {
		t.Errorf("status = %d and Retry-After = %q, want %d and %q",
			resp.StatusCode, resp.Header.Get("Retry-After"), status, retryAfter)
	}
}
