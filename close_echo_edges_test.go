package wsstat

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCloseEchoNotFabricatedAfterProtocolError pins readFrame's flag for a read that fails on a
// malformed peer frame. coder answers it from inside Read with a protocol-error close (1002); if
// that write stalls, coder's own 5s write timeout kills the conn and masks the failure, the read
// returns the protocol error, and the closing handshake then runs on the dead conn. In "stalled"
// the client's socket writes block once the peer has sent the frame and the peer never echoes,
// so any status but -1 is fabricated. In "echoed" the close goes out and the peer echoes it,
// which must still be recorded. The subtests run in parallel to share the 5s wait.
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
			t.Parallel()
			send := make(chan struct{})
			target := malformedFramePeer(t, send)
			ws := New(WithUnboundedReads(), WithCloseGrace(time.Second))
			gate := gateWrites(t, ws)
			require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
			t.Cleanup(ws.Close)
			if tc.stall {
				gate.Store(true)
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
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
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
		<-send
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

// gateWrites wraps the connection ws dials so that, once the returned flag is set, every write
// to it blocks until the connection is closed, as a write to a peer that stopped reading
// blocks on a full socket buffer. Call it before DialContext.
func gateWrites(t *testing.T, ws *WSStat) *atomic.Bool {
	t.Helper()
	gate := &atomic.Bool{}
	tr, ok := ws.httpClient.Transport.(*http.Transport)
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
	gate   *atomic.Bool
	once   sync.Once
	closed chan struct{}
}

func (c *gatedConn) Write(p []byte) (int, error) {
	if c.gate.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *gatedConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestPingWriteTimeoutIsCause pins that a ping whose write times out is reported as the cause
// of the connection it kills, rather than the read pump's net.ErrClosed fallout. The peer never
// reads and both ends shrink their socket buffers, so a flood of pings soon fills them until
// one ping write blocks and its timeout kills the connection under a live subscription.
func TestPingWriteTimeoutIsCause(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stop, peerDone := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		<-peerDone
	})
	t.Cleanup(func() { _ = ln.Close() }) // runs first, unblocking an Accept that never got a conn
	go func() {
		defer close(peerDone)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.(*net.TCPConn).SetReadBuffer(1)
		if err := rawHandshake(bufio.NewReader(conn), conn); err != nil {
			return
		}
		<-stop // hold the connection open without reading
	}()

	target := &url.URL{Scheme: "ws", Host: ln.Addr().String()}
	ws := New(WithTimeout(200*time.Millisecond), WithCloseGrace(200*time.Millisecond))
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	t.Cleanup(ws.Close)
	shrinkWriteBuffer(t, ws)
	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{})
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for !ws.closed.Load() {
			// Pace the flood: each ping's goroutine waits out its pong until the timeout.
			ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
			_ = ws.PingPongContext(ctx)
			cancel()
		}
	}()
	select {
	case <-sub.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("no ping write ever stalled and tore down")
	}
	<-done

	subErr := ws.ExtractResult().Subscriptions[sub.ID].Error
	require.ErrorIs(t, subErr, context.DeadlineExceeded)
	assert.NotErrorIs(t, subErr, net.ErrClosed)
	assert.ErrorContains(t, subErr, "failed to ping")
}

// TestCloseEchoNotFabricatedByPeerPing pins the close-echo contract for a ping the peer sends
// while our closing handshake waits for its echo. Once our close frame is out, coder refuses
// the pong with net.ErrClosed, which ends the handshake's wait, and Close masks that as nil.
// The read pump is parked on a full read buffer, so the handshake itself reads the ping. In
// "silent" the peer never echoes, so any status but -1 is fabricated; in "echoed" it echoes
// after the ping, which must still be recorded.
func TestCloseEchoNotFabricatedByPeerPing(t *testing.T) {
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
			ws := New(WithTimeout(2*time.Second), WithCloseGrace(500*time.Millisecond))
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
