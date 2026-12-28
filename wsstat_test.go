package wsstat

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	echoServer       *httptest.Server // shared echo server on a random port
	echoServerAddrWs *url.URL         // ws:// URL to the echo server's /echo path
	echoServerPort   string           // the echo server's port, for resolve-override tests
)

// TestMain starts a single shared echo server on a random port and runs the tests.
// httptest.NewServer is listening before it returns, so no readiness poll is needed.
func TestMain(m *testing.M) {
	echoServer = httptest.NewServer(http.HandlerFunc(echoHandler))
	defer echoServer.Close()

	host := strings.TrimPrefix(echoServer.URL, "http://")
	_, echoServerPort, _ = net.SplitHostPort(host)
	echoServerAddrWs = &url.URL{Scheme: "ws", Host: host, Path: "/echo"}

	m.Run()
}

// echoHostPort builds a "host:port" key on the shared echo server's port, used to key
// WithResolves overrides at a known port without hardcoding one.
func echoHostPort(host string) string { return net.JoinHostPort(host, echoServerPort) }

// echoHostURL builds a ws:// echo URL for host on the shared echo server's port.
func echoHostURL(host string) string { return "ws://" + echoHostPort(host) + "/echo" }

func TestWithBufferSize(t *testing.T) {
	t.Run("custom buffer size is applied", func(t *testing.T) {
		ws := New(WithBufferSize(16))
		defer ws.Close()

		assert.Equal(t, 16, cap(ws.readChan))
		assert.Equal(t, 16, cap(ws.writeChan))
	})

	t.Run("default buffer size", func(t *testing.T) {
		ws := New()
		defer ws.Close()

		assert.Equal(t, defaultChanBufferSize, cap(ws.readChan))
		assert.Equal(t, defaultChanBufferSize, cap(ws.writeChan))
	})

	t.Run("zero buffer size creates unbuffered channels", func(t *testing.T) {
		ws := New(WithBufferSize(0))
		defer ws.Close()

		assert.Equal(t, 0, cap(ws.readChan))
		assert.Equal(t, 0, cap(ws.writeChan))
	})

	t.Run("negative buffer size clamps to unbuffered", func(t *testing.T) {
		ws := New(WithBufferSize(-1))
		defer ws.Close()

		assert.Equal(t, 0, cap(ws.readChan))
		assert.Equal(t, 0, cap(ws.writeChan))
	})
}

// TestWithTimeoutNonPositive verifies that a zero or negative timeout keeps the default
// instead of failing every bounded read, write and dial at once.
func TestWithTimeoutNonPositive(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		ws := New(WithTimeout(d))
		assert.Equal(t, defaultTimeout, ws.timeout, "timeout %v", d)

		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		ws.WriteMessage(TextMessage, []byte("hi"))
		_, p, err := ws.ReadMessage()
		require.NoError(t, err, "timeout %v", d)
		assert.Equal(t, "hi", string(p))
		ws.Close()
	}
}

func TestDial(t *testing.T) {
	testStart := time.Now()
	ws := New()
	defer ws.Close()

	err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
	assert.NoError(t, err)
	assert.NotNil(t, ws.conn.Load())
	validateDialResult(testStart, ws, echoServerAddrWs, getFunctionName(), t)
}

func TestWriteReadClose(t *testing.T) {
	testStart := time.Now()
	ws := New()
	defer func() {
		ws.Close()
		validateCloseResult(ws, getFunctionName(), t)
	}()

	err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
	assert.NoError(t, err)
	validateDialResult(testStart, ws, echoServerAddrWs, getFunctionName(), t)

	message := []byte("Hello, world!")
	ws.WriteMessage(TextMessage, message)
	_, receivedMessage, err := ws.ReadMessage()
	assert.NoError(t, err)
	assert.Equal(t, message, receivedMessage, "Received message does not match sent message")

	// Call close before defer, since Close calls calculateResult
	ws.Close()

	validateOneHitResult(ws, getFunctionName(), t)
}

func TestBufferedReadWrite(t *testing.T) {
	testStart := time.Now()

	t.Run("No reads", func(t *testing.T) {
		ws := New()
		defer func() {
			ws.Close()
			validateCloseResult(ws, getFunctionName(), t)
		}()

		err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
		assert.NoError(t, err)
		validateDialResult(testStart, ws, echoServerAddrWs, getFunctionName(), t)

		message := []byte("Hello, world!")
		ws.WriteMessage(TextMessage, message)
		ws.WriteMessage(TextMessage, message)
		ws.WriteMessage(TextMessage, message)
		time.Sleep(10 * time.Millisecond) // Wait for messages to be sent

		result := ws.ExtractResult()
		assert.NotNil(t, result)
		assert.Greater(t, result.TotalTime, time.Duration(0),
			"Exepcted valid TotalTime despite no reads")
		assert.Equal(t, time.Duration(0), result.MessageRTT, "Expected 0 MessageRTT with no reads")
	})

	t.Run("Writes and reads", func(t *testing.T) {
		ws := New()
		defer func() {
			ws.Close()
			validateCloseResult(ws, getFunctionName(), t)
		}()

		err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
		assert.NoError(t, err)
		validateDialResult(testStart, ws, echoServerAddrWs, getFunctionName(), t)

		message := []byte("Hello, world!")
		messageCount := 75
		for range make([]struct{}, messageCount) {
			ws.WriteMessage(TextMessage, message)
		}
		time.Sleep(25 * time.Millisecond) // Wait for messages to be sent

		result := ws.ExtractResult()
		assert.NotNil(t, result)
		assert.Greater(t, result.TotalTime, time.Duration(0),
			"Exepcted valid TotalTime despite no reads")
		assert.Equal(t, time.Duration(0), result.MessageRTT, "Expected 0 MessageRTT with no reads")
		assert.Zero(t, result.MessageCount, "Expected 0 MessageCount with no reads")

		for range messageCount {
			_, receivedMessage, err := ws.ReadMessage()
			assert.NoError(t, err)
			assert.Equal(t, message, receivedMessage,
				"Received message does not match sent message")
		}

		result = ws.ExtractResult()
		assert.NotNil(t, result)
		assert.Greater(t, result.TotalTime, time.Duration(0), "Exepcted valid TotalTime")
		assert.Greater(t, result.MessageRTT, time.Duration(0), "Exepcted valid MessageRTT")
		assert.Equal(t, messageCount, result.MessageCount, "Expected correct MessageCount")
	})
}

func TestSubscribeReceivesMessage(t *testing.T) {
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("hello-sub"),
	})
	require.NoError(t, err)

	select {
	case msg := <-sub.Updates():
		assert.Equal(t, "hello-sub", string(msg.Data))
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subscription message")
	}

	require.Eventually(t, func() bool {
		return sub.MessageCount() >= 1
	}, time.Second, 10*time.Millisecond)

	sub.Cancel()
	select {
	case <-sub.Done():
	case <-time.After(time.Second):
		t.Fatal("subscription did not close after cancel")
	}

	ws.Close()

	result := ws.ExtractResult()
	require.NotNil(t, result.Subscriptions)
	stats, ok := result.Subscriptions[sub.ID]
	require.True(t, ok, "expected subscription stats to be archived")
	assert.EqualValues(t, 1, stats.MessageCount)
	assert.Greater(t, stats.FirstEvent, time.Duration(0))
	assert.GreaterOrEqual(t, stats.LastEvent, stats.FirstEvent)
}

func TestSubscribePayloadDoesNotSkewMessageRTT(t *testing.T) {
	// Regression: Subscribe's initial payload used to be recorded in the RTT write
	// ledger while subscription responses never touch the read ledger, so a session
	// mixing a subscription with request/response measurement ended with more writes
	// than reads and calculateResultLocked silently zeroed MessageRTT.
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("hello-sub"),
	})
	require.NoError(t, err)

	select {
	case msg := <-sub.Updates():
		assert.Equal(t, "hello-sub", string(msg.Data))
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subscription message")
	}

	require.NoError(t, ws.PingPong())

	result := ws.ExtractResult()
	assert.Greater(t, result.MessageRTT, time.Duration(0),
		"subscription payload write must not unbalance the RTT ledger")
}

// TestMessageCountWithUnpairedRead covers a server that sends an unsolicited banner before
// echoing: the read ledger then holds one entry more than the write ledger. MessageRTT stays
// 0 because write/read pairing is ambiguous, but MessageCount still reports the completed
// round trip instead of collapsing to 0.
func TestMessageCountWithUnpairedRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx := r.Context()
		if err := conn.Write(ctx, websocket.MessageText, []byte("banner")); err != nil {
			return
		}
		for {
			mt, p, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if err := conn.Write(ctx, mt, p); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	target, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
	require.NoError(t, err)

	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))

	_, banner, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "banner", string(banner))
	ws.WriteMessage(TextMessage, []byte("ping"))
	_, echo, err := ws.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "ping", string(echo))

	result := ws.ExtractResult()
	assert.Equal(t, 1, result.MessageCount)
	assert.Zero(t, result.MessageRTT)
}

func TestDialContextSingleUse(t *testing.T) {
	t.Run("dial after close is rejected", func(t *testing.T) {
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		ws.Close()
		// Close is permanent: a redial would start pumps nothing can ever cancel.
		err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
		assert.ErrorIs(t, err, ErrClosed)
	})

	t.Run("second dial on a live instance is rejected", func(t *testing.T) {
		ws := New()
		defer ws.Close()
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already dialed")
	})

	t.Run("failed dial leaves the instance reusable", func(t *testing.T) {
		ws := New()
		defer ws.Close()
		badTarget, err := url.Parse("ws://127.0.0.1:1")
		require.NoError(t, err)
		require.Error(t, ws.DialContext(t.Context(), badTarget, http.Header{}))
		// The failed dial releases its child of the caller's ctx instead of keeping it
		// attached until a retry or Close.
		select {
		case <-ws.ctx.Done():
		default:
			t.Fatal("failed dial left its connection context live")
		}
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		assert.NoError(t, ws.ctx.Err())
	})
}

func TestSubscriptionSurvivesIdleBeyondTimeout(t *testing.T) {
	// Regression: the per-read dial/read timeout must not tear down a long-lived
	// subscription that is merely idle. A 5s (here 100ms) silence used to finalize
	// every active subscription with a deadline error and close the connection.
	t.Parallel()
	ws := New(WithTimeout(100 * time.Millisecond))
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("first"),
	})
	require.NoError(t, err)

	select {
	case msg := <-sub.Updates():
		assert.Equal(t, "first", string(msg.Data))
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial subscription message")
	}

	// Stay idle well beyond the read timeout; the subscription must not be finalized.
	select {
	case <-sub.Done():
		t.Fatal("subscription torn down while idle past the read timeout")
	case <-time.After(500 * time.Millisecond):
	}

	// The stream is still live: a later message is still delivered.
	ws.WriteMessage(TextMessage, []byte("later"))
	select {
	case msg := <-sub.Updates():
		assert.Equal(t, "later", string(msg.Data))
	case <-time.After(2 * time.Second):
		t.Fatal("subscription stopped receiving after the idle period")
	}

	sub.Cancel()
	<-sub.Done()
}

func TestSubscriptionSurvivesLateFirstFrame(t *testing.T) {
	// Not parallel: Subscribe must land inside the 150ms read bound, which load could use up.
	//
	// Regression: the read pump reaches its first bounded read before the dialer's caller can
	// Subscribe, so the bound used to be armed from a stale "no subscription active" snapshot
	// and fire regardless. Its cancel tears down the whole coder connection, so a subscription
	// registered in that window died ~timeout after dial with "use of closed network
	// connection" — on any feed that does not speak within the read timeout.
	gate := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		// Consume the subscribe payload explicitly (CloseRead kills the connection on a data
		// frame), then drain so the client's close frame is answered. Stay silent on the write
		// side until the gate opens.
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		ctx := conn.CloseRead(r.Context())
		select {
		case <-gate:
		case <-ctx.Done():
			return
		}
		_ = conn.Write(ctx, websocket.MessageText, []byte("late"))
		<-ctx.Done()
	}))
	defer server.Close()

	target, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	ws := New(WithTimeout(150 * time.Millisecond))
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))

	// Let the read pump enter its bounded read first: this is the window the stale snapshot
	// used to be taken in, and subscribing after it is what the fix has to survive.
	time.Sleep(20 * time.Millisecond)

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("subscribe"),
	})
	require.NoError(t, err)

	select {
	case <-sub.Done():
		t.Fatal("subscription torn down by the read bound armed before it registered")
	case <-time.After(400 * time.Millisecond):
	}

	close(gate)
	select {
	case msg := <-sub.Updates():
		require.NoError(t, msg.Err)
		assert.Equal(t, "late", string(msg.Data))
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the late first frame")
	}

	sub.Cancel()
	<-sub.Done()
}

func TestProxyForTarget(t *testing.T) {
	// The transport sees the target as http/https, not ws/wss, so the mapping has to match or
	// the HTTP_PROXY/HTTPS_PROXY split (and NO_PROXY matching) resolves against the wrong
	// scheme. Credentials must be redacted because the value is printed.
	proxied := func(scheme, host string) func(*http.Request) (*url.URL, error) {
		return func(req *http.Request) (*url.URL, error) {
			if req.URL.Scheme != scheme {
				return nil, nil
			}
			return &url.URL{Scheme: "http", Host: host}, nil
		}
	}

	tests := []struct {
		name    string
		target  string
		resolve func(*http.Request) (*url.URL, error)
		want    string
	}{
		{
			name:    "wss maps to https",
			target:  "wss://example.com/ws",
			resolve: proxied("https", "proxy:8080"),
			want:    "http://proxy:8080",
		},
		{
			name:    "ws maps to http",
			target:  "ws://example.com/ws",
			resolve: proxied("http", "proxy:8080"),
			want:    "http://proxy:8080",
		},
		{
			name:    "wss does not match an http-only proxy",
			target:  "wss://example.com/ws",
			resolve: proxied("http", "proxy:8080"),
			want:    "",
		},
		{
			name:    "no proxy configured",
			target:  "wss://example.com/ws",
			resolve: func(*http.Request) (*url.URL, error) { return nil, nil },
			want:    "",
		},
		{
			name:   "credentials are redacted",
			target: "wss://example.com/ws",
			resolve: func(*http.Request) (*url.URL, error) {
				return url.Parse("http://user:sekret@proxy:8080")
			},
			want: "http://user:xxxxx@proxy:8080",
		},
		{
			name:   "resolver error yields no proxy",
			target: "wss://example.com/ws",
			resolve: func(*http.Request) (*url.URL, error) {
				return nil, errors.New("bad proxy url")
			},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target, err := url.Parse(tc.target)
			require.NoError(t, err)
			assert.Equal(t, tc.want, proxyForTargetVia(target, tc.resolve))
		})
	}

	t.Run("nil target", func(t *testing.T) {
		assert.Empty(t, proxyForTargetVia(nil, func(*http.Request) (*url.URL, error) {
			t.Fatal("resolver must not be consulted for a nil target")
			return nil, nil
		}))
	})
}

func TestResultFormatShowsProxyCaveat(t *testing.T) {
	// A proxied run still reports timings, so %+v has to say what they measure.
	target, err := url.Parse("wss://example.com/ws")
	require.NoError(t, err)

	direct := &Result{URL: target, IPs: []string{"10.0.0.1"}}
	assert.NotContains(t, fmt.Sprintf("%+v", direct), "Proxy")

	proxied := &Result{URL: target, IPs: []string{"10.0.0.1"}, Proxy: "http://proxy:8080"}
	out := fmt.Sprintf("%+v", proxied)
	assert.Contains(t, out, "http://proxy:8080")
	assert.Contains(t, out, ProxyTimingCaveat)
}

func TestSubscribeRejectsSecondSubscription(t *testing.T) {
	// A matcher-less subscription claims every frame, which only works while it is the sole
	// subscription: a second one used to silence both (the dispatcher claims nothing for
	// either) and back frames up until the read pump blocked for good. Registering the second
	// must fail loudly instead, and must leave the first one working.
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	first, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("first"),
	})
	require.NoError(t, err)

	second, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("second"),
	})
	require.ErrorIs(t, err, ErrSubscriptionConflict)
	assert.Nil(t, second)

	// The rejection must not disturb the live subscription.
	select {
	case msg := <-first.Updates():
		require.NoError(t, msg.Err)
		assert.Equal(t, "first", string(msg.Data))
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the first subscription's message")
	}
	select {
	case <-first.Done():
		t.Fatal("first subscription torn down by the rejected registration")
	default:
	}

	// Once the first is finalized the slot is free again.
	first.Cancel()
	<-first.Done()
	third, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("third"),
	})
	require.NoError(t, err)
	third.Cancel()
	<-third.Done()
}

// TestSubscribeRejectsDuplicateID verifies that a caller-supplied ID cannot match a live
// subscription, that an ended subscription's ID can be reused (replacing its archived stats,
// as in earlier v3 releases), and that auto-generated IDs skip any ID a caller already claimed.
func TestSubscribeRejectsDuplicateID(t *testing.T) {
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	// Matchers let two subscriptions be live at once, so the live check is reachable.
	never := func(int, []byte, any) bool { return false }
	live, err := ws.Subscribe(t.Context(), SubscriptionOptions{ID: "feed", matcher: never})
	require.NoError(t, err)
	_, err = ws.Subscribe(t.Context(), SubscriptionOptions{ID: "feed", matcher: never})
	require.ErrorIs(t, err, errDuplicateSubscriptionID, "live ID")

	live.Cancel()
	<-live.Done()
	reused, err := ws.Subscribe(t.Context(), SubscriptionOptions{ID: "feed"})
	require.NoError(t, err, "an ended subscription's ID is reusable")
	reused.Cancel()
	<-reused.Done()

	claimed, err := ws.Subscribe(t.Context(), SubscriptionOptions{ID: subscriptionIDPrefix + "1"})
	require.NoError(t, err)
	claimed.Cancel()
	<-claimed.Done()
	auto, err := ws.Subscribe(t.Context(), SubscriptionOptions{})
	require.NoError(t, err)
	assert.Equal(t, subscriptionIDPrefix+"2", auto.ID)
	auto.Cancel()
	<-auto.Done()

	assert.Len(t, ws.ExtractResult().Subscriptions, 3)
}

func TestSubscriptionCountsOnlyDataFrames(t *testing.T) {
	// Regression: the atomic message/byte counters were bumped for every envelope, including
	// the error envelope a subscription receives when the connection drops. MessageCount then
	// over-reported by one and disagreed with MeanInterArrival, which divides by the locked
	// (data-frames-only) count.
	const frames = 3
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		// CloseRead kills the connection on a data frame, so take the subscribe payload first.
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		ctx := conn.CloseRead(r.Context())
		for i := range frames {
			payload := fmt.Appendf(nil, "f%d", i)
			if err := conn.Write(ctx, websocket.MessageText, payload); err != nil {
				return
			}
		}
		// Abrupt teardown: the subscription gets an error envelope, which must not be counted.
		_ = conn.CloseNow()
	}))
	defer server.Close()

	target, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("subscribe"),
	})
	require.NoError(t, err)

	var data, errs int
	for msg := range sub.Updates() {
		if msg.Err != nil {
			errs++
			continue
		}
		data++
	}
	<-sub.Done()

	require.Positive(t, errs, "expected an error envelope from the abrupt close")
	assert.EqualValues(t, data, sub.MessageCount(),
		"MessageCount must count data frames only, not error envelopes")
}

// TestSubscriptionCountsDroppedFrames verifies that frames dropped on a full Updates buffer
// are counted as Dropped rather than as delivered: with a one-slot buffer and a consumer that
// reads nothing until the burst is over, MessageCount must equal what Updates actually held.
func TestSubscriptionCountsDroppedFrames(t *testing.T) {
	const frames = 50
	target := subscribeOnceServer(t, frames)

	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		Payload: []byte("subscribe"),
		Buffer:  1,
	})
	require.NoError(t, err)
	<-sub.Done()

	var received uint64
	for msg := range sub.Updates() {
		if msg.Err == nil {
			received++
		}
	}

	assert.Equal(t, received, sub.MessageCount(), "MessageCount must count delivered frames")
	assert.Positive(t, sub.Dropped())
	assert.EqualValues(t, frames, sub.MessageCount()+sub.Dropped())

	stats := ws.ExtractResult().Subscriptions[sub.ID]
	assert.Equal(t, received, stats.MessageCount)
	assert.Equal(t, sub.Dropped(), stats.Dropped)
	assert.Equal(t, received*uint64(len("frame")), stats.ByteCount)
}

func TestSubscriptionDecodeErrorDoesNotLeak(t *testing.T) {
	t.Parallel()
	// A decode error on a frame a subscription never matched must not be delivered to it;
	// only the claiming subscription sees a frame (and its decode error).
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	// subA never matches and its decoder always errors.
	subA, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("frame-a"),
		decoder:     func(int, []byte) (any, error) { return nil, errors.New("boom") },
		matcher:     func(int, []byte, any) bool { return false },
	})
	require.NoError(t, err)

	// subB claims only its own echo.
	subB, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("frame-b"),
		matcher:     func(_ int, data []byte, _ any) bool { return string(data) == "frame-b" },
	})
	require.NoError(t, err)

	select {
	case msg := <-subB.Updates():
		require.NoError(t, msg.Err)
		assert.Equal(t, "frame-b", string(msg.Data))
	case <-time.After(2 * time.Second):
		t.Fatal("subB did not receive its frame")
	}

	// subA must not have received the unrelated decode error.
	select {
	case msg := <-subA.Updates():
		t.Fatalf("subA received an unmatched frame: data=%q err=%v", string(msg.Data), msg.Err)
	case <-time.After(200 * time.Millisecond):
	}
	assert.EqualValues(t, 0, subA.MessageCount())

	subA.Cancel()
	subB.Cancel()
	<-subA.Done()
	<-subB.Done()
}

func TestDialContextNilContext(t *testing.T) {
	ws := New()
	defer ws.Close()
	//nolint:staticcheck // passing nil to verify the guard returns an error, not a panic
	err := ws.DialContext(nil, echoServerAddrWs, nil)
	require.Error(t, err)
	assert.EqualError(t, err, "wsstat: nil context")
}

func TestReadMessageDoesNotMaskCloseError(t *testing.T) {
	// Regression: readPump buffers an inbound error then closes, so a read issued after the
	// closed flag flips must drain the buffered close error rather than report plain ErrClosed.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_ = conn.Close(websocket.StatusInternalError, "boom")
	}))
	defer server.Close()
	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), wsURL, http.Header{}))

	// Wait until the read pump has observed the close and finalized; by then the close error
	// is already buffered in readChan and the closed flag is set.
	require.Eventually(t, ws.closed.Load, 2*time.Second, 5*time.Millisecond)

	_, _, err = ws.ReadMessage()
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrClosed), "real close error masked as ErrClosed: %v", err)
	assert.Contains(t, err.Error(), "unexpected close error")
}

func TestSubscribeOnceReturnsFirstMessage(t *testing.T) {
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	msg, err := ws.SubscribeOnce(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("hello-once"),
	})
	require.NoError(t, err)
	assert.Equal(t, "hello-once", string(msg.Data))

	result := ws.ExtractResult()
	require.NotNil(t, result.Subscriptions)
	var found bool
	for _, stats := range result.Subscriptions {
		if stats.MessageCount == 1 {
			found = true
		}
	}
	assert.True(t, found, "expected archived subscription stats with one message")
}

// subscribeOnceServer accepts one connection, waits for the subscription's initial payload,
// sends frames text frames, then closes normally.
func subscribeOnceServer(t *testing.T, frames int) *url.URL {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ctx := context.Background()
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		for range frames {
			if err := conn.Write(ctx, websocket.MessageText, []byte("frame")); err != nil {
				return
			}
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
	require.NoError(t, err)
	return u
}

// TestSubscribeOnceErrorPaths covers the non-happy outcomes of SubscribeOnce: a canceled
// context, a server close before any frame (delivered as the close error), a decoder error,
// and a frame that arrives just before the server closes (which must still be returned).
func TestSubscribeOnceErrorPaths(t *testing.T) {
	decodeErr := errors.New("decode failed")
	tests := []struct {
		name    string
		frames  int
		cancel  bool
		decoder subscriptionDecoder
		check   func(t *testing.T, msg SubscriptionMessage, err error)
	}{
		{
			name: "canceled context", cancel: true,
			check: func(t *testing.T, _ SubscriptionMessage, err error) {
				require.ErrorIs(t, err, context.Canceled)
			},
		},
		{
			name: "server closes first",
			check: func(t *testing.T, _ SubscriptionMessage, err error) {
				require.ErrorContains(t, err, "received close frame")
			},
		},
		{
			name: "decoder error", frames: 1,
			decoder: func(int, []byte) (any, error) { return nil, decodeErr },
			check: func(t *testing.T, _ SubscriptionMessage, err error) {
				require.ErrorIs(t, err, decodeErr)
			},
		},
		{
			name: "frame then close", frames: 1,
			check: func(t *testing.T, msg SubscriptionMessage, err error) {
				require.NoError(t, err)
				assert.Equal(t, "frame", string(msg.Data))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Repeat to exercise the ready-at-once race between Updates and Done.
			for range 10 {
				ws := New()
				u := subscribeOnceServer(t, tc.frames)
				require.NoError(t, ws.DialContext(t.Context(), u, nil))
				ctx, cancel := context.WithCancel(t.Context())
				if tc.cancel {
					cancel()
				}
				msg, err := ws.SubscribeOnce(ctx, SubscriptionOptions{
					MessageType: TextMessage,
					Payload:     []byte("init"),
					decoder:     tc.decoder,
				})
				cancel()
				ws.Close()
				tc.check(t, msg, err)
			}
		})
	}
}

func TestSubscriptionMatcherFallThrough(t *testing.T) {
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("init"),
		matcher: func(int, []byte, any) bool {
			return false
		},
	})
	require.NoError(t, err)
	defer func() {
		sub.Cancel()
		<-sub.Done()
		ws.Close()
	}()

	// Initial echo should remain on the legacy read path.
	_, initial, err := ws.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, "init", string(initial))

	ws.WriteMessage(TextMessage, []byte("ping"))
	_, data, err := ws.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, "ping", string(data))

	select {
	case msg := <-sub.Updates():
		t.Fatalf("subscription unexpectedly claimed message %q", string(msg.Data))
	case <-time.After(100 * time.Millisecond):
		// Expected: no subscription delivery
	}

	assert.EqualValues(t, 0, sub.MessageCount())
}

func TestSubscriptionCancelWithoutTraffic(t *testing.T) {
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{})
	require.NoError(t, err)

	sub.Cancel()
	select {
	case <-sub.Done():
	case <-time.After(time.Second):
		t.Fatal("subscription did not close on cancel")
	}

	ws.Close()
	result := ws.ExtractResult()
	if result.Subscriptions != nil {
		stats, ok := result.Subscriptions[sub.ID]
		if ok {
			assert.EqualValues(t, 0, stats.MessageCount)
		}
	}
}

// TestSubscriptionEndsOnContextCancel verifies that canceling the context passed to Subscribe
// tears the subscription down like Cancel: Done closes and the stats report a nil Error.
func TestSubscriptionEndsOnContextCancel(t *testing.T) {
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	ctx, cancel := context.WithCancel(t.Context())
	sub, err := ws.Subscribe(ctx, SubscriptionOptions{})
	require.NoError(t, err)

	cancel()
	select {
	case <-sub.Done():
	case <-time.After(time.Second):
		t.Fatal("subscription did not end on context cancel")
	}
	stats := ws.ExtractResult().Subscriptions[sub.ID]
	assert.NoError(t, stats.Error)
}

// TestSubscriptionContextEndError pins how the end of the Subscribe ctx is reported: a
// deadline keeps context.DeadlineExceeded, like a dial deadline, while a cancel (of the ctx or
// through Subscription.Cancel) is a clean end with a nil Error.
func TestSubscriptionContextEndError(t *testing.T) {
	tests := []struct {
		name string
		end  func(sub *Subscription, cancel context.CancelFunc)
		want error
	}{
		{
			name: "deadline",
			end:  func(*Subscription, context.CancelFunc) {},
			want: context.DeadlineExceeded,
		},
		{name: "ctx cancel", end: func(_ *Subscription, cancel context.CancelFunc) { cancel() }},
		{name: "sub cancel", end: func(sub *Subscription, _ context.CancelFunc) { sub.Cancel() }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ws := New()
			defer ws.Close()
			require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

			timeout := time.Hour
			if tc.want != nil {
				timeout = 50 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			sub, err := ws.Subscribe(ctx, SubscriptionOptions{})
			require.NoError(t, err)

			tc.end(sub, cancel)
			select {
			case <-sub.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("subscription did not end")
			}
			stats := ws.ExtractResult().Subscriptions[sub.ID]
			if tc.want == nil {
				assert.NoError(t, stats.Error)
				return
			}
			assert.ErrorIs(t, stats.Error, tc.want)
		})
	}
}

// TestSubscriptionDialCancelCauseReportsNilError pins that a cancel of the dial ctx reports nil
// even when its cause is context.DeadlineExceeded: only a deadline (of the dial or Subscribe
// ctx) reports one.
func TestSubscriptionDialCancelCauseReportsNilError(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(ctx, echoServerAddrWs, http.Header{}))
	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{})
	require.NoError(t, err)

	cancel(context.DeadlineExceeded)
	select {
	case <-sub.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("subscription did not end")
	}
	assert.NoError(t, ws.ExtractResult().Subscriptions[sub.ID].Error)
}

// TestSubscriptionInternalTeardownReportsError verifies that only a caller's Close masks the
// subscription Error: when the connection tears itself down (the dial context's deadline, or
// a write that times out against a peer that never reads), the pumps close the WSStat, and
// the error that ended the subscription must still be reported.
func TestSubscriptionInternalTeardownReportsError(t *testing.T) {
	t.Parallel()
	t.Run("dial context deadline", func(t *testing.T) {
		for i := range 20 {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			ws := New()
			require.NoError(t, ws.DialContext(ctx, echoServerAddrWs, http.Header{}))
			sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{})
			require.NoError(t, err)
			<-sub.Done()
			for msg := range sub.Updates() {
				assert.NoError(t, msg.Err, "iteration %d: aborted read delivered", i)
			}
			ws.Close()
			cancel()

			subErr := ws.ExtractResult().Subscriptions[sub.ID].Error
			assert.Equal(t, context.DeadlineExceeded, subErr, "iteration %d", i)
		}
	})

	t.Run("write failure", func(t *testing.T) {
		target := stallingServer(t)
		for i := range 3 {
			ws := New(WithTimeout(200 * time.Millisecond))
			require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
			sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{})
			require.NoError(t, err)

			ws.WriteMessage(BinaryMessage, make([]byte, 32<<20))
			select {
			case <-sub.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("subscription did not end after the write failure")
			}
			var envelopes []error
			for msg := range sub.Updates() {
				envelopes = append(envelopes, msg.Err)
			}
			ws.Close()

			// The write's timeout, not the read pump's follow-on net.ErrClosed or the
			// teardown's cancel, is what ended the subscription.
			subErr := ws.ExtractResult().Subscriptions[sub.ID].Error
			require.ErrorIs(t, subErr, context.DeadlineExceeded, "iteration %d", i)
			assert.ErrorContains(t, subErr, "write", "iteration %d", i)
			assert.Equal(t, []error{subErr}, envelopes, "iteration %d", i)
		}
	})
}

// stallingServer starts a server that accepts WebSocket connections and never reads from them,
// so a large enough client write backs up and times out.
func stallingServer(t *testing.T) *url.URL {
	t.Helper()
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		<-block
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(block) })
	target, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
	require.NoError(t, err)
	return target
}

// TestSubscriptionServerCloseReportsError pins that a server-initiated close keeps its
// close error in the stats: only a caller's Close reports nil.
func TestSubscriptionServerCloseReportsError(t *testing.T) {
	for i := range 20 {
		target := subscribeOnceServer(t, 3)
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
		sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{Payload: []byte("s")})
		require.NoError(t, err)
		<-sub.Done()
		ws.Close()

		stats := ws.ExtractResult().Subscriptions[sub.ID]
		assert.Equal(t, int(websocket.StatusNormalClosure), CloseStatus(stats.Error),
			"iteration %d", i)
	}
}

// TestSubscriptionCloseReportsNilError pins the meaning of a Close-initiated end: like Cancel,
// it reports a nil Error and delivers no error envelope (the peer's close echo is not a
// subscription error). Close used to race three finalizers (the context watcher with nil,
// Close's own loop with context.Canceled, and the read pump with the close-echo CloseError),
// so the reported Error depended on scheduling; the iterations give the race room to show.
func TestSubscriptionCloseReportsNilError(t *testing.T) {
	for i := range 20 {
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

		sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{Payload: []byte("hello")})
		require.NoError(t, err)
		select {
		case msg := <-sub.Updates():
			require.NoError(t, msg.Err)
		case <-time.After(time.Second):
			t.Fatal("no echo delivered")
		}

		if i%2 == 0 {
			ws.Close()
		} else {
			require.NoError(t, ws.CloseWith(4000, "bye"))
		}
		<-sub.Done()
		for msg := range sub.Updates() {
			assert.NoError(t, msg.Err, "iteration %d: close echo delivered", i)
		}

		stats, ok := ws.ExtractResult().Subscriptions[sub.ID]
		require.True(t, ok)
		assert.NoError(t, stats.Error, "iteration %d", i)
	}
}

func TestPingPong(t *testing.T) {
	testStart := time.Now()
	ws := New()
	defer func() {
		ws.Close()
		validateCloseResult(ws, getFunctionName(), t)
	}()

	err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
	assert.NoError(t, err)
	validateDialResult(testStart, ws, echoServerAddrWs, getFunctionName(), t)

	err = ws.PingPong()
	assert.NoError(t, err)

	result := ws.ExtractResult()
	assert.NotNil(t, result)
	assert.Greater(t, result.MessageRTT, time.Duration(0), "Expected valid MessageRTT")
	assert.Equal(t, 1, result.MessageCount, "Expected 1 MessageCount")

	// Call close before defer, since Close calls calculateResult
	ws.Close()

	validateOneHitResult(ws, getFunctionName(), t)
}

func TestReadAfterClose(t *testing.T) {
	ws := New()
	ws.Close()

	_, _, err := ws.ReadMessage()
	require.ErrorIs(t, err, ErrClosed)

	_, err = ws.ReadMessageJSON()
	require.ErrorIs(t, err, ErrClosed)

	err = ws.PingPong()
	require.ErrorIs(t, err, ErrClosed)
}

// TestExtractResultWithoutDial verifies that a phase with an unset start or end stamp reports
// 0: before any dial every duration is 0, and after a failed dial no phase is negative or
// measured from the zero time (which used to surface as a TotalTime of about 56 years).
func TestExtractResultWithoutDial(t *testing.T) {
	durations := func(r *Result) map[string]time.Duration {
		return map[string]time.Duration{
			"DNSLookup":        r.DNSLookup,
			"TCPConnection":    r.TCPConnection,
			"TLSHandshake":     r.TLSHandshake,
			"WSHandshake":      r.WSHandshake,
			"MessageRTT":       r.MessageRTT,
			"DNSLookupDone":    r.DNSLookupDone,
			"TCPConnected":     r.TCPConnected,
			"TLSHandshakeDone": r.TLSHandshakeDone,
			"WSHandshakeDone":  r.WSHandshakeDone,
			"FirstMessage":     r.FirstMessageResponse,
			"TotalTime":        r.TotalTime,
		}
	}

	t.Run("before dial", func(t *testing.T) {
		ws := New()
		defer ws.Close()
		for name, d := range durations(ws.ExtractResult()) {
			assert.Zero(t, d, name)
		}
	})

	refused, err := url.Parse("ws://127.0.0.1:1/echo")
	require.NoError(t, err)
	noUpgrade := nonUpgradingURL(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	for name, target := range map[string]*url.URL{
		"refused":    refused,
		"no upgrade": noUpgrade,
	} {
		t.Run("after failed dial/"+name, func(t *testing.T) {
			ws := New(WithTimeout(time.Second))
			defer ws.Close()
			require.Error(t, ws.DialContext(t.Context(), target, http.Header{}))

			r := ws.ExtractResult()
			for phase, d := range durations(r) {
				assert.GreaterOrEqual(t, d, time.Duration(0), phase)
				assert.Less(t, d, time.Minute, phase)
			}
			assert.Zero(t, r.WSHandshake)
			assert.Zero(t, r.WSHandshakeDone)
		})
	}

	// A retry that fails before DNS must not report the earlier attempt's stamps, which
	// predate the new dial start.
	t.Run("retry that fails earlier", func(t *testing.T) {
		ws := New(WithTimeout(time.Second))
		defer ws.Close()
		require.Error(t, ws.DialContext(t.Context(), noUpgrade, http.Header{}))
		require.NotZero(t, ws.ExtractResult().TCPConnected, "first attempt reached TCP")

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		require.Error(t, ws.DialContext(canceled, noUpgrade, http.Header{}))

		r := ws.ExtractResult()
		for phase, d := range durations(r) {
			if phase == "TotalTime" { // runs from the new dial start
				continue
			}
			assert.Zero(t, d, phase)
		}
		assert.Empty(t, r.IPs)
	})
}

// TestOperationsBeforeDial verifies the not-established sentinel on a fresh, undialed instance.
func TestOperationsBeforeDial(t *testing.T) {
	ws := New()
	defer ws.Close()

	_, _, err := ws.ReadMessage()
	require.ErrorIs(t, err, ErrConnectionNotEstablished)

	_, err = ws.ReadMessageJSON()
	require.ErrorIs(t, err, ErrConnectionNotEstablished)

	err = ws.PingPong()
	require.ErrorIs(t, err, ErrConnectionNotEstablished)
}

// TestHostHeaderOverride verifies that a Host header supplied via dial headers reaches the
// wire. net/http drops a Host key from the header map, so wsstat must route it through
// DialOptions.Host; the recorded RequestHeaders must reflect the value actually sent.
func TestHostHeaderOverride(t *testing.T) {
	const override = "override.example.com"
	gotHost := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost <- r.Host
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_ = conn.CloseNow()
	}))
	defer server.Close()

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	ws := New()
	require.NoError(t, ws.DialContext(t.Context(), wsURL,
		http.Header{"Host": {override}}))
	defer ws.Close()

	select {
	case host := <-gotHost:
		assert.Equal(t, override, host, "server should observe the overridden Host header")
	case <-time.After(5 * time.Second):
		t.Fatal("server did not observe the handshake")
	}
	assert.Equal(t, override, ws.ExtractResult().RequestHeaders.Get("Host"))
}

// TestCloseHandshakeStatus verifies that Close performs the RFC 6455 two-way closing
// handshake: the server must observe a clean StatusNormalClosure (1000), not an abrupt
// 1006. Regression test for the ungraceful-close defect fixed by the coder migration.
func TestCloseHandshakeStatus(t *testing.T) {
	closeStatus := make(chan websocket.StatusCode, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(-1)
		ctx := r.Context()
		for {
			mt, msg, err := conn.Read(ctx)
			if err != nil {
				closeStatus <- websocket.CloseStatus(err)
				return
			}
			if err := conn.Write(ctx, mt, msg); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	ws := New()
	require.NoError(t, ws.DialContext(t.Context(), wsURL, http.Header{}))
	ws.WriteMessage(TextMessage, []byte("hello"))
	_, _, err = ws.ReadMessage()
	require.NoError(t, err)
	ws.Close()

	select {
	case status := <-closeStatus:
		assert.Equal(t, websocket.StatusNormalClosure, status,
			"server should observe a clean 1000 close, not 1006")
	case <-time.After(5 * time.Second):
		t.Fatal("server did not observe a close status")
	}
}

// TestCloseGraceBound verifies that Close does not stall on a write-only / non-echoing
// peer. coder's Conn.Close waits up to a hard-coded 5s for the peer's Close echo; wsstat
// bounds that wait to closeGrace and forces the socket shut, so teardown stays prompt.
func TestCloseGraceBound(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		// Write-only / non-echoing: pump frames, never read. The client's Close frame is
		// never processed and never echoed, so the close handshake cannot complete. Exits
		// when a write fails (client gone).
		ctx := context.Background()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			if err := conn.Write(ctx, websocket.MessageText, []byte("tick")); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	grace := 500 * time.Millisecond
	ws := New(WithCloseGrace(grace))
	require.NoError(t, ws.DialContext(t.Context(), wsURL, http.Header{}))

	start := time.Now()
	done := make(chan struct{})
	go func() {
		ws.Close()
		close(done)
	}()

	select {
	case <-done:
		assert.Less(t, time.Since(start), 3*time.Second,
			"Close should bound the handshake to ~closeGrace, not coder's 5s")
	case <-time.After(5 * time.Second):
		t.Fatal("Close stalled past the grace bound")
	}
}

func TestResultFormat(t *testing.T) {
	ws := New()
	defer ws.Close()

	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
	ws.WriteMessage(TextMessage, []byte("test"))
	_, _, err := ws.ReadMessage()
	require.NoError(t, err)
	ws.Close()

	result := ws.ExtractResult()

	t.Run("compact format with %s", func(t *testing.T) {
		output := fmt.Sprintf("%s", result)
		assert.Contains(t, output, "DNSLookup:")
		assert.Contains(t, output, "TCPConnection:")
		assert.Contains(t, output, "WSHandshake:")
		assert.Contains(t, output, "MessageRTT:")
		assert.Contains(t, output, "TotalTime:")
		assert.Contains(t, output, "ms")
		// Should be comma-separated
		assert.Contains(t, output, ", ")
	})

	t.Run("compact format with %v", func(t *testing.T) {
		output := fmt.Sprintf("%v", result)
		assert.Contains(t, output, "DNSLookup:")
		assert.Contains(t, output, "ms")
	})

	t.Run("verbose format with %+v", func(t *testing.T) {
		output := fmt.Sprintf("%+v", result)
		// URL section
		assert.Contains(t, output, "URL")
		assert.Contains(t, output, "Scheme:")
		assert.Contains(t, output, "Host:")
		assert.Contains(t, output, "Port:")
		// IP section
		assert.Contains(t, output, "IP")
		// Headers section
		assert.Contains(t, output, "Request headers")
		assert.Contains(t, output, "Response headers")
		// Durations section
		assert.Contains(t, output, "DNS lookup:")
		assert.Contains(t, output, "TCP connection:")
		assert.Contains(t, output, "WS handshake:")
		assert.Contains(t, output, "Total:")
		// Should be multi-line
		lines := strings.Split(output, "\n")
		assert.Greater(t, len(lines), 10, "verbose format should have multiple lines")
	})

	t.Run("hostPort helper", func(t *testing.T) {
		wsURL, _ := url.Parse("ws://example.com/path")
		host, port := hostPort(wsURL)
		assert.Equal(t, "example.com", host)
		assert.Equal(t, "80", port)

		wssURL, _ := url.Parse("wss://example.com:9000/path")
		host, port = hostPort(wssURL)
		assert.Equal(t, "example.com", host)
		assert.Equal(t, "9000", port)
	})
}

func TestResultFormatWithZeroValues(t *testing.T) {
	ws := New()
	defer ws.Close()

	// Dial but close immediately
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
	ws.Close()
	result := ws.ExtractResult()

	// After close, TotalTime should be set
	t.Run("has valid TotalTime after close", func(t *testing.T) {
		output := fmt.Sprintf("%s", result)
		assert.Greater(t, result.TotalTime, time.Duration(0))
		assert.NotContains(t, output, "TotalTime: - ms")
	})
}

func TestSubscriptionByteCount(t *testing.T) {
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("byte-count-test"),
	})
	require.NoError(t, err)

	select {
	case msg := <-sub.Updates():
		assert.Equal(t, "byte-count-test", string(msg.Data))
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subscription message")
	}

	require.Eventually(t, func() bool {
		return sub.ByteCount() >= uint64(len("byte-count-test"))
	}, time.Second, 10*time.Millisecond)

	assert.EqualValues(t, len("byte-count-test"), sub.ByteCount())

	sub.Cancel()
	<-sub.Done()
}

func TestSubscriptionUnsubscribe(t *testing.T) {
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))

	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{
		MessageType: TextMessage,
		Payload:     []byte("unsubscribe-test"),
	})
	require.NoError(t, err)

	// Consume the echo
	select {
	case <-sub.Updates():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out")
	}

	// Test Unsubscribe (alias for Cancel)
	sub.Unsubscribe()

	select {
	case <-sub.Done():
	case <-time.After(time.Second):
		t.Fatal("subscription did not close after unsubscribe")
	}
}

// Helpers

// getFunctionName returns the name of the calling function.
func getFunctionName() string {
	pc, _, _, _ := runtime.Caller(1)
	return strings.TrimPrefix(runtime.FuncForPC(pc).Name(), "main.")
}

// echoHandler echoes back any received message. It backs the shared httptest echo server
// and accepts a WebSocket upgrade on any path (tests dial /echo by convention).
func echoHandler(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		log.Print("accept:", err)
		return
	}
	defer func() {
		_ = conn.CloseNow()
	}()
	conn.SetReadLimit(-1)
	ctx := r.Context()
	for {
		mt, message, err := conn.Read(ctx)
		if err != nil {
			// Only print error if it's not a normal/expected closure
			status := websocket.CloseStatus(err)
			if status != websocket.StatusNormalClosure && status != websocket.StatusGoingAway {
				log.Println("read:", err)
			}
			break
		}
		if err := conn.Write(ctx, mt, message); err != nil {
			log.Println("write:", err)
			break
		}
	}
}

// Validation of WSStat results after Dial has been called
func validateDialResult(testStart time.Time, ws *WSStat, u *url.URL, msg string, t *testing.T) {
	assert.Greater(t,
		ws.timings.dnsLookupDone.Sub(testStart),
		time.Duration(0),
		"Invalid DNSLookupDone time in %s", msg)
	assert.Greater(t,
		ws.timings.tcpConnected.Sub(ws.timings.dnsLookupDone),
		time.Duration(0),
		"Invalid TCPConnected time in %s", msg)

	if strings.Contains(u.String(), "wss://") {
		assert.Greater(t,
			ws.timings.tlsHandshakeDone.Sub(ws.timings.dnsLookupDone),
			time.Duration(0),
			"Invalid TLSHandshakeDone time in %s", msg)
	}

	assert.Greater(t,
		ws.timings.wsHandshakeDone.Sub(ws.timings.tcpConnected),
		time.Duration(0),
		"Invalid WSHandshakeDone time in %s", msg)
}

// validateOneHitResult validates Result after both write and read have been called
func validateOneHitResult(ws *WSStat, msg string, t *testing.T) {
	assert.Greater(t, ws.result.MessageRTT, time.Duration(0), "Invalid MessageRTT time in %s", msg)
	assert.Greater(t, ws.result.FirstMessageResponse, time.Duration(0),
		"Invalid FirstMessageResponse time in %s", msg)
}

// validateCloseResult validates Results after Close has been called
func validateCloseResult(ws *WSStat, msg string, t *testing.T) {
	assert.Greater(t, ws.result.TotalTime, time.Duration(0), "Invalid TotalTime time in %s", msg)
}

// TestRaceConditionOnClose tests that closing while messages are being sent/received
// doesn't cause a race condition or panic when accessing ws.conn
func TestRaceConditionOnClose(t *testing.T) {
	// Run this test multiple times to increase chances of hitting the race
	for i := range 50 {
		t.Run(fmt.Sprintf("iteration_%d", i), func(t *testing.T) {
			ws := New(WithTimeout(1 * time.Second))

			err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
			require.NoError(t, err)

			// Send multiple messages concurrently to fill the write buffer. The start
			// barrier releases the sender together with Close, so the close lands while
			// messages are still being sent: the window where writePump used to access
			// ws.conn after it had been set to nil.
			start := make(chan struct{})
			done := make(chan bool)
			go func() {
				<-start
				for j := range 10 {
					ws.WriteMessage(TextMessage, fmt.Appendf(nil, "test message %d", j))
				}
				close(done)
			}()

			close(start)
			ws.Close()

			// Wait for the sender goroutine to finish
			<-done

			// If we get here without a panic, the fix is working
		})
	}
}

// TestRaceConditionWithSubscription tests race condition with subscriptions active
func TestRaceConditionWithSubscription(t *testing.T) {
	for i := range 20 {
		t.Run(fmt.Sprintf("iteration_%d", i), func(t *testing.T) {
			ws := New(WithTimeout(1 * time.Second))

			err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
			require.NoError(t, err)

			// Create a subscription
			ctx := t.Context()

			sub, err := ws.Subscribe(ctx, SubscriptionOptions{
				MessageType: TextMessage,
				Buffer:      10,
			})
			require.NoError(t, err)

			// Send messages rapidly and read from the subscription; the start barrier
			// releases both together with Close, so the close lands mid-traffic.
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				<-start
				for j := range 5 {
					ws.WriteMessage(TextMessage, fmt.Appendf(nil, "sub message %d", j))
				}
			})
			wg.Go(func() {
				<-start
				for range 3 {
					select {
					case <-sub.Updates():
						// Message received
					case <-time.After(time.Millisecond * 10):
						return
					}
				}
			})

			// Close while subscription is active
			close(start)
			ws.Close()
			wg.Wait()
		})
	}
}

// TestConcurrentWritesAndClose tests multiple goroutines writing while closing
func TestConcurrentWritesAndClose(t *testing.T) {
	for i := range 30 {
		t.Run(fmt.Sprintf("iteration_%d", i), func(t *testing.T) {
			ws := New(WithTimeout(1 * time.Second))

			err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
			require.NoError(t, err)

			// Multiple writers, released together with Close by the start barrier
			start := make(chan struct{})
			var wg sync.WaitGroup
			for j := range 3 {
				wg.Go(func() {
					<-start
					for k := range 5 {
						ws.WriteMessage(TextMessage, fmt.Appendf(nil, "writer %d msg %d", j, k))
					}
				})
			}

			close(start)
			ws.Close()
			wg.Wait()
		})
	}
}

// hammerExtractResult calls ExtractResult in a tight loop until stop is closed.
func hammerExtractResult(ws *WSStat, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
			_ = ws.ExtractResult().TotalTime
		}
	}
}

// TestRaceExtractResultDuringClose exercises the ws.result race: ExtractResult calculates
// and copies Result while Close finalizes it concurrently. The pre-existing suite never
// raced these two paths, which is why the data race on ws.result stayed latent. Must pass
// under -race.
func TestRaceExtractResultDuringClose(t *testing.T) {
	for i := range 30 {
		t.Run(fmt.Sprintf("iteration_%d", i), func(t *testing.T) {
			ws := New(WithTimeout(1 * time.Second))
			err := ws.DialContext(t.Context(), echoServerAddrWs, http.Header{})
			require.NoError(t, err)

			var wg sync.WaitGroup
			// The start barrier releases the writer and extractors together with Close.
			start := make(chan struct{})

			// Writer to populate timings concurrently with the extractors.
			wg.Go(func() {
				<-start
				for j := range 10 {
					ws.WriteMessage(TextMessage, fmt.Appendf(nil, "msg %d", j))
				}
			})

			// Extractors hammer ExtractResult so a calculate/copy overlaps Close's finalize.
			stop := make(chan struct{})
			for range 3 {
				wg.Go(func() {
					<-start
					hammerExtractResult(ws, stop)
				})
			}

			close(start)
			ws.Close()
			close(stop)
			wg.Wait()

			final := ws.ExtractResult()
			assert.Greater(t, final.TotalTime, time.Duration(0))
		})
	}
}

// TestWithSubprotocols verifies that an offered subprotocol is negotiated and surfaced in
// Result.Subprotocol.
func TestWithSubprotocols(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
			Subprotocols:       []string{"chat.v1"},
		})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx := r.Context()
		for {
			mt, msg, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if err := conn.Write(ctx, mt, msg); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	ws := New(WithSubprotocols([]string{"chat.v1"}))
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), wsURL, http.Header{}))

	result := ws.ExtractResult()
	assert.Equal(t, "chat.v1", result.Subprotocol)
}

// TestWithCompression verifies that enabling compression negotiates permessage-deflate and that
// the negotiated extension is surfaced in Result.Compression.
func TestWithCompression(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true,
			CompressionMode:    websocket.CompressionContextTakeover,
		})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx := r.Context()
		for {
			mt, msg, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if err := conn.Write(ctx, mt, msg); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	ws := New(WithCompression(true))
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), wsURL, http.Header{}))

	result := ws.ExtractResult()
	assert.Contains(t, result.Compression, "permessage-deflate")
}

func TestWithReadLimit(t *testing.T) {
	message := []byte("this message comfortably exceeds the tiny read limit")

	t.Run("message above limit errors", func(t *testing.T) {
		ws := New(WithReadLimit(8))
		defer ws.Close()
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		ws.WriteMessage(TextMessage, message)
		_, _, err := ws.ReadMessage()
		require.Error(t, err)
	})

	t.Run("negative limit disables the cap", func(t *testing.T) {
		ws := New(WithReadLimit(-1))
		defer ws.Close()
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		ws.WriteMessage(TextMessage, message)
		_, got, err := ws.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, message, got)
	})
}

func TestWithResolves(t *testing.T) {
	t.Run("basic resolve override", func(t *testing.T) {
		// Create WSStat with resolve override pointing to localhost
		resolves := map[string]string{
			echoHostPort("example.com"): "127.0.0.1",
		}
		ws := New(WithResolves(resolves))
		defer ws.Close()

		// Dial using the overridden hostname
		targetURL, err := url.Parse(echoHostURL("example.com"))
		require.NoError(t, err)

		err = ws.DialContext(t.Context(), targetURL, nil)
		require.NoError(t, err)

		// Verify connection succeeded (proves override worked)
		err = ws.PingPong()
		assert.NoError(t, err)

		result := ws.ExtractResult()
		assert.Equal(t, targetURL, result.URL)
		// result.IPs holds the actually-connected address, which is the override.
		assert.Equal(t, []string{"127.0.0.1"}, result.IPs)
	})

	t.Run("multiple hosts", func(t *testing.T) {
		// Multiple overrides for different hosts
		resolves := map[string]string{
			echoHostPort("example.com"): "127.0.0.1",
			echoHostPort("other.com"):   "127.0.0.1",
		}
		ws := New(WithResolves(resolves))
		defer ws.Close()

		// Use the first override
		targetURL, err := url.Parse(echoHostURL("example.com"))
		require.NoError(t, err)

		err = ws.DialContext(t.Context(), targetURL, nil)
		require.NoError(t, err)

		err = ws.PingPong()
		assert.NoError(t, err)
	})

	t.Run("multiple ports same host", func(t *testing.T) {
		// Override for specific port
		resolves := map[string]string{
			echoHostPort("example.com"): "127.0.0.1",
		}
		ws := New(WithResolves(resolves))
		defer ws.Close()

		// Connect using the override host (should use override)
		targetURL, err := url.Parse(echoHostURL("example.com"))
		require.NoError(t, err)

		err = ws.DialContext(t.Context(), targetURL, nil)
		require.NoError(t, err)

		err = ws.PingPong()
		assert.NoError(t, err)
	})

	t.Run("fallback to DNS when no override", func(t *testing.T) {
		// Override for different host
		resolves := map[string]string{
			echoHostPort("other.com"): "192.168.1.1",
		}
		ws := New(WithResolves(resolves))
		defer ws.Close()

		// Connect to localhost (no override, should use DNS)
		err := ws.DialContext(t.Context(), echoServerAddrWs, nil)
		require.NoError(t, err)

		err = ws.PingPong()
		assert.NoError(t, err)
	})

	t.Run("case insensitive hostname", func(t *testing.T) {
		// Override with lowercase
		resolves := map[string]string{
			echoHostPort("example.com"): "127.0.0.1",
		}
		ws := New(WithResolves(resolves))
		defer ws.Close()

		// Dial with uppercase (should match due to case-insensitive comparison)
		targetURL, err := url.Parse(echoHostURL("EXAMPLE.COM"))
		require.NoError(t, err)

		err = ws.DialContext(t.Context(), targetURL, nil)
		require.NoError(t, err)

		err = ws.PingPong()
		assert.NoError(t, err)
	})

	t.Run("IPv6 address override", func(t *testing.T) {
		// Override with IPv6 loopback
		resolves := map[string]string{
			echoHostPort("example.com"): "::1",
		}
		ws := New(WithResolves(resolves))
		defer ws.Close()

		// Note: This test might fail if IPv6 is not available
		// but that's acceptable for testing the override mechanism
		targetURL, err := url.Parse(echoHostURL("example.com"))
		require.NoError(t, err)

		err = ws.DialContext(t.Context(), targetURL, nil)
		// We don't require.NoError here because IPv6 might not be available
		// The important thing is that the override was attempted
		if err == nil {
			ws.Close()
		}
	})

	t.Run("timing measurements with override", func(t *testing.T) {
		resolves := map[string]string{
			echoHostPort("example.com"): "127.0.0.1",
		}
		ws := New(WithResolves(resolves))
		defer ws.Close()

		targetURL, err := url.Parse(echoHostURL("example.com"))
		require.NoError(t, err)

		err = ws.DialContext(t.Context(), targetURL, nil)
		require.NoError(t, err)

		err = ws.PingPong()
		require.NoError(t, err)

		result := ws.ExtractResult()

		// Verify timing measurements are still accurate
		assert.Greater(t, result.DNSLookup, time.Duration(0))
		assert.Greater(t, result.TCPConnection, time.Duration(0))
		assert.Greater(t, result.WSHandshake, time.Duration(0))
		assert.Greater(t, result.MessageRTT, time.Duration(0))
	})

	t.Run("nil resolves map", func(t *testing.T) {
		// Should work normally with nil map
		ws := New(WithResolves(nil))
		defer ws.Close()

		err := ws.DialContext(t.Context(), echoServerAddrWs, nil)
		require.NoError(t, err)

		err = ws.PingPong()
		assert.NoError(t, err)
	})

	t.Run("empty resolves map", func(t *testing.T) {
		// Should work normally with empty map
		ws := New(WithResolves(map[string]string{}))
		defer ws.Close()

		err := ws.DialContext(t.Context(), echoServerAddrWs, nil)
		require.NoError(t, err)

		err = ws.PingPong()
		assert.NoError(t, err)
	})
}

// selfSignedCert generates an ECDSA P-256 self-signed certificate with known fields,
// so TLS tests can assert exact CertificateDetails values.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "wsstat-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// stubDial replaces dialContext for the test: dials to TEST-NET-1 (192.0.2.0/24) hang until
// their context ends, and any other address connects at once over an in-memory pipe. It
// returns the addresses dialed, in order.
func stubDial(t *testing.T) *[]string {
	t.Helper()
	orig := dialContext
	var peers []net.Conn
	var dialed []string
	t.Cleanup(func() {
		dialContext = orig
		for _, p := range peers {
			_ = p.Close()
		}
	})
	dialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		if strings.HasPrefix(addr, "192.0.2.") {
			<-ctx.Done()
			return nil, fmt.Errorf("dial %s: %w", addr, ctx.Err())
		}
		c, peer := net.Pipe()
		peers = append(peers, peer)
		return c, nil
	}
	return &dialed
}

// TestDialWithAddressesSplitsTimeout dials a host whose first addresses never answer. The
// dial budget, counted from the start of the request, is split across the attempts, so a
// later, reachable address is still tried within the overall timeout, and TCPConnection
// times only the attempt that connected.
func TestDialWithAddressesSplitsTimeout(t *testing.T) {
	const good = "127.0.0.1"
	tests := []struct {
		name    string
		addrs   []string
		timeout time.Duration
		spent   time.Duration // time since the request started, before the dial
		wantErr string        // substring of the expected error; "" for success
		// wantElapsed is when the dial returns; on success, also when the attempt that
		// connected started (its connect is instant).
		wantElapsed  time.Duration
		wantAttempts int
	}{
		{
			name:        "second address reached",
			addrs:       []string{"192.0.2.1", good},
			timeout:     10 * time.Second,
			wantElapsed: 5 * time.Second, wantAttempts: 2,
		},
		{
			name:        "third address reached",
			addrs:       []string{"192.0.2.1", "192.0.2.2", good},
			timeout:     9 * time.Second,
			wantElapsed: 6 * time.Second, wantAttempts: 3,
		},
		{
			name:        "short share raised to floor",
			addrs:       []string{"192.0.2.1", good},
			timeout:     3 * time.Second,
			wantElapsed: 2 * time.Second, wantAttempts: 2,
		},
		{
			name:        "single address gets the whole budget",
			addrs:       []string{"192.0.2.1"},
			timeout:     4 * time.Second,
			wantErr:     "192.0.2.1",
			wantElapsed: 4 * time.Second, wantAttempts: 1,
		},
		{
			name:        "all unreachable",
			addrs:       []string{"192.0.2.1", "192.0.2.2"},
			timeout:     4 * time.Second,
			wantErr:     "192.0.2.2",
			wantElapsed: 4 * time.Second, wantAttempts: 2,
		},
		{
			// Shares of 2s (the floor) and 1s use up the budget; the third address is
			// never dialed and the second attempt's error is returned.
			name:        "spent budget skips the rest",
			addrs:       []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"},
			timeout:     3 * time.Second,
			wantErr:     "192.0.2.2",
			wantElapsed: 3 * time.Second, wantAttempts: 2,
		},
		{
			name:        "budget counts from request start",
			addrs:       []string{"192.0.2.1", good},
			timeout:     10 * time.Second,
			spent:       3 * time.Second,
			wantElapsed: 3500 * time.Millisecond, wantAttempts: 2,
		},
		{
			name:        "budget spent before dialing",
			addrs:       []string{good},
			timeout:     4 * time.Second,
			spent:       5 * time.Second,
			wantErr:     "dial tcp",
			wantElapsed: 0, wantAttempts: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dialed := stubDial(t)
				begin := time.Now()
				timings := &wsTimings{dialStart: begin.Add(-tc.spent)}
				result := &Result{}
				target := dialTarget{host: "example.test", port: "80", addrs: tc.addrs}
				conn, err := dialWithAddresses(
					t.Context(), "tcp", target, tc.timeout, timings, result, nil, nil)
				elapsed := time.Since(begin)
				assert.Equal(t, tc.wantElapsed, elapsed)
				assert.Len(t, *dialed, tc.wantAttempts)
				if tc.wantErr != "" {
					require.Error(t, err)
					assert.ErrorIs(t, err, context.DeadlineExceeded)
					assert.Contains(t, err.Error(), tc.wantErr)
					return
				}
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				assert.Equal(t, []string{good}, result.IPs)
				assert.Equal(t, tc.wantElapsed, timings.tcpStart.Sub(begin))
				assert.Equal(t, timings.tcpStart, timings.tcpConnected,
					"TCPConnection must exclude the failed attempts")
			})
		})
	}
}

// newTLSEchoServer starts an HTTPS echo server using the in-test self-signed cert.
// Because TLS.Certificates is non-empty, StartTLS keeps our cert instead of the
// httptest default, so the test can assert known certificate fields.
func newTLSEchoServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(echoHandler))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{selfSignedCert(t)}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// TestDialTLSServerName pins the SNI the dial sends: a caller-set ServerName is kept, an
// empty one defaults to the URL's hostname (not the IP a --resolve override dials), and the
// caller's *tls.Config is never mutated.
func TestDialTLSServerName(t *testing.T) {
	tests := []struct {
		name       string
		serverName string // set on the caller's tls.Config
		host       string // URL hostname; resolved to 127.0.0.1 unless it is an IP
		want       string // SNI the server sees
	}{
		{name: "custom server name is kept", serverName: "custom.test", host: "127.0.0.1",
			want: "custom.test"},
		{name: "resolve override keeps the hostname", host: "sni.test", want: "sni.test"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sni := make(chan string, 1)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(echoHandler))
			srv.TLS = &tls.Config{
				Certificates: []tls.Certificate{selfSignedCert(t)},
				GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
					select {
					case sni <- hello.ServerName:
					default:
					}
					return nil, nil
				},
			}
			srv.StartTLS()
			t.Cleanup(srv.Close)
			_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
			require.NoError(t, err)

			cfg := &tls.Config{InsecureSkipVerify: true, ServerName: tc.serverName}
			opts := []Option{WithTLSConfig(cfg)}
			if net.ParseIP(tc.host) == nil {
				opts = append(opts, WithResolves(map[string]string{
					net.JoinHostPort(tc.host, port): "127.0.0.1",
				}))
			}
			u := &url.URL{Scheme: "wss", Host: net.JoinHostPort(tc.host, port), Path: "/echo"}
			ws := New(opts...)
			require.NoError(t, ws.DialContext(t.Context(), u, http.Header{}))
			defer ws.Close()

			assert.Equal(t, tc.want, <-sni)
			assert.Equal(t, tc.serverName, cfg.ServerName, "caller's tls.Config mutated")
		})
	}
}

// TestDialTLS exercises the wss:// dial path: the TLS handshake instrumentation,
// CertificateDetails parsing, and the text TLS Format section.
func TestDialTLS(t *testing.T) {
	srv := newTLSEchoServer(t)
	u := &url.URL{
		Scheme: "wss",
		Host:   strings.TrimPrefix(srv.URL, "https://"),
		Path:   "/echo",
	}

	ws := New(WithTLSConfig(&tls.Config{InsecureSkipVerify: true}))
	require.NoError(t, ws.DialContext(t.Context(), u, http.Header{}))
	defer ws.Close()

	res := ws.ExtractResult()

	// Handshake state populated and phase timings ordered.
	require.NotNil(t, res.TLSState)
	assert.True(t, res.TLSState.HandshakeComplete)
	assert.NotZero(t, res.TLSState.CurveID, "key exchange group negotiated")
	assert.False(t, res.TLSState.HelloRetryRequest)
	assert.Greater(t, res.TLSHandshake, time.Duration(0))
	// TLSHandshakeDone is measured from dialStart, so it spans the handshake duration.
	assert.GreaterOrEqual(t, res.TLSHandshakeDone, res.TLSHandshake)

	// CertificateDetails parses the presented leaf certificate.
	certs := res.CertificateDetails()
	require.Len(t, certs, 1)
	assert.Equal(t, "wsstat-test", certs[0].CommonName)
	assert.Contains(t, certs[0].DNSNames, "localhost")
	assert.True(t, certs[0].NotAfter.After(time.Now()))

	// Verbose text output renders the TLS section.
	out := fmt.Sprintf("%+v", res)
	assert.Contains(t, out, "TLS handshake details")
	assert.Contains(t, out, "Key Exchange: "+res.TLSState.CurveID.String())
	assert.Contains(t, out, "HelloRetryRequest: false")
	assert.Contains(t, out, "wsstat-test")
}

// TestDocumentedDefaultHeadersDrift guards documentedDefaultHeaders against drift in the
// underlying library: it captures the headers coder/websocket actually sends on the handshake
// and fails if the assumed constant values (notably Sec-WebSocket-Version) no longer match, so
// the -vv / %+v "library defaults" map cannot silently go stale across a transport upgrade.
func TestDocumentedDefaultHeadersDrift(t *testing.T) {
	gotHeaders := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders <- r.Header.Clone()
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		_ = conn.CloseNow()
	}))
	defer srv.Close()

	target := &url.URL{Scheme: "ws", Host: srv.Listener.Addr().String(), Path: "/echo"}
	ws := New()
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	defer ws.Close()

	var sent http.Header
	select {
	case sent = <-gotHeaders:
	case <-time.After(2 * time.Second):
		t.Fatal("handshake headers were not captured")
	}

	for key, want := range documentedDefaultHeaders {
		if key == "Sec-WebSocket-Key" {
			// Nonce: dynamically generated per request, so only assert presence.
			assert.NotEmpty(t, sent.Get(key), "handshake missing %s", key)
			continue
		}
		assert.Equalf(t, want, sent.Values(key),
			"documentedDefaultHeaders[%q] no longer matches what coder/websocket sends; "+
				"update the map (and any -vv/%%+v docs that rely on it)", key)
	}
}

// TestWithValidateUTF8 verifies that opt-in UTF-8 validation counts invalid inbound text frames
// in Result.InvalidUTF8Frames, and that the default leaves it at zero.
func TestWithValidateUTF8(t *testing.T) {
	invalid := []byte{0xff, 0xfe, 0xfd}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if err := conn.Write(r.Context(), websocket.MessageText, invalid); err != nil {
			return
		}
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	target := &url.URL{Scheme: "ws", Host: srv.Listener.Addr().String(), Path: "/echo"}

	t.Run("counts invalid frames when enabled", func(t *testing.T) {
		ws := New(WithValidateUTF8(true))
		require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
		mt, p, err := ws.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, TextMessage, mt)
		assert.Equal(t, invalid, p)
		ws.Close()
		assert.Equal(t, 1, ws.ExtractResult().InvalidUTF8Frames)
	})

	t.Run("ignores invalid frames when disabled", func(t *testing.T) {
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
		_, _, err := ws.ReadMessage()
		require.NoError(t, err)
		ws.Close()
		assert.Equal(t, 0, ws.ExtractResult().InvalidUTF8Frames)
	})
}

// TestSubscriptionCancelReportsNilError pins that Cancel reports a nil Error even while frames
// keep arriving: the read pump can see the canceled context before the watcher does, and it
// used to finalize with context.Canceled. The server pumps frames without pause so the race
// gets room on every iteration.
func TestSubscriptionCancelReportsNilError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		// Start pumping only after the subscribe frame: frames that arrive before the
		// subscription exists queue for ReadMessage and would back up the read pump.
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		ctx := conn.CloseRead(r.Context())
		for {
			if err := conn.Write(ctx, websocket.MessageText, []byte("frame")); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	target, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
	require.NoError(t, err)

	for i := range 200 {
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
		sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{Payload: []byte("sub")})
		require.NoError(t, err)
		select {
		case <-sub.Updates():
		case <-time.After(time.Second):
			t.Fatal("no frame delivered")
		}
		sub.Cancel()
		<-sub.Done()
		stats := ws.ExtractResult().Subscriptions[sub.ID]
		ws.Close()
		assert.NoError(t, stats.Error, "iteration %d", i)
	}
}

// TestSubscriptionDialCancelReportsNilError pins that canceling the dial context (the CLI's
// SIGINT path) ends a live subscription like Cancel: a nil Error and no error envelope. The
// read pump's aborted read used to be delivered as a subscription error and kept as Error on
// about half the runs; the iterations give that race room to show.
func TestSubscriptionDialCancelReportsNilError(t *testing.T) {
	for i := range 40 {
		ctx, cancel := context.WithCancel(t.Context())
		ws := New()
		require.NoError(t, ws.DialContext(ctx, echoServerAddrWs, http.Header{}))
		sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{})
		require.NoError(t, err)

		cancel()
		<-sub.Done()
		for msg := range sub.Updates() {
			assert.NoError(t, msg.Err, "iteration %d: error envelope delivered", i)
		}
		ws.Close()
		assert.NoError(t, ws.ExtractResult().Subscriptions[sub.ID].Error, "iteration %d", i)
	}
}

// TestWritesReturnAfterPeerCloseWithFullReadBuffer pins that a peer close does not wedge a
// writer that never reads: with the read buffer full the read pump cannot hand off its close
// error, and the write pump, failing on the closed connection, must still tear down so later
// writes return instead of blocking on a pump-less write channel.
func TestWritesReturnAfterPeerCloseWithFullReadBuffer(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte("hello"))
		time.Sleep(100 * time.Millisecond)
		_ = conn.Close(websocket.StatusGoingAway, "bye")
	}))
	t.Cleanup(srv.Close)
	target, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
	require.NoError(t, err)

	ws := New(WithBufferSize(1), WithTimeout(2*time.Second))
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	t.Cleanup(ws.Close)
	time.Sleep(500 * time.Millisecond) // frame fills readChan; the close error is stuck behind it

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			ws.WriteMessage(TextMessage, []byte("x"))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("WriteMessage blocked after the peer closed")
	}
}
