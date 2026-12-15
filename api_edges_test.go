package wsstat

import (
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
	})
}
