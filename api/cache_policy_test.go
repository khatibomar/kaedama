package api

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/khatibomar/kaedama/proxy"
)

func TestProxyCacheLifetime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		for _, tt := range []struct {
			name    string
			headers map[string]string
			store   bool
			expires time.Time
		}{
			{name: "use configured TTL", store: true},
			{name: "private", headers: map[string]string{"Cache-Control": "max-age=60, private"}},
			{name: "no store", headers: map[string]string{"Cache-Control": "public, no-store"}},
			{name: "requires revalidation", headers: map[string]string{"Cache-Control": "no-cache"}},
			{name: "cookie", headers: map[string]string{"Set-Cookie": "session=example"}},
			{name: "already stale", headers: map[string]string{"Cache-Control": "max-age=20", "Age": "30"}},
			{
				name: "age reduces freshness",
				headers: map[string]string{
					"Cache-Control": "max-age=20, s-maxage=60",
					"Age":           "30",
				},
				store:   true,
				expires: now.Add(30 * time.Second),
			},
			{
				name: "expiry uses origin date",
				headers: map[string]string{
					"Date":    now.Add(-5 * time.Second).UTC().Format(http.TimeFormat),
					"Expires": now.Add(10 * time.Second).UTC().Format(http.TimeFormat),
				},
				store:   true,
				expires: now.Add(10 * time.Second),
			},
		} {
			resp := &proxy.Result{Status: http.StatusOK, Headers: tt.headers}
			store, _, _, expires := proxyCacheLifetime(resp, now)
			if store != tt.store || (store && !expires.Equal(tt.expires)) {
				t.Errorf("%s: store = %t, expires = %s, want %t and %s", tt.name, store, expires, tt.store, tt.expires)
			}
		}
	})
}
