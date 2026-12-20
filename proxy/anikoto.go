package proxy

import (
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const anikotoAPIHost = "anikotoapi.site"

type anikotoTransport struct {
	upstream http.RoundTripper
	slot     chan struct{}

	// The slot protects the cooldown state.
	cooldown time.Time
	failures int
}

func (t *anikotoTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(strings.TrimSuffix(req.URL.Hostname(), "."), anikotoAPIHost) {
		return t.upstream.RoundTrip(req)
	}

	select {
	case t.slot <- struct{}{}:
		defer func() { <-t.slot }()
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}

	if remaining := time.Until(t.cooldown); remaining > 0 {
		return &http.Response{
			Status:     "429 Too Many Requests",
			StatusCode: http.StatusTooManyRequests,
			Header: http.Header{
				"Cache-Control": {"no-store"},
				"Retry-After":   {retryAfterSeconds(remaining)},
			},
			Body:    http.NoBody,
			Request: req,
		}, nil
	}

	resp, err := t.upstream.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	if resp.StatusCode == http.StatusTooManyRequests {
		t.failures = min(t.failures+1, 5)
		t.cooldown = anikotoCooldown(resp.Header, now, t.failures)
		resp.Header.Set("Retry-After", retryAfterSeconds(t.cooldown.Sub(now)))
	} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		t.failures = 0
		if strings.TrimSpace(resp.Header.Get("X-Ratelimit-Remaining")) == "0" {
			t.cooldown = anikotoCooldown(resp.Header, now, 1)
		}
	}

	return resp, nil
}

func anikotoCooldown(headers http.Header, now time.Time, failures int) time.Time {
	retryAfter := strings.TrimSpace(headers.Get("Retry-After"))
	if seconds, err := strconv.ParseUint(retryAfter, 10, 31); err == nil && seconds > 0 {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if deadline, err := http.ParseTime(retryAfter); err == nil && deadline.After(now) {
		return deadline
	}
	if reset, err := strconv.ParseInt(strings.TrimSpace(headers.Get("X-Ratelimit-Reset")), 10, 64); err == nil {
		if deadline := time.Unix(reset, 0); deadline.After(now) {
			return deadline
		}
	}

	backoff := time.Second << failures
	return now.Add(backoff + rand.N(backoff/2)) //nolint:gosec // Retry jitter does not need cryptographic randomness.
}

func retryAfterSeconds(delay time.Duration) string {
	return strconv.FormatInt(int64((delay-1)/time.Second)+1, 10)
}
