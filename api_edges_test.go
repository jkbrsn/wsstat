package wsstat

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriteBeforeDialDropped pins that a write before DialContext is dropped: it neither
// blocks on an unbuffered queue nor reaches the wire after the dial, where its timing would
// pair with the first read and count the dial gap in the round trip.
func TestWriteBeforeDialDropped(t *testing.T) {
	t.Run("unbuffered", func(t *testing.T) {
		ws := New(WithBufferSize(0))
		t.Cleanup(ws.Close)
		done := make(chan struct{})
		go func() {
			ws.WriteMessage(TextMessage, []byte("early"))
			ws.WriteMessageJSON(map[string]string{"early": "json"})
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("WriteMessage before DialContext blocked")
		}
	})

	t.Run("buffered", func(t *testing.T) {
		ws := New()
		t.Cleanup(ws.Close)
		ws.WriteMessage(TextMessage, []byte("early"))
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		ws.WriteMessage(TextMessage, []byte("late"))
		_, data, err := ws.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, "late", string(data))
		ws.Close()

		result := ws.ExtractResult()
		assert.Equal(t, 1, result.MessageCount)
		// Unpaired ledgers would zero MessageRTT: the dropped write recorded no timing.
		assert.Positive(t, result.MessageRTT)
	})
}

// parkedRead starts a ReadMessage on ws and waits until it is parked in its select, so the
// connection ends under a read already blocked rather than before it starts.
func parkedRead(t *testing.T, ws *WSStat) <-chan error {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		_, _, err := ws.ReadMessage()
		errc <- err
	}()
	require.Eventually(t, func() bool {
		return goroutineParked(".ReadMessage(", "[select")
	}, 2*time.Second, time.Millisecond)
	return errc
}

// TestBlockedReadMatchesErrClosed pins that a ReadMessage already blocked when the connection
// ends matches ErrClosed, as a call made after teardown does, while keeping what ended the
// connection in the chain.
func TestBlockedReadMatchesErrClosed(t *testing.T) {
	awaitErr := func(t *testing.T, errc <-chan error) error {
		t.Helper()
		select {
		case err := <-errc:
			return err
		case <-time.After(10 * time.Second):
			require.FailNow(t, "blocked ReadMessage did not return")
			return nil
		}
	}

	t.Run("caller close", func(t *testing.T) {
		ws := New(WithUnboundedReads())
		require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
		errc := parkedRead(t, ws)
		ws.Close()
		// The read wakes on the teardown's cancel (wrapping context.Canceled) or on the read
		// pump's aborted read (plain ErrClosed); either way it is ErrClosed.
		require.ErrorIs(t, awaitErr(t, errc), ErrClosed)
	})

	t.Run("dial context canceled", func(t *testing.T) {
		// The peer never echoes the close, so the read pump stays blocked through the
		// closing handshake and the read wakes on the canceled connection context.
		ctx, cancel := context.WithCancel(t.Context())
		ws := New(WithUnboundedReads(), WithCloseGrace(time.Second))
		t.Cleanup(ws.Close)
		require.NoError(t, ws.DialContext(ctx, stallingServer(t), http.Header{}))
		errc := parkedRead(t, ws)
		cancel()
		err := awaitErr(t, errc)
		require.ErrorIs(t, err, ErrClosed)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("write failure", func(t *testing.T) {
		ws := New(WithTimeout(200*time.Millisecond), WithUnboundedReads())
		t.Cleanup(ws.Close)
		require.NoError(t, ws.DialContext(t.Context(), stallingServer(t), http.Header{}))
		errc := parkedRead(t, ws)
		ws.WriteMessage(BinaryMessage, make([]byte, 32<<20))
		err := awaitErr(t, errc)
		require.ErrorIs(t, err, ErrClosed)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorContains(t, err, "write")
	})
}
