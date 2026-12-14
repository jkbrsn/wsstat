package app

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jkbrsn/wsstat/v3"
	"github.com/stretchr/testify/require"
)

// captureOutput points c's output at a buffer, runs fn, and returns what it printed.
func captureOutput(t *testing.T, c *Client, fn func() error) string {
	t.Helper()
	var buf bytes.Buffer
	c.stdout, c.ow = &buf, nil
	require.NoError(t, fn())
	return buf.String()
}

func sampleResult(t *testing.T) *wsstat.Result {
	t.Helper()
	u, err := url.Parse("wss://example.test/ws")
	require.NoError(t, err)
	return &wsstat.Result{
		URL:            u,
		IPs:            []string{"192.0.2.1", "198.51.100.2"},
		MessageCount:   2,
		RequestHeaders: http.Header{"Sec-WebSocket-Version": {"13"}},
		ResponseHeaders: http.Header{
			"Server": {"demo"},
		},
		TLSState: &tls.ConnectionState{
			Version:          tls.VersionTLS13,
			CipherSuite:      tls.TLS_AES_128_GCM_SHA256,
			PeerCertificates: []*x509.Certificate{{}},
		},
	}
}

func sampleTimingResult(t *testing.T) *wsstat.Result {
	t.Helper()
	u, err := url.Parse("wss://example.test/ws")
	require.NoError(t, err)
	return &wsstat.Result{
		URL:          u,
		MessageCount: 1,
		//revive:disable:add-constant test fixture values
		DNSLookup:        10 * time.Millisecond,
		TCPConnection:    20 * time.Millisecond,
		TLSHandshake:     30 * time.Millisecond,
		WSHandshake:      40 * time.Millisecond,
		MessageRTT:       50 * time.Millisecond,
		DNSLookupDone:    10 * time.Millisecond,
		TCPConnected:     30 * time.Millisecond,
		TLSHandshakeDone: 60 * time.Millisecond,
		WSHandshakeDone:  80 * time.Millisecond,
		TotalTime:        120 * time.Millisecond,
		//revive:enable:add-constant
	}
}

// subscriptionTestServer is a test server for testing subscription mode.
type subscriptionTestServer struct {
	wsURL   *url.URL
	events  chan<- string
	ready   <-chan struct{}
	cleanup func()
}

// waitReady blocks until the client's first frame reaches the server, failing the test instead
// of hanging when the client never connects.
func (s subscriptionTestServer) waitReady(t *testing.T) {
	t.Helper()
	select {
	case <-s.ready:
	case <-time.After(2 * time.Second):
		t.Fatal("subscription test server: client never connected")
	}
}

// newSubscriptionTestServer creates a new subscription test server.
func newSubscriptionTestServer(t *testing.T) subscriptionTestServer {
	t.Helper()

	events := make(chan string, 4) //revive:disable-line:add-constant test buffer size
	done := make(chan struct{})
	ready := make(chan struct{})
	var once sync.Once
	closeReady := func() {
		once.Do(func() {
			close(ready)
		})
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			closeReady()
			return
		}
		defer func() {
			_ = conn.CloseNow()
		}()
		conn.SetReadLimit(-1)
		ctx := r.Context()

		if _, _, err := conn.Read(ctx); err != nil {
			closeReady()
			return
		}
		closeReady()

		// Drain reads in the background so the client's Close frame is processed and
		// echoed promptly; otherwise this write-only server would never answer the
		// closing handshake and the client would stall on coder's 5s timeout.
		ctx = conn.CloseRead(ctx)

		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case msg, ok := <-events:
				if !ok {
					return
				}
				if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
					return
				}
			}
		}
	}))

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	cleanup := func() {
		closeReady()
		close(done)
		close(events)
		server.Close()
	}

	return subscriptionTestServer{
		wsURL:   wsURL,
		events:  events,
		ready:   ready,
		cleanup: cleanup,
	}
}

// conversationTestServer is a test server that records every inbound frame and
// echoes each back prefixed with "ack:", for testing multi-message stream sends.
type conversationTestServer struct {
	wsURL    *url.URL
	received <-chan string
	cleanup  func()
}

// newConversationTestServer creates a new conversation test server.
func newConversationTestServer(t *testing.T) conversationTestServer {
	t.Helper()

	received := make(chan string, 8) //revive:disable-line:add-constant test buffer size

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() {
			_ = conn.CloseNow()
		}()
		conn.SetReadLimit(-1)
		ctx := r.Context()

		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			received <- string(data)
			reply := append([]byte("ack:"), data...)
			if err := conn.Write(ctx, websocket.MessageText, reply); err != nil {
				return
			}
		}
	}))

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	return conversationTestServer{
		wsURL:    wsURL,
		received: received,
		cleanup:  server.Close,
	}
}

func decodeJSONLine(t *testing.T, output string) map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(output)
	require.NotEmpty(t, trimmed)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(trimmed), &payload))
	return payload
}

func asMap(t *testing.T, value any) map[string]any {
	t.Helper()
	result, ok := value.(map[string]any)
	require.Truef(t, ok, "expected map[string]any, got %T", value)
	return result
}

func asSlice(t *testing.T, value any) []any {
	t.Helper()
	result, ok := value.([]any)
	require.Truef(t, ok, "expected []any, got %T", value)
	return result
}

// closeStatusServer echoes every data frame (answering pings as it reads) and reports the
// close status the client's disconnect carried: 1000 for a completed closing handshake, -1
// for a connection dropped without a Close frame.
type closeStatusServer struct {
	wsURL     *url.URL
	connected <-chan struct{}
	status    <-chan int
}

// newCloseStatusServer starts a closeStatusServer for a single connection; it is torn down via
// t.Cleanup.
func newCloseStatusServer(t *testing.T) closeStatusServer {
	t.Helper()

	connected := make(chan struct{})
	status := make(chan int, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		close(connected)
		for {
			typ, data, err := conn.Read(r.Context())
			if err != nil {
				status <- int(websocket.CloseStatus(err))
				return
			}
			if err := conn.Write(r.Context(), typ, data); err != nil {
				status <- int(websocket.CloseStatus(err))
				return
			}
		}
	}))
	t.Cleanup(server.Close)

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)
	return closeStatusServer{wsURL: wsURL, connected: connected, status: status}
}

// waitStatus returns the close status the server observed, failing the test if the client
// never disconnects.
func (s closeStatusServer) waitStatus(t *testing.T) int {
	t.Helper()
	select {
	case code := <-s.status:
		return code
	case <-time.After(5 * time.Second):
		t.Fatal("close status server: client never disconnected")
		return 0
	}
}
