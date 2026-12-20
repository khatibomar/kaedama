package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/khatibomar/kaedama/proxy"
)

const maxCacheAge = 1<<31 - 1

func proxyCacheLifetime(resp *proxy.Result, started time.Time) (bool, time.Time, time.Duration, time.Time) {
	if resp.Status < 200 || resp.Status >= 300 || resp.Status == http.StatusPartialContent {
		return false, time.Time{}, 0, time.Time{}
	}
	if _, ok := resp.Headers["Set-Cookie"]; ok {
		return false, time.Time{}, 0, time.Time{}
	}
	if strings.TrimSpace(resp.Headers["Vary"]) == "*" {
		return false, time.Time{}, 0, time.Time{}
	}

	lifetime, ok := responseMaxAge(resp.Headers["Cache-Control"])
	if !ok {
		return false, time.Time{}, 0, time.Time{}
	}

	received := time.Now()
	date, err := http.ParseTime(resp.Headers["Date"])
	if err != nil {
		date = received
	}
	age := max(0, received.Sub(date))
	if rawAge, ok := resp.Headers["Age"]; ok {
		headerAge, valid := cacheDeltaSeconds(rawAge)
		if !valid {
			return false, time.Time{}, 0, time.Time{}
		}
		age = max(age, headerAge+received.Sub(started))
	}
	age = min(age, maxCacheAge*time.Second)

	var expires time.Time
	switch {
	case lifetime >= 0:
		expires = received.Add(lifetime - age)
	case resp.Headers["Expires"] != "":
		expiration, err := http.ParseTime(resp.Headers["Expires"])
		if err != nil {
			return false, time.Time{}, 0, time.Time{}
		}
		expires = received.Add(max(0, expiration.Sub(date)) - age)
	}

	return expires.IsZero() || expires.After(received), received, age, expires
}

func responseMaxAge(cacheControl string) (time.Duration, bool) {
	maxAge, sharedMaxAge := -time.Second, -time.Second
	for directive := range strings.SplitSeq(cacheControl, ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(directive), "=")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "no-store", "private", "no-cache":
			return 0, false
		case "max-age", "s-maxage":
			age, ok := cacheDeltaSeconds(strings.Trim(strings.TrimSpace(value), `"`))
			if !ok {
				return 0, false
			}
			if strings.EqualFold(strings.TrimSpace(name), "s-maxage") {
				sharedMaxAge = minAge(sharedMaxAge, age)
			} else {
				maxAge = minAge(maxAge, age)
			}
		default:
			// Skip ambiguous directives split inside a quoted value.
			if strings.Count(value, `"`)%2 != 0 {
				return 0, false
			}
		}
	}
	if sharedMaxAge >= 0 {
		return sharedMaxAge, true
	}
	return maxAge, true
}

func minAge(previous, next time.Duration) time.Duration {
	if previous < 0 {
		return next
	}
	return min(previous, next)
}

func cacheDeltaSeconds(value string) (time.Duration, bool) {
	seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	return time.Duration(min(seconds, maxCacheAge)) * time.Second, err == nil
}
