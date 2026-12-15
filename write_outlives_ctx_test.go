package wsstat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stalledWriteCase is a write of size bytes that parks in fn while the peer is not reading.
// write returns the write's error, nil for the write pump, which reports none.
type stalledWriteCase struct {
	name  string
	write func(ws *WSStat) error
	fn    string
	size  int
}

// stalledWriteCases covers both write sites with a write too large to finish against a peer
// that is not reading: it exceeds any loopback socket buffering. The fragmented message has
// a frame after the stalled one, so a close frame slipped in at the boundary would cut it.
func stalledWriteCases() []stalledWriteCase {
	big := make([]byte, 32<<20)
	tail := []byte("tail")
	return []stalledWriteCase{
		{
			name: "pump",
			write: func(ws *WSStat) error {
				ws.WriteMessage(BinaryMessage, big)
				return nil
			},
			fn:   ".pumpWrite(",
			size: len(big),
		},
		{
			name: "fragmented",
			write: func(ws *WSStat) error {
				return ws.WriteMessageFragmented(BinaryMessage, [][]byte{big, tail})
			},
			fn:   ".writeFragments(",
			size: len(big) + len(tail),
		},
	}
}

// resumingPeer is a WebSocket peer that reads nothing until resume is called, then reads
// (echoing a close, as coder does) until its read fails. It sends the first complete
// message's length on msgLen and the error that ended its reads on gotErr.
type resumingPeer struct {
	target *url.URL
	resume func()
	msgLen <-chan int
	gotErr <-chan error
}

// newResumingPeer starts a resumingPeer.
func newResumingPeer(t *testing.T) resumingPeer {
	t.Helper()
	release := make(chan struct{})
	var once sync.Once
	resume := func() { once.Do(func() { close(release) }) }
	lens, errs := make(chan int, 1), make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(-1)
		<-release
		for {
			_, p, err := conn.Read(r.Context())
			if err != nil {
				errs <- err
				return
			}
			select {
			case lens <- len(p):
			default:
			}
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(resume) // runs first, so a failed test does not leave the handler parked
	target := &url.URL{Scheme: "ws", Host: srv.Listener.Addr().String()}
	return resumingPeer{target: target, resume: resume, msgLen: lens, gotErr: errs}
}

// TestDialContextEndLetsWriteFinish pins that ending the dial context while a write is stalled
// mid-frame does not drop the connection or cut the message: the write finishes once the peer
// reads again, the peer receives the whole message, and the closing handshake follows it, so
// the peer sees a normal closure rather than an abrupt disconnect. The peer holds off reading
// until the write is parked on the socket and the context is canceled.
func TestDialContextEndLetsWriteFinish(t *testing.T) {
	for _, tc := range stalledWriteCases() {
		t.Run(tc.name, func(t *testing.T) {
			peer := newResumingPeer(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ws := New(WithTimeout(10*time.Second), WithCloseGrace(5*time.Second),
				WithUnboundedReads())
			require.NoError(t, ws.DialContext(ctx, peer.target, http.Header{}))
			writeErr := make(chan error, 1)
			go func() { writeErr <- tc.write(ws) }()
			require.Eventually(t, func() bool { return goroutineParked(tc.fn, "[IO wait") },
				5*time.Second, time.Millisecond, "the write never stalled on the socket")

			cancel()
			peer.resume()
			select {
			case err := <-peer.gotErr:
				assert.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err),
					"the peer saw %v instead of a normal closure", err)
			case <-time.After(10 * time.Second):
				t.Fatal("peer never observed the connection end")
			}
			select {
			case n := <-peer.msgLen:
				assert.Equal(t, tc.size, n, "the peer received a partial message")
			default:
				t.Error("the peer received no message before the close")
			}
			assert.NoError(t, <-writeErr)
			ws.Close()
			assert.Equal(t, 1000, ws.ReceivedCloseStatus())
		})
	}
}

// TestCloseBoundedByStalledWrite pins that a write left in flight by a context end cannot hold
// up Close beyond the close grace: against a peer that never reads, the write outlives the
// cancel, and Close waits for it only until the grace forces the socket shut, which ends the
// write too.
func TestCloseBoundedByStalledWrite(t *testing.T) {
	const grace = 300 * time.Millisecond
	for _, tc := range stalledWriteCases() {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ws := New(WithTimeout(30*time.Second), WithCloseGrace(grace), WithUnboundedReads())
			require.NoError(t, ws.DialContext(ctx, stallingServer(t), http.Header{}))
			written := make(chan struct{})
			go func() {
				defer close(written)
				_ = tc.write(ws)
			}()
			require.Eventually(t, func() bool { return goroutineParked(tc.fn, "[IO wait") },
				5*time.Second, time.Millisecond, "the write never stalled on the socket")

			cancel()
			time.Sleep(50 * time.Millisecond)
			require.True(t, goroutineParked(tc.fn, "[IO wait"),
				"the context end cut the write off")
			start := time.Now()
			ws.Close()
			assert.Less(t, time.Since(start), grace+time.Second,
				"Close waited out the stalled write instead of the close grace")
			select {
			case <-written:
			case <-time.After(time.Second):
				t.Fatal("the stalled write outlived Close")
			}
			assert.Equal(t, -1, ws.ReceivedCloseStatus(), "no close echo arrived")
		})
	}
}
