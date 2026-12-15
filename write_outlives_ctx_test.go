package wsstat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stalledWriteCase is a write that parks in fn while the peer is not reading.
type stalledWriteCase struct {
	name  string
	write func(ws *WSStat)
	fn    string
}

// stalledWriteCases covers both write sites with a write too large to finish against a peer
// that is not reading: it exceeds any loopback socket buffering.
func stalledWriteCases() []stalledWriteCase {
	big := make([]byte, 32<<20)
	return []stalledWriteCase{
		{
			name:  "pump",
			write: func(ws *WSStat) { ws.WriteMessage(BinaryMessage, big) },
			fn:    ".pumpWrite(",
		},
		{
			name: "fragmented",
			write: func(ws *WSStat) {
				_ = ws.WriteMessageFragmented(BinaryMessage, [][]byte{big})
			},
			fn: ".writeFragments(",
		},
	}
}

// resumingPeer starts a WebSocket peer that reads nothing until resume is closed, then reads
// (echoing a close, as coder does) until its read fails, and sends that error on the returned
// channel.
func resumingPeer(t *testing.T) (*url.URL, chan<- struct{}, <-chan error) {
	t.Helper()
	resume := make(chan struct{})
	gotErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(-1)
		<-resume
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				gotErr <- err
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return &url.URL{Scheme: "ws", Host: srv.Listener.Addr().String()}, resume, gotErr
}

// TestDialContextEndLetsWriteFinish pins that ending the dial context while a write is stalled
// mid-frame does not drop the connection: the write finishes once the peer reads again, and
// the closing handshake follows it, so the peer sees a normal closure rather than an abrupt
// disconnect. The peer holds off reading until the write is parked on the socket and the
// context is canceled.
func TestDialContextEndLetsWriteFinish(t *testing.T) {
	for _, tc := range stalledWriteCases() {
		t.Run(tc.name, func(t *testing.T) {
			target, resume, gotErr := resumingPeer(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ws := New(WithTimeout(10*time.Second), WithCloseGrace(5*time.Second),
				WithUnboundedReads())
			require.NoError(t, ws.DialContext(ctx, target, http.Header{}))
			go tc.write(ws)
			require.Eventually(t, func() bool { return goroutineParked(tc.fn, "[IO wait") },
				5*time.Second, time.Millisecond, "the write never stalled on the socket")

			cancel()
			close(resume)
			select {
			case err := <-gotErr:
				assert.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(err),
					"the peer saw %v instead of a normal closure", err)
			case <-time.After(10 * time.Second):
				t.Fatal("peer never observed the connection end")
			}
			ws.Close()
			assert.Equal(t, 1000, ws.ReceivedCloseStatus())
		})
	}
}

// TestCloseBoundedByStalledWrite pins that a write left in flight by a context end cannot hold
// up Close beyond the close grace: against a peer that never reads, the close frame queues
// behind the stalled write until the grace forces the socket shut, which ends the write too.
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
				tc.write(ws)
			}()
			require.Eventually(t, func() bool { return goroutineParked(tc.fn, "[IO wait") },
				5*time.Second, time.Millisecond, "the write never stalled on the socket")

			cancel()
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
