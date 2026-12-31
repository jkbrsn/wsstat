package wsstat

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDialStopsAtRedirect redirects a wss dial to a plaintext server: the dial must fail without
// a request, and so without the caller's headers, reaching the target.
func TestDialStopsAtRedirect(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer target.Close()

	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewTLSServer(http.RedirectHandler(target.URL+"/echo", status))
			defer srv.Close()
			u, err := url.Parse("wss" + strings.TrimPrefix(srv.URL, "https"))
			require.NoError(t, err)

			ws := New(WithTLSConfig(&tls.Config{InsecureSkipVerify: true}))
			defer ws.Close()
			err = ws.DialContext(t.Context(), u, http.Header{"X-Api-Key": {"s3cret"}})
			require.ErrorIs(t, err, websocket.ErrBadStatus)
			assert.ErrorContains(t, err, http.StatusText(status))
			assert.ErrorContains(t, err, target.URL+"/echo")
			assert.Zero(t, hits.Load())
		})
	}
}

// TestDialRedirectLocation covers how the server-controlled Location is rendered in the error.
func TestDialRedirectLocation(t *testing.T) {
	const invalid = "without a valid Location"
	tests := []struct{ name, location, want string }{
		{"relative", "/v2?x=1", `/v2?x=1", not followed`},
		{"userinfo", "wss://user:hunter2@other.test/v2", `"wss://other.test/v2"`},
		{"missing", "", invalid},
		{"unparsable", "http://user:hunter2@[bad", invalid},
		{"opaque", "http:user:hunter2@other.test", invalid},
		{"C1 control", "ws://other.test/?q=\u009b31m", `"ws://other.test/?q=\u009b31m"`},
		{"oversized", "ws://other.test/" + strings.Repeat("a", 8<<10), `aaa", not followed`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) {
					if tt.location != "" {
						w.Header().Set("Location", tt.location)
					}
					w.WriteHeader(http.StatusFound)
				}))
			defer srv.Close()
			u, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
			require.NoError(t, err)
			u.User = url.UserPassword("me", "hunter2")

			ws := New()
			defer ws.Close()
			err = ws.DialContext(t.Context(), u, nil)
			require.ErrorIs(t, err, websocket.ErrBadStatus)
			assert.ErrorContains(t, err, "302 Found")
			assert.ErrorContains(t, err, tt.want)
			assert.NotContains(t, err.Error(), "hunter2")
			assert.NotContains(t, err.Error(), "\u009b")
			assert.Less(t, len(err.Error()), 4<<10)
			if tt.name == "relative" {
				assert.ErrorContains(t, err, `"ws://`+u.Host+tt.location+`"`)
			}
		})
	}
}

// TestDialRedirectStalledBody asserts a redirect whose body never arrives fails the dial at once.
// Reading the body would take coder's full 3s limit.
func TestDialRedirectStalledBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/v2")
		w.WriteHeader(http.StatusFound)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	u, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
	require.NoError(t, err)

	ws := New()
	defer ws.Close()
	start := time.Now()
	require.ErrorContains(t, ws.DialContext(t.Context(), u, nil), "302 Found")
	assert.Less(t, time.Since(start), 3*time.Second)
}
