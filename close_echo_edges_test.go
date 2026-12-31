package wsstat

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCloseEchoNotFabricatedAfterProtocolError pins readFrame's flag for a read that fails on a
// malformed peer frame. coder answers it from inside Read with a protocol-error close (1002); if
// that write stalls, coder's own 5s write timeout kills the conn and masks the failure, the read
// returns the protocol error, and the closing handshake then runs on the dead conn. In "stalled"
// the client's socket dies on that write, standing in for the timeout's kill, and the peer never
// echoes, so any status but -1 is fabricated. In "echoed" the close goes out and the peer echoes
// it, which must still be recorded.
func TestCloseEchoNotFabricatedAfterProtocolError(t *testing.T) {
	tests := []struct {
		name  string
		stall bool
		want  int
	}{
		{name: "stalled", stall: true, want: -1},
		{name: "echoed", want: 1002},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			send := make(chan struct{})
			target := malformedFramePeer(t, send)
			ws := New(WithUnboundedReads(), WithCloseGrace(time.Second))
			gate := gateWrites(t, ws)
			require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
			t.Cleanup(ws.Close)
			if tc.stall {
				gate.Store(gateKill)
			}
			close(send)
			require.Eventually(t, ws.closed.Load, 10*time.Second, time.Millisecond,
				"the malformed frame never tore down")
			ws.Close()
			assert.Equal(t, tc.want, ws.ReceivedCloseStatus())
		})
	}
}

// malformedFramePeer starts a raw WebSocket peer that, once send is closed, sends a text frame
// with RSV1 set (a protocol error without negotiated compression). It then echoes the client's
// close frame, if one arrives.
func malformedFramePeer(t *testing.T, send <-chan struct{}) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stop, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		if err := rawHandshake(br, conn); err != nil {
			return
		}
		select {
		case <-send:
		case <-stop:
			return
		}
		if _, err := conn.Write([]byte{0xC1, 0x00}); err != nil {
			return
		}
		if f, err := readCloseFrame(br); err == nil {
			_, _ = conn.Write(append([]byte{0x88, byte(len(f.payload))}, f.payload...))
		}
	}()
	return &url.URL{Scheme: "ws", Host: ln.Addr().String()}
}

// readCloseFrame reads client frames until the first close frame, and returns it.
func readCloseFrame(br *bufio.Reader) (rawFrame, error) {
	for {
		f, err := readRawFrame(br)
		if err != nil || f.opcode == 0x8 {
			return f, err
		}
	}
}

// Write gates for gateWrites.
const (
	gateOpen  int32 = iota // writes pass through
	gateKill               // a write closes the conn and fails, as a write timeout's kill does
	gateBlock              // a write blocks until the conn is closed, as on a full socket buffer
)

// gateWrites wraps the connection ws dials so that its writes follow the returned gate, which
// starts open. Call it before DialContext.
func gateWrites(t *testing.T, ws *WSStat) *atomic.Int32 {
	t.Helper()
	gate := &atomic.Int32{}
	tr, ok := ws.httpClient.Transport.(redirectTransport)
	require.True(t, ok)
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &gatedConn{Conn: c, gate: gate, closed: make(chan struct{})}, nil
	}
	return gate
}

// gatedConn is the net.Conn gateWrites installs.
type gatedConn struct {
	net.Conn
	gate   *atomic.Int32
	once   sync.Once
	closed chan struct{}
}

func (c *gatedConn) Write(p []byte) (int, error) {
	switch c.gate.Load() {
	case gateKill:
		_ = c.Close()
		return 0, net.ErrClosed
	case gateBlock:
		<-c.closed
		return 0, net.ErrClosed
	default:
		return c.Conn.Write(p)
	}
}

func (c *gatedConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestPingWriteTimeoutIsCause pins that a ping whose write times out is reported as the cause
// of the connection it kills, rather than the read pump's net.ErrClosed fallout. The client's
// socket writes block once the subscription is live, so the ping's write runs into its timeout.
func TestPingWriteTimeoutIsCause(t *testing.T) {
	target, _ := stallingPeer(t, 0, nil)
	ws := New(WithTimeout(200*time.Millisecond), WithCloseGrace(200*time.Millisecond))
	gate := gateWrites(t, ws)
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	t.Cleanup(ws.Close)
	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{})
	require.NoError(t, err)

	gate.Store(gateBlock)
	require.ErrorIs(t, ws.PingPong(), context.DeadlineExceeded)
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("subscription did not end after the ping timed out")
	}

	subErr := ws.ExtractResult().Subscriptions[sub.ID].Error
	require.ErrorIs(t, subErr, context.DeadlineExceeded)
	assert.NotErrorIs(t, subErr, net.ErrClosed)
	assert.ErrorContains(t, subErr, "failed to write control frame")
}

// TestRecordReadErrWaitsOutPing pins the ordering recordReadErr relies on: a ping in flight when
// the read pump finds the conn closed may be the one whose timeout killed it, so recordReadErr
// must wait for it to save its error and report that as the cause. Real I/O cannot hold a ping
// between coder's kill and its save, so the test holds pingMu itself, waits until recordReadErr
// is parked on it, and only then saves and releases.
func TestRecordReadErrWaitsOutPing(t *testing.T) {
	t.Run("ping", func(t *testing.T) {
		ws := New()
		ws.pingMu.RLock()
		read := &wsRead{err: fmt.Errorf("failed to get reader: %w", net.ErrClosed)}
		recorded := make(chan bool, 1)
		go func() { recorded <- ws.recordReadErr(read) }()
		require.Eventually(t, func() bool {
			return len(recorded) == 1 ||
				parkedOnLock("recordReadErr", "TestRecordReadErrWaitsOutPing")
		}, 5*time.Second, time.Millisecond, "recordReadErr never ran")
		require.Empty(t, recorded, "recordReadErr decided while a ping held its lock")

		pingErr := fmt.Errorf("failed to ping: %w", context.DeadlineExceeded)
		ws.pingErr.Store(&pingErr) // what the ping does before releasing
		ws.pingMu.RUnlock()
		require.True(t, <-recorded)
		assert.Equal(t, pingErr, read.err)
		assert.Equal(t, pingErr, ws.terminalErr())
	})
}

// TestReadFrameHandshakeClosed pins readFrame's exemption for a read that finds the conn closed
// once Close has begun: that is the closing handshake shutting the conn after taking any echo,
// so the echo is not flagged lost. Before Close began the same failure is a local kill.
func TestReadFrameHandshakeClosed(t *testing.T) {
	for _, closing := range []bool{true, false} {
		t.Run(map[bool]string{true: "closing", false: "open"}[closing], func(t *testing.T) {
			conn, _, err := websocket.Dial(t.Context(), echoServerAddrWs.String(), nil)
			require.NoError(t, err)
			require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
			ws := New()
			ws.closed.Store(closing)
			read := ws.readFrame(conn)
			require.ErrorIs(t, read.err, net.ErrClosed)
			assert.Equal(t, !closing, ws.closeEchoLost.Load())
		})
	}
}

// TestCloseEchoNotFabricatedByPeerPing pins the close-echo contract for a ping the peer sends
// while our closing handshake waits for its echo. Once our close frame is out, coder refuses
// the pong with net.ErrClosed, which ends the handshake's wait, and Close masks that as nil.
// The read pump is parked on a full read buffer, so the handshake itself reads the ping. In
// "silent" the peer never echoes, so any status but -1 is fabricated; in "echoed" it echoes
// after the ping, which must still be recorded.
func TestCloseEchoNotFabricatedByPeerPing(t *testing.T) {
	t.Parallel()
	ping, echo := []byte{0x89, 0x00}, []byte{0x88, 0x02, 0x03, 0xE8}
	tests := []struct {
		name  string
		reply []byte
		want  int
	}{
		{name: "silent", reply: ping, want: -1},
		{name: "echoed", reply: slices.Concat(ping, echo), want: 1000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target := pingOnClosePeer(t, tc.reply)
			ws := New(WithTimeout(2*time.Second), WithCloseGrace(200*time.Millisecond))
			require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
			t.Cleanup(ws.Close)
			require.Eventually(t, func() bool { return len(ws.readChan) == cap(ws.readChan) },
				2*time.Second, time.Millisecond, "read pump never filled its channel")
			ws.Close()
			assert.Equal(t, tc.want, ws.ReceivedCloseStatus())
		})
	}
}

// pingOnClosePeer starts a raw WebSocket peer that overfills the client's read channel, then
// answers the client's close frame with the raw frames in reply. It holds the connection open
// until the test ends.
func pingOnClosePeer(t *testing.T, reply []byte) *url.URL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stop, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		if err := rawHandshake(br, conn); err != nil {
			return
		}
		for range defaultChanBufferSize + 4 {
			if _, err := conn.Write([]byte{0x81, 0x02, 'h', 'i'}); err != nil {
				return
			}
		}
		if _, err := readCloseFrame(br); err != nil {
			return
		}
		if _, err := conn.Write(reply); err != nil {
			return
		}
		<-stop
	}()
	return &url.URL{Scheme: "ws", Host: ln.Addr().String()}
}
