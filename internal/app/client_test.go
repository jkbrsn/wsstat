package app

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseHeaders verifies that parseHeaders correctly handles valid and invalid input.
func TestParseHeaders(t *testing.T) {
	t.Run("valid headers", func(t *testing.T) {
		h, err := parseHeaders([]string{
			"Content-Type: application/json",
			"Authorization: Bearer token",
		})
		require.NoError(t, err)
		assert.Equal(t, "application/json", h.Get("Content-Type"))
		assert.Equal(t, "Bearer token", h.Get("Authorization"))
	})

	t.Run("invalid header", func(t *testing.T) {
		_, err := parseHeaders([]string{"Content-Type"})
		assert.Error(t, err)
	})

	t.Run("empty string", func(t *testing.T) {
		h, err := parseHeaders(nil)
		require.NoError(t, err)
		assert.Len(t, h, 0)
	})
}

// TestFormatPadding ensures the padding helpers behave as expected.
func TestFormatPadding(t *testing.T) {
	d := 5 * time.Millisecond
	assert.Equal(t, "      5ms", formatPadLeft(d))
	assert.Equal(t, "5ms       ", formatPadRight(d))
}

// TestHandleConnectionError checks error message classification.
func TestHandleConnectionError(t *testing.T) {
	tlsErr := errors.New("tls: first record does not look like a TLS handshake")
	msg := handleConnectionError(tlsErr, "wss://example.com").Error()
	assert.Contains(t, msg, "secure WebSocket connection")

	genErr := errors.New("something went wrong")
	msg2 := handleConnectionError(genErr, "ws://example.com").Error()
	assert.NotContains(t, msg2, "secure WebSocket connection")
}

// TestContextEndSendsNormalClosure pins that a stream or ping run ended by its context (Ctrl-C,
// or ping's --deadline) still closes with the closing handshake: the server must see a normal
// closure, not a connection dropped without a Close frame.
func TestContextEndSendsNormalClosure(t *testing.T) {
	stream := func(t *testing.T, ctx context.Context, u *url.URL) {
		c := &Client{mode: ModeStream, textMessages: []string{"start"}, quiet: true}
		require.NoError(t, c.Validate())
		captureOutput(t, c, func() error { return c.StreamSubscription(ctx, u) })
	}
	ping := func(interval time.Duration) func(*testing.T, context.Context, *url.URL) {
		return func(t *testing.T, ctx context.Context, u *url.URL) {
			c := &Client{mode: ModePing, interval: interval}
			require.NoError(t, c.Validate())
			captureOutput(t, c, func() error {
				_, err := c.RunPing(ctx, u)
				return err
			})
		}
	}
	tests := []struct {
		name     string
		run      func(*testing.T, context.Context, *url.URL)
		deadline bool
		runs     int
	}{
		{name: "stream canceled", run: stream},
		// One ping, then idle: the context ends on a quiet connection.
		{name: "ping canceled idle", run: ping(time.Second)},
		{name: "ping deadline", run: ping(time.Second), deadline: true},
		// The cancel, 50ms after connect, lines up with the 10ms ticks, so it often lands
		// while a ping is being written; coder drops a connection whose in-flight write
		// context ends. Repeated to make that overlap near-certain.
		{name: "ping canceled mid-ping", run: ping(10 * time.Millisecond), runs: 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for i := range max(tc.runs, 1) {
				server := newCloseStatusServer(t)
				var ctx context.Context
				var cancel context.CancelFunc
				if tc.deadline {
					ctx, cancel = context.WithTimeout(t.Context(), 200*time.Millisecond)
				} else {
					ctx, cancel = context.WithCancel(t.Context())
					go func() {
						<-server.connected
						time.Sleep(50 * time.Millisecond) // let the client finish its dial
						cancel()
					}()
				}

				tc.run(t, ctx, server.wsURL)
				cancel()
				assert.Equal(t, int(websocket.StatusNormalClosure), server.waitStatus(t),
					"run %d", i)
			}
		})
	}
}
