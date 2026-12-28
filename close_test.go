package wsstat

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCloseStatus checks the standalone CloseStatus helper on non-close errors and on a real
// close error wrapped by classifyReadErr, pinning the documented claim that the wrapping
// preserves the error chain and the code stays extractable.
func TestCloseStatus(t *testing.T) {
	assert.Equal(t, -1, CloseStatus(nil))
	assert.Equal(t, -1, CloseStatus(context.Canceled))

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

	ws := New(WithTimeout(2 * time.Second))
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), wsURL, http.Header{}))

	_, _, readErr := ws.ReadMessage()
	require.Error(t, readErr)
	require.Contains(t, readErr.Error(), "unexpected close error")
	assert.Equal(t, int(websocket.StatusInternalError), CloseStatus(readErr))
}

// TestCloseEchoNotFabricatedOnReadTimeout pins the close-echo contract against a server that
// never answers the closing handshake when the read timeout is shorter than the close grace.
// The read pump's bounded read must not tear the connection down under the in-flight close
// handshake: coder's Close masks that teardown (net.ErrClosed) as nil, which used to be read
// as "peer echoed the status we sent", fabricating a 1000 echo that never arrived.
func TestCloseEchoNotFabricatedOnReadTimeout(t *testing.T) {
	// Not parallel: the close must begin inside the 100ms read bound, which load could use up.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		if err := rawHandshake(br, conn); err != nil {
			return
		}
		// Hold the connection open, discarding frames, and never echo a close. The client
		// forces the socket shut after its close grace; the deadline only bounds a leak.
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = io.Copy(io.Discard, conn)
	}()

	target := &url.URL{Scheme: "ws", Host: ln.Addr().String()}
	ws := New(
		WithTimeout(100*time.Millisecond),
		WithCloseGrace(300*time.Millisecond),
		WithDiscardReads(),
	)
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	// Let the read pump enter its bounded read before the close begins, so the read bound is
	// in flight during the closing handshake — the window where it used to kill the conn.
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, ws.CloseWith(1000, ""))
	assert.Equal(t, -1, ws.ReceivedCloseStatus(),
		"no close echo arrived; a fabricated echo would turn a non-conforming server into a pass")
}

// TestCloseEchoNotFabricatedAfterReadTimeout pins the opposite ordering: the bounded read
// times out with no close in progress, coder tears the connection down, and the read pump's
// deferred Close runs the closing handshake on the dead conn. coder masks the resulting
// net.ErrClosed as nil, which must not be read as a peer echo.
func TestCloseEchoNotFabricatedAfterReadTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		if err := rawHandshake(br, conn); err != nil {
			return
		}
		// Hold the connection open, discarding frames, and never echo a close.
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, _ = io.Copy(io.Discard, conn)
	}()

	target := &url.URL{Scheme: "ws", Host: ln.Addr().String()}
	ws := New(
		WithTimeout(100*time.Millisecond),
		WithCloseGrace(300*time.Millisecond),
		WithDiscardReads(),
	)
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	// Do not close; the bounded read times out and the pump tears down on its own. teardown
	// clears conn only once the closing handshake has run and both pumps have exited.
	require.Eventually(t, func() bool { return ws.conn.Load() == nil },
		2*time.Second, 5*time.Millisecond, "read pump never tore the connection down")
	assert.Equal(t, -1, ws.ReceivedCloseStatus(), "no close frame was ever read")
	ws.Close()
}

// TestCloseEchoNotFabricatedMidWrite pins the close-echo contract when a write is torn down
// mid-frame. coder kills the connection when a write's timeout ends it, so the closing handshake
// runs on a dead conn and its masked net.ErrClosed must not be read as a peer echo, at either
// write site. In the timeout cases the peer reads 64 KiB and then stops, so a 64 MiB write
// cannot finish (it exceeds any loopback socket buffering) and is in flight, deterministically,
// when its timeout fires. The head is small so the peer has it well inside the 200ms timeout
// even on a loaded runner. In the flood cases the peer keeps reading small messages while the
// dial context is canceled; the cancel does not cut a write off, so teardown follows the write
// in flight. The peer never echoes a close, so any status but -1 is fabricated.
func TestCloseEchoNotFabricatedMidWrite(t *testing.T) {
	// Not parallel: writing tens of MiB would starve parallel tests that must dial inside 100ms.
	big := make([]byte, 64<<20)
	small := make([]byte, 8<<10)
	pump := func(ws *WSStat) { ws.WriteMessage(BinaryMessage, big) }
	fragmented := func(ws *WSStat) { _ = ws.WriteMessageFragmented(BinaryMessage, [][]byte{big}) }
	pumpFlood := func(ws *WSStat) {
		for !ws.closed.Load() {
			ws.WriteMessage(BinaryMessage, small)
		}
	}
	frags := make([][]byte, 16)
	for i := range frags {
		frags[i] = small[:512]
	}
	fragmentedFlood := func(ws *WSStat) { floodFragmented(ws, frags) }
	drain := func(r io.Reader) { _, _ = io.Copy(io.Discard, r) }
	tests := []struct {
		name     string
		write    func(ws *WSStat)
		then     func(r io.Reader) // the peer after its first 64 KiB; nil stalls
		byCancel bool
	}{
		{name: "pump/timeout", write: pump},
		{name: "pump/flood-cancel", write: pumpFlood, then: drain, byCancel: true},
		{name: "fragmented/timeout", write: fragmented},
		{name: "fragmented/flood-cancel", write: fragmentedFlood, then: drain, byCancel: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target, stalled := stallingPeer(t, 64<<10, tc.then)
			timeout := 5 * time.Second
			if !tc.byCancel {
				timeout = 200 * time.Millisecond
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// Unbounded reads keep the read bound out of it: only the write's timeout may end
			// the connection. A cancel leaves it alive, and the handshake then waits out the
			// grace for the echo that never comes.
			ws := New(WithTimeout(timeout), WithCloseGrace(200*time.Millisecond),
				WithUnboundedReads())
			require.NoError(t, ws.DialContext(ctx, target, http.Header{}))
			go tc.write(ws)

			select {
			case <-stalled:
			case <-time.After(5 * time.Second):
				t.Fatal("peer never received the head of the write")
			}
			if tc.byCancel {
				cancel()
			}
			require.Eventually(t, func() bool { return ws.closed.Load() },
				5*time.Second, time.Millisecond, "the write's end never tore down")
			ws.Close()
			assert.Equal(t, -1, ws.ReceivedCloseStatus(),
				"no close echo arrived; the write's context end killed the connection")
		})
	}
}

// floodFragmented writes frags as fragmented messages until a write fails.
func floodFragmented(ws *WSStat, frags [][]byte) {
	for {
		if err := ws.WriteMessageFragmented(BinaryMessage, frags); err != nil {
			return
		}
	}
}

// stallingPeer starts a raw WebSocket peer that completes the handshake, reads n bytes, and
// signals on the returned channel. It then runs then on the rest of the stream, or with then
// nil holds the connection open without reading. It never echoes a close.
func stallingPeer(t *testing.T, n int64, then func(r io.Reader)) (*url.URL, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stalled := make(chan struct{})
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
	})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		if err := rawHandshake(br, conn); err != nil {
			return
		}
		if _, err := io.CopyN(io.Discard, br, n); err != nil {
			return
		}
		close(stalled)
		if then != nil {
			then(br)
			return
		}
		<-done
	}()
	return &url.URL{Scheme: "ws", Host: ln.Addr().String()}, stalled
}

// TestCloseEchoNotFabricatedMidPing pins the close-echo contract for PingPongContext's ping
// write. The peer never reads and both ends shrink their socket buffers, so a flood of pings
// soon fills them until one ping write blocks mid-frame; its timeout kills the connection, and
// the closing handshake then runs on a dead conn. The peer never echoes a close, so any status
// but -1 is fabricated.
func TestCloseEchoNotFabricatedMidPing(t *testing.T) {
	t.Parallel()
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
	ws := New(WithTimeout(200*time.Millisecond), WithCloseGrace(200*time.Millisecond),
		WithUnboundedReads())
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	t.Cleanup(ws.Close)
	shrinkWriteBuffer(t, ws)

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
	require.Eventually(t, func() bool { return ws.closed.Load() },
		10*time.Second, time.Millisecond, "no ping write ever stalled and tore down")
	ws.Close()
	<-done
	assert.Equal(t, -1, ws.ReceivedCloseStatus(),
		"no close echo arrived; the ping write's timeout killed the connection")
}

// TestCloseEchoNotFabricatedMidPong pins the close-echo contract for coder's internal pong
// replies, which it writes from inside the read pump's Read under its own 5s timeout. The peer
// floods pings and never reads, so a pong write eventually blocks mid-frame and that timeout
// kills the connection; reads are unbounded, so the read bound cannot be what fires. Either the
// read pump's failure starts the teardown, or a Close is already waiting out its grace behind
// the stalled pong when the kill lands, racing the read pump's flag. The peer never echoes a
// close, so any status but -1 is fabricated. The test and its subtests run in parallel to share
// the 5s wait.
func TestCloseEchoNotFabricatedMidPong(t *testing.T) {
	t.Parallel()
	for _, closing := range []bool{false, true} {
		name := map[bool]string{false: "pump-teardown", true: "close-in-flight"}[closing]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			target, lastWrite := pingFloodPeer(t)
			ws := New(WithCloseGrace(10*time.Second), WithUnboundedReads())
			require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
			t.Cleanup(ws.Close)
			shrinkWriteBuffer(t, ws)
			if closing {
				// The peer's writes stop once the client stops reading, stuck in its pong. A
				// second without one rules out a merely slow reader, so the close frame
				// queues behind the stalled pong instead of going out.
				require.Eventually(t, func() bool {
					return time.Since(time.Unix(0, lastWrite.Load())) > time.Second
				}, 10*time.Second, 10*time.Millisecond, "the client never stopped reading")
				// The pump may have torn down first on a starved runner; -1 must hold either way.
				if err := ws.CloseWith(1000, ""); err != nil {
					require.ErrorIs(t, err, ErrClosed)
				}
			}
			require.Eventually(t, func() bool { return ws.closed.Load() },
				15*time.Second, 5*time.Millisecond, "no pong write ever stalled and tore down")
			ws.Close()
			assert.Equal(t, -1, ws.ReceivedCloseStatus(),
				"no close echo arrived; a pong write's timeout killed the connection")
			// The peer's cleanup closes its own end, so check the client released its socket.
			assert.ErrorIs(t, (*ws.netConn.Load()).SetDeadline(time.Time{}), net.ErrClosed,
				"the teardown left the client socket open")
		})
	}
}

// pingFloodPeer starts a raw WebSocket peer that sends pings until its writes fail and never
// reads, with its receive buffer shrunk so the client's pongs back up fast. It returns the time
// of its last completed write, in Unix nanoseconds. The client's kill does not reliably end
// the flood: a client that closes with pongs still unsent and nothing left unread sends no RST,
// and the peer, in retransmission backoff against the stalled client, may not hear of the close
// for minutes. Cleanup closes the peer's end itself.
func pingFloodPeer(t *testing.T) (*url.URL, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var lastWrite atomic.Int64
	lastWrite.Store(time.Now().UnixNano())
	accepted := make(chan net.Conn, 1)
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = ln.Close() // unblocks an Accept that never got a conn
		if conn, ok := <-accepted; ok {
			_ = conn.Close()
		}
		<-done
	})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- conn
		_ = conn.(*net.TCPConn).SetReadBuffer(1)
		if err := rawHandshake(bufio.NewReader(conn), conn); err != nil {
			return
		}
		ping := append([]byte{0x89, 125}, make([]byte, 125)...)
		// Blocks once the client stops reading; ends when cleanup closes the conn.
		for {
			if _, err := conn.Write(ping); err != nil {
				return
			}
			lastWrite.Store(time.Now().UnixNano())
		}
	}()
	return &url.URL{Scheme: "ws", Host: ln.Addr().String()}, &lastWrite
}

// shrinkWriteBuffer shrinks the client socket's send buffer to the OS minimum, so writes to a
// peer that stopped reading back up after a few frames.
func shrinkWriteBuffer(t *testing.T, ws *WSStat) {
	t.Helper()
	nc := ws.netConn.Load()
	require.NotNil(t, nc)
	tcp, ok := (*nc).(*net.TCPConn)
	require.True(t, ok, "plain ws:// dial should capture a *net.TCPConn")
	require.NoError(t, tcp.SetWriteBuffer(1))
}

// TestRecordCloseEchoWaitsOutWrite pins the ordering recordCloseEcho relies on: a write, ping,
// or read in flight when the closing handshake returns nil may be the one whose context end
// killed the conn under it, so recordCloseEcho must wait for it to flag closeEchoLost before
// deciding whether the nil means an echo. Real I/O cannot hold a writer between coder's kill
// and its flag, so the test holds the writer's lock itself, waits until recordCloseEcho is
// parked on it, and only then flags and releases.
func TestRecordCloseEchoWaitsOutWrite(t *testing.T) {
	tests := []struct {
		name         string
		lock, unlock func(ws *WSStat)
	}{
		{
			name:   "write",
			lock:   func(ws *WSStat) { ws.writeMu.Lock() },
			unlock: func(ws *WSStat) { ws.writeMu.Unlock() },
		},
		{
			name:   "ping",
			lock:   func(ws *WSStat) { ws.pingMu.RLock() },
			unlock: func(ws *WSStat) { ws.pingMu.RUnlock() },
		},
		{
			name:   "read",
			lock:   func(ws *WSStat) { ws.readMu.Lock() },
			unlock: func(ws *WSStat) { ws.readMu.Unlock() },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ws := New()
			tc.lock(ws)
			recorded := make(chan struct{})
			go func() {
				defer close(recorded)
				ws.recordCloseEcho(websocket.StatusNormalClosure, nil)
			}()
			require.Eventually(t, func() bool {
				select {
				case <-recorded:
					return true
				default:
				}
				return parkedOnLock("recordCloseEcho", "TestRecordCloseEchoWaitsOutWrite")
			}, 5*time.Second, time.Millisecond, "recordCloseEcho never ran")
			select {
			case <-recorded:
				t.Fatal("recordCloseEcho decided while the writer held its lock")
			default:
			}
			ws.closeEchoLost.Store(true) // what the writer does before releasing
			tc.unlock(ws)
			<-recorded
			assert.Equal(t, -1, ws.ReceivedCloseStatus(),
				"the writer's flag landed before the echo was recorded")
		})
	}
}

// parkedOnLock reports whether a goroutine running fn, started by test, is parked acquiring
// a sync mutex.
func parkedOnLock(fn, test string) bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		_, creator, _ := strings.Cut(g, "created by ")
		if strings.Contains(header, "[sync.") && strings.Contains(g, "."+fn+"(") &&
			strings.Contains(creator, "."+test+".") {
			return true
		}
	}
	return false
}

// TestWriteMessageFragmentedTimeoutIsCause pins that a fragmented write cut off by its own
// timeout ends the connection and is reported as its cause, as the write pump's timeout is,
// rather than the read pump's net.ErrClosed fallout from the conn the timeout killed.
func TestWriteMessageFragmentedTimeoutIsCause(t *testing.T) {
	target, _ := stallingPeer(t, 64<<10, nil)
	ws := New(WithTimeout(200*time.Millisecond), WithCloseGrace(200*time.Millisecond))
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	t.Cleanup(ws.Close)
	sub, err := ws.Subscribe(t.Context(), SubscriptionOptions{})
	require.NoError(t, err)

	err = ws.WriteMessageFragmented(BinaryMessage, [][]byte{make([]byte, 64<<20)})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.True(t, ws.closed.Load(), "a failed fragmented write tears down before returning")
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("subscription did not end after the write timed out")
	}

	subErr := ws.ExtractResult().Subscriptions[sub.ID].Error
	require.ErrorIs(t, subErr, context.DeadlineExceeded)
	assert.ErrorContains(t, subErr, "fragment")
}

// TestWritePumpExpiredWriteIsCause pins that a pump write whose own context had ended is
// recorded as the connection's cause even when coder reports net.ErrClosed instead: its lock
// select sees the dead conn and the expired context at once and picks either at random. The
// read pump is parked on a full read buffer so only the write can see the kill, the conn is
// closed under it, and the write starts with an already expired timeout; each iteration is a
// fresh coin flip, so a write treated as mere fallout fails the test.
func TestWritePumpExpiredWriteIsCause(t *testing.T) {
	target := subscribeOnceServer(t, 2)
	for i := range 20 {
		ws := New(WithBufferSize(1), WithUnboundedReads())
		require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
		// One reply fills readChan; the other parks the read pump handing it off.
		ws.WriteMessage(TextMessage, []byte("a"))
		require.Eventually(t, func() bool {
			return len(ws.readChan) == 1 && goroutineParked(".deliverRead(", "[select")
		}, 5*time.Second, time.Millisecond, "iteration %d: the read pump never parked", i)

		require.NoError(t, ws.conn.Load().CloseNow())
		// Under writeMu, so the write pump's earlier reads of timeout happen before this.
		ws.writeMu.Lock()
		ws.timeout = time.Nanosecond
		ws.writeMu.Unlock()
		ws.WriteMessage(TextMessage, []byte("b"))
		require.Eventually(t, ws.closed.Load, 5*time.Second, time.Millisecond,
			"iteration %d: the failed write never tore down", i)

		err := readUntilClosed(t, ws)
		require.ErrorIs(t, err, context.DeadlineExceeded, "iteration %d", i)
		ws.Close()
	}
}

// TestReadMessageAfterTeardown pins what ReadMessage reports once a teardown has drained its
// buffer: ErrClosed wrapping the failure that ended the connection, so read-until-closed loops
// still end, or plain ErrClosed when the caller's Close ended it.
func TestReadMessageAfterTeardown(t *testing.T) {
	t.Run("pump failure", func(t *testing.T) {
		ws := New(WithTimeout(200*time.Millisecond), WithUnboundedReads())
		require.NoError(t, ws.DialContext(t.Context(), stallingServer(t), http.Header{}))
		t.Cleanup(ws.Close)
		ws.WriteMessage(BinaryMessage, make([]byte, 32<<20))
		require.Eventually(t, ws.closed.Load, 10*time.Second, time.Millisecond,
			"the write never timed out")

		err := readUntilClosed(t, ws)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorContains(t, err, "write")

		// A Close after the failure does not hide it.
		ws.Close()
		assert.ErrorIs(t, readUntilClosed(t, ws), context.DeadlineExceeded)
	})
	t.Run("caller close", func(t *testing.T) {
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		ws.Close()
		assert.Equal(t, ErrClosed, readUntilClosed(t, ws))
	})
}

// readUntilClosed drains ws with ReadMessage until it reports ErrClosed, and returns that error.
func readUntilClosed(t *testing.T, ws *WSStat) error {
	t.Helper()
	for range 100 {
		if _, _, err := ws.ReadMessage(); errors.Is(err, ErrClosed) {
			return err
		}
	}
	require.FailNow(t, "ReadMessage never reported ErrClosed")
	return nil
}

// goroutineParked reports whether some goroutine running fn is parked in state, such as
// "[select". It sees every goroutine in the process, so a test that uses it must not overlap
// one that can park fn in the same state.
func goroutineParked(fn, state string) bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		if strings.Contains(header, state) && strings.Contains(g, fn) {
			return true
		}
	}
	return false
}

// TestCloseEchoNotFabricatedAfterLocalKill pins readFrame's flag for a read that loses its
// connection to a local kill before teardown begins: the socket is shut under the read pump,
// whose read fails with net.ErrClosed, and the teardown's closing handshake then runs on the
// dead conn. coder masks the handshake's net.ErrClosed as nil, which must not read as an echo.
func TestCloseEchoNotFabricatedAfterLocalKill(t *testing.T) {
	target, _ := stallingPeer(t, 0, nil)
	ws := New(WithUnboundedReads(), WithCloseGrace(time.Second))
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	t.Cleanup(ws.Close)
	nc := ws.netConn.Load()
	require.NotNil(t, nc)
	require.NoError(t, (*nc).Close())
	require.Eventually(t, ws.closed.Load, 5*time.Second, time.Millisecond,
		"the failed read never tore down")
	ws.Close()
	assert.Equal(t, -1, ws.ReceivedCloseStatus(),
		"no close echo arrived; the socket was killed under the read")
}

// TestReceivedCloseStatus dials the shared echo server, initiates a client close with code
// 1000 while a reader drains, and asserts the peer's echoed close status is captured. The
// drained read error carrying the status loses its delivery race with teardown (settling the
// close-echo race the plan flags), so the reliable route is ReceivedCloseStatus, populated in
// the read pump.
func TestReceivedCloseStatus(t *testing.T) {
	ws := New(WithTimeout(2 * time.Second))
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
	assert.Equal(t, -1, ws.ReceivedCloseStatus(), "no close frame read yet")

	go func() {
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()

	require.NoError(t, ws.CloseWith(1000, ""))
	assert.Equal(t, 1000, ws.ReceivedCloseStatus(),
		"peer's echoed close status should be captured by the read pump")
}

// TestReceivedCloseStatusSwallowedEcho pins close-echo delivery when coder's internal close
// handshake, not the read pump, consumes the peer's echo (in the wild the two race for
// coder's read mutex right after dial, flapping the check-mode close-echo verdict). The race
// is forced deterministically: the server floods unread messages so the pump blocks sending
// to its full read channel, off the read mutex; coder's waitCloseHandshake then reads the
// close echo internally. Close must still recover the status from coder's stored close error
// (captureCloseStatus); before that fix this reported -1 ("no close echo" warn).
func TestReceivedCloseStatusSwallowedEcho(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		if err := rawHandshake(br, conn); err != nil {
			return
		}
		for range defaultChanBufferSize + 4 { // overfill the client's read channel
			if _, err := conn.Write([]byte{0x81, 0x02, 'h', 'i'}); err != nil {
				return
			}
		}
		for {
			f, err := readRawFrame(br)
			if err != nil {
				return
			}
			if f.opcode == 0x8 { // client close: delay, then echo 1000 unmasked
				time.Sleep(100 * time.Millisecond)
				_, _ = conn.Write([]byte{0x88, 0x02, 0x03, 0xE8})
				return
			}
		}
	}()

	target := &url.URL{Scheme: "ws", Host: ln.Addr().String()}
	ws := New(WithTimeout(2 * time.Second))
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	// Let the pump drain the flood into the channel until it blocks on the full buffer,
	// releasing coder's read mutex to the close handshake.
	require.Eventually(t, func() bool { return len(ws.readChan) == cap(ws.readChan) },
		2*time.Second, time.Millisecond, "read pump never filled its channel")
	require.NoError(t, ws.CloseWith(1000, ""))
	assert.Equal(t, 1000, ws.ReceivedCloseStatus(),
		"echo consumed by coder's close handshake must still surface")
}

// TestWriteMessageFragmented sends a 3-fragment text message to the shared echo server and
// reads back a single reassembled echo.
func TestWriteMessageFragmented(t *testing.T) {
	ws := New(WithTimeout(2 * time.Second))
	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
	defer ws.Close()

	fragments := [][]byte{[]byte("frag-one|"), []byte("frag-two|"), []byte("frag-three")}
	require.NoError(t, ws.WriteMessageFragmented(TextMessage, fragments))

	mt, data, err := ws.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, TextMessage, mt)
	assert.Equal(t, "frag-one|frag-two|frag-three", string(data))
}

// TestWriteMessageFragmentedEmpty asserts zero fragments are rejected instead of emitting a
// degenerate empty message (a lone FIN continuation frame).
func TestWriteMessageFragmentedEmpty(t *testing.T) {
	ws := New()
	err := ws.WriteMessageFragmented(TextMessage, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no fragments")
}

// TestCloseWith verifies that CloseWith sends the chosen close code and reason in the closing
// handshake, and that it validates its arguments.
func TestCloseWith(t *testing.T) {
	t.Run("sends chosen code and reason", func(t *testing.T) {
		gotErr := make(chan error, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			for {
				if _, _, err := conn.Read(r.Context()); err != nil {
					gotErr <- err
					return
				}
			}
		}))
		defer srv.Close()

		target := &url.URL{Scheme: "ws", Host: srv.Listener.Addr().String(), Path: "/echo"}
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
		require.NoError(t, ws.CloseWith(int(websocket.StatusGoingAway), "bye"))

		select {
		case err := <-gotErr:
			assert.Equal(t, websocket.StatusGoingAway, websocket.CloseStatus(err))
			var ce websocket.CloseError
			require.ErrorAs(t, err, &ce)
			assert.Equal(t, "bye", ce.Reason)
		case <-time.After(2 * time.Second):
			t.Fatal("server never observed the close frame")
		}
	})

	t.Run("rejects invalid code", func(t *testing.T) {
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		defer ws.Close()
		assert.Error(t, ws.CloseWith(999, ""))
		assert.Error(t, ws.CloseWith(int(websocket.StatusAbnormalClosure), "")) // 1006, local-only
	})

	t.Run("rejects over-long reason", func(t *testing.T) {
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		defer ws.Close()
		assert.Error(t, ws.CloseWith(int(websocket.StatusNormalClosure), strings.Repeat("x", 124)))
	})

	t.Run("returns ErrClosed after close", func(t *testing.T) {
		ws := New()
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		ws.Close()
		assert.ErrorIs(t, ws.CloseWith(int(websocket.StatusNormalClosure), ""), ErrClosed)
	})
	t.Run("rejects invalid UTF-8 reason", func(t *testing.T) {
		// RFC 6455 section 5.5.1 requires the reason to be UTF-8; reject it without closing.
		ws := New()
		err := ws.CloseWith(1000, string([]byte{0xff, 0xfe}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "UTF-8")
		assert.False(t, ws.closed.Load(), "a rejected CloseWith must not close the instance")
	})
}

// TestDialContextEndClosesGracefully pins that ending the dial context (a cancel or a deadline)
// closes an established connection with the closing handshake rather than dropping the socket:
// the peer must observe a normal closure, and the client its echo.
func TestDialContextEndClosesGracefully(t *testing.T) {
	// Not parallel: the dial must finish before its context ends, which load could prevent.
	// Both end the context only once the read pump is blocked on the idle connection.
	const after = 100 * time.Millisecond
	tests := []struct {
		name   string
		newCtx func(context.Context) (context.Context, context.CancelFunc)
	}{
		{name: "cancel", newCtx: func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(after, cancel)
			return ctx, cancel
		}},
		{name: "deadline", newCtx: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, after)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotErr := make(chan error, 1)
			handler := func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.CloseNow() }()
				_, _, err = conn.Read(r.Context())
				gotErr <- err
			}
			srv := httptest.NewServer(http.HandlerFunc(handler))
			defer srv.Close()

			target := &url.URL{Scheme: "ws", Host: srv.Listener.Addr().String()}
			ctx, cancel := tc.newCtx(t.Context())
			defer cancel()
			ws := New(WithUnboundedReads())
			require.NoError(t, ws.DialContext(ctx, target, http.Header{}))

			select {
			case err := <-gotErr:
				assert.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err))
			case <-time.After(2 * time.Second):
				t.Fatal("server never observed the connection end")
			}
			ws.Close()
			assert.Equal(t, 1000, ws.ReceivedCloseStatus())
		})
	}
}

// rawFrame is a decoded RFC 6455 frame captured off the wire.
type rawFrame struct {
	fin     bool
	opcode  byte
	payload []byte
}

// TestWriteMessageFragmentedFraming verifies per-Write framing: coder's echo server
// reassembles fragments transparently, so this uses a hand-rolled server that reads raw
// frames off the socket and asserts one non-final frame per fragment (FIN set only on the
// trailing frame coder emits from Writer.Close).
func TestWriteMessageFragmentedFraming(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	frames := make(chan []rawFrame, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		if err := rawHandshake(br, conn); err != nil {
			return
		}
		var captured []rawFrame
		for {
			f, err := readRawFrame(br)
			if err != nil {
				return
			}
			captured = append(captured, f)
			if f.fin {
				frames <- captured
				return
			}
		}
	}()

	host := ln.Addr().String()
	target := &url.URL{Scheme: "ws", Host: host}
	ws := New(WithTimeout(2 * time.Second))
	require.NoError(t, ws.DialContext(t.Context(), target, http.Header{}))
	defer ws.Close()

	fragments := [][]byte{[]byte("aa"), []byte("bbb"), []byte("cccc")}
	require.NoError(t, ws.WriteMessageFragmented(TextMessage, fragments))

	select {
	case captured := <-frames:
		// coder emits one non-final frame per fragment, then a trailing empty FIN frame
		// from Writer.Close: 4 frames total, FIN only on the last.
		require.Len(t, captured, len(fragments)+1)
		assert.Equal(t, byte(0x1), captured[0].opcode, "first frame is a text frame")
		assert.Equal(t, []byte("aa"), captured[0].payload)
		assert.Equal(t, []byte("bbb"), captured[1].payload)
		assert.Equal(t, []byte("cccc"), captured[2].payload)
		for i, f := range captured {
			last := i == len(captured)-1
			assert.Equal(t, last, f.fin, "frame %d FIN", i)
			if i > 0 {
				assert.Equal(t, byte(0x0), f.opcode, "continuation opcode on frame %d", i)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for raw frames")
	}
}

// rawHandshake reads the client's upgrade request and writes a minimal 101 response,
// completing the RFC 6455 opening handshake so raw frames can be read afterward.
func rawHandshake(br *bufio.Reader, w io.Writer) error {
	req, err := http.ReadRequest(br)
	if err != nil {
		return err
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(h[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	_, err = io.WriteString(w, resp)
	return err
}

// readRawFrame decodes one masked client frame (RFC 6455 §5.2). Payload lengths in these
// tests stay under 126 bytes, so the extended-length forms are not handled.
func readRawFrame(br *bufio.Reader) (rawFrame, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return rawFrame{}, err
	}
	fin := hdr[0]&0x80 != 0
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := int(hdr[1] & 0x7f)
	if length >= 126 {
		var ext [8]byte
		if length == 126 {
			if _, err := io.ReadFull(br, ext[:2]); err != nil {
				return rawFrame{}, err
			}
			length = int(binary.BigEndian.Uint16(ext[:2]))
		} else {
			if _, err := io.ReadFull(br, ext[:8]); err != nil {
				return rawFrame{}, err
			}
			length = int(binary.BigEndian.Uint64(ext[:8]))
		}
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return rawFrame{}, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return rawFrame{}, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return rawFrame{fin: fin, opcode: opcode, payload: payload}, nil
}
