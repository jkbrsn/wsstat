package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jkbrsn/wsstat/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubscriptionJSONOutput(t *testing.T) {
	t.Run("message metadata", func(t *testing.T) {
		client := &Client{output: OutputJSON}
		msg := wsstat.SubscriptionMessage{
			MessageType: wsstat.TextMessage,
			Data:        []byte(`{"foo":"bar"}`),
			Received:    time.Unix(0, 0).UTC(),
			Size:        len(`{"foo":"bar"}`),
		}
		output := captureOutput(t, client, func() error {
			return client.printSubscriptionMessage(5, msg)
		})
		payload := decodeJSONLine(t, output)
		assert.Equal(t, "subscription_message", payload["type"])
		assert.EqualValues(t, 5, payload["index"])
		assert.Equal(t, msg.Received.Format(time.RFC3339Nano), payload["timestamp"])
		assert.EqualValues(t, msg.Size, payload["size"])
		assert.Equal(t, "text", payload["message_type"])
		inner := asMap(t, payload["payload"])
		assert.Equal(t, "bar", inner["foo"])
	})

	t.Run("schema stable under quiet", func(t *testing.T) {
		// JSON envelopes carry the same fields regardless of verbosity: quiet must
		// not drop metadata, so downstream parsers see a stable schema.
		client := &Client{output: OutputJSON, quiet: true}
		msg := wsstat.SubscriptionMessage{
			MessageType: wsstat.TextMessage,
			Data:        []byte("plain"),
			Received:    time.Unix(0, 0).UTC(),
			Size:        len("plain"),
		}
		output := captureOutput(t, client, func() error {
			return client.printSubscriptionMessage(1, msg)
		})
		payload := decodeJSONLine(t, output)
		assert.Equal(t, "subscription_message", payload["type"])
		assert.EqualValues(t, 1, payload["index"])
		assert.Equal(t, msg.Received.Format(time.RFC3339Nano), payload["timestamp"])
		assert.EqualValues(t, msg.Size, payload["size"])
		assert.Equal(t, "text", payload["message_type"])
		assert.Equal(t, "plain", payload["payload"])
	})

	t.Run("summary", func(t *testing.T) {
		res := sampleResult(t)
		res.MessageCount = 3
		res.SubscriptionFirstEvent = 50 * time.Millisecond
		res.SubscriptionLastEvent = 150 * time.Millisecond
		res.Subscriptions = map[string]wsstat.SubscriptionStats{
			"alpha": {
				FirstEvent:       40 * time.Millisecond,
				LastEvent:        140 * time.Millisecond,
				MessageCount:     2,
				ByteCount:        64,
				MeanInterArrival: 20 * time.Millisecond,
			},
		}
		client := &Client{output: OutputJSON}
		output := captureOutput(t, client, func() error {
			return client.printSubscriptionSummary(res.URL, res)
		})
		payload := decodeJSONLine(t, output)
		assert.Equal(t, "subscription_summary", payload["type"])
		assert.EqualValues(t, res.MessageCount, payload["total_messages"])
		assert.EqualValues(t, res.SubscriptionFirstEvent.Milliseconds(), payload["first_event_ms"])
		subs := asSlice(t, payload["subscriptions"])
		require.Len(t, subs, 1)
		entry := asMap(t, subs[0])
		assert.Equal(t, "alpha", entry["id"])
		assert.EqualValues(t, res.Subscriptions["alpha"].MessageCount, entry["messages"])
		assert.EqualValues(t, res.Subscriptions["alpha"].ByteCount, entry["bytes"])
		assert.EqualValues(t, res.Subscriptions["alpha"].MeanInterArrival.Milliseconds(),
			entry["mean_inter_arrival_ms"])
	})
}

func TestStreamSubscriptionRespectsCount(t *testing.T) {
	t.Parallel()

	server := newSubscriptionTestServer(t)
	defer server.cleanup()

	c := &Client{
		count:        2,
		mode:         ModeStream,
		textMessages: []string{"start"},
		quiet:        true,
	}
	require.NoError(t, c.Validate())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- c.StreamSubscription(ctx, server.wsURL)
	}()

	server.waitReady(t)
	server.events <- "event-1"
	server.events <- "event-2"

	require.NoError(t, <-errCh)
}

func TestStreamSubscriptionSendsMessagesInOrder(t *testing.T) {
	t.Parallel()

	server := newConversationTestServer(t)
	defer server.cleanup()

	c := &Client{
		count:        3,
		mode:         ModeStream,
		textMessages: []string{"subscribe", "resubscribe", "unsubscribe"},
		sendDelay:    10 * time.Millisecond,
		quiet:        true,
	}
	require.NoError(t, c.Validate())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- c.StreamSubscription(ctx, server.wsURL)
	}()
	require.NoError(t, <-errCh, "stream should exit after receiving one ack per send")

	for _, want := range []string{"subscribe", "resubscribe", "unsubscribe"} {
		select {
		case got := <-server.received:
			assert.Equal(t, want, got)
		default:
			t.Fatalf("server did not receive %q", want)
		}
	}
}

func TestPendingSends(t *testing.T) {
	t.Parallel()

	assert.Nil(t, (&Client{}).pendingSends())
	assert.Nil(t, (&Client{textMessages: []string{"only"}}).pendingSends())
	assert.Equal(t, []string{"b", "c"},
		(&Client{textMessages: []string{"a", "b", "c"}}).pendingSends())
}

func TestStreamSubscriptionUnlimitedRequiresCancel(t *testing.T) {
	t.Parallel()

	server := newSubscriptionTestServer(t)
	defer server.cleanup()

	c := &Client{
		mode:         ModeStream,
		textMessages: []string{"start"},
		quiet:        true,
	}
	require.NoError(t, c.Validate())
	ctx, cancel := context.WithCancel(t.Context())

	errCh := make(chan error, 1)
	go func() {
		errCh <- c.StreamSubscription(ctx, server.wsURL)
	}()

	server.waitReady(t)
	server.events <- "event-1"
	server.events <- "event-2"

	select {
	case err := <-errCh:
		t.Fatalf("subscription returned before cancellation: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("subscription did not exit after cancellation")
	}
}

func TestPrintSubscriptionMessageLevels(t *testing.T) {
	msg := wsstat.SubscriptionMessage{
		Data:     []byte("{\"foo\":\"bar\"}"),
		Received: time.Date(2024, 1, 2, 3, 4, 5, 6, time.UTC),
		Size:     17,
	}

	t.Run("default level", func(t *testing.T) {
		c := &Client{}
		output := captureOutput(t, c, func() error {
			return c.printSubscriptionMessage(3, msg)
		})
		assert.Contains(t, output, "[0003 @ 2024-01-02T03:04:05.000000006Z]")
		assert.NotContains(t, output, "bytes")
		assert.Contains(t, output, "\"foo\": \"bar\"")
	})

	t.Run("verbose level", func(t *testing.T) {
		c := &Client{verbosityLevel: 1}
		output := captureOutput(t, c, func() error {
			return c.printSubscriptionMessage(3, msg)
		})
		assert.Contains(t, output, "[0003 @ 2024-01-02T03:04:05.000000006Z]")
		assert.Contains(t, output, "17 bytes")
		assert.Contains(t, output, "\"foo\": \"bar\"")
	})
}

func TestPrintSubscriptionMessageRaw(t *testing.T) {
	// Raw writes payload bytes verbatim: no label, no added newline, undelimited.
	msg := wsstat.SubscriptionMessage{Data: []byte("raw"), Received: time.Now()}
	c := &Client{output: OutputRaw}

	output := captureOutput(t, c, func() error {
		return c.printSubscriptionMessage(1, msg)
	})
	assert.Equal(t, "raw", output)
}

func TestPrintSubscriptionMessageRawBinary(t *testing.T) {
	// Binary payloads must pass through uncorrupted (no injected delimiter).
	data := []byte{0x00, 0x01, 0xff, 0x0a, 0x42}
	msg := wsstat.SubscriptionMessage{
		MessageType: wsstat.BinaryMessage,
		Data:        data,
		Received:    time.Now(),
	}
	c := &Client{output: OutputRaw}

	output := captureOutput(t, c, func() error {
		return c.printSubscriptionMessage(1, msg)
	})
	assert.Equal(t, string(data), output)
}

func TestStreamSubscriptionRawIsByteClean(t *testing.T) {
	// Raw stream output must be verbatim payload bytes only: no "Streaming
	// subscription events" header, no summary block, no inter-frame newlines.
	// Runs non-quiet so the human-chrome paths are exercised and proven inert.
	server := newSubscriptionTestServer(t)
	defer server.cleanup()

	c := &Client{
		count:        2,
		mode:         ModeStream,
		output:       OutputRaw,
		textMessages: []string{"start"},
	}
	require.NoError(t, c.Validate())

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	output := captureOutput(t, c, func() error {
		errCh := make(chan error, 1)
		go func() { errCh <- c.StreamSubscription(ctx, server.wsURL) }()
		server.waitReady(t)
		server.events <- "event-1"
		server.events <- "event-2"
		return <-errCh
	})

	assert.Equal(t, "event-1event-2", output)
}

// newBurstCloseServer starts a WebSocket server that reads the client's initial subscribe
// payload, writes every frame in frames back-to-back with no pacing, then closes normally. It
// drives the race between the core closing the subscription's update buffer and closing Done.
func newBurstCloseServer(t *testing.T, frames []string) *url.URL {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(-1)
		ctx := r.Context()

		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		for _, f := range frames {
			if err := conn.Write(ctx, websocket.MessageText, []byte(f)); err != nil {
				return
			}
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}))
	t.Cleanup(server.Close)

	u, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)
	return u
}

// TestStreamSubscriptionDrainsBufferOnServerClose asserts every frame the server sent is emitted,
// not just the ones the loop's select happened to pick before observing Done. The core closes the
// update buffer before closing Done, so both cases go ready together and a uniform-random select
// loses whatever it skips. The test forces that state deterministically rather than racing the
// scheduler: it waits for Done and confirms every frame is already buffered before starting the
// consumer loop, so a "return on Done" loop fails with ~1-in-2^frameCount odds of a false pass.
func TestStreamSubscriptionDrainsBufferOnServerClose(t *testing.T) {
	t.Parallel()
	const frameCount = 20
	frames := make([]string, frameCount)
	for i := range frames {
		frames[i] = fmt.Sprintf("frame-%02d", i)
	}
	target := newBurstCloseServer(t, frames)

	c := &Client{
		mode:         ModeStream,
		output:       OutputRaw,
		textMessages: []string{"start"},
		buffer:       64,
	}
	require.NoError(t, c.Validate())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	wsClient, subscription, err := c.openSubscription(ctx, target)
	require.NoError(t, err)
	defer wsClient.Close()

	select {
	case <-subscription.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("subscription did not finalize before timeout")
	}
	require.EqualValues(t, frameCount, subscription.MessageCount(),
		"every frame must have been delivered into the buffer before the consumer loop starts")

	output := captureOutput(t, c, func() error {
		return c.runSubscriptionLoop(ctx, wsClient, subscription, target)
	})

	// Raw output is verbatim payload bytes with no delimiters (see
	// TestStreamSubscriptionRawIsByteClean), so an exact match against the concatenated frames
	// catches any drop, duplication, or reordering, not just a partial loss.
	assert.Equal(t, strings.Join(frames, ""), output)
}

func TestPrintSubscriptionMessageCompact(t *testing.T) {
	msg := wsstat.SubscriptionMessage{
		Data:     []byte("{\n  \"foo\": \"bar\",\n  \"n\": 1\n}"),
		Received: time.Date(2024, 1, 2, 3, 4, 5, 6, time.UTC),
		Size:     27,
	}

	t.Run("default level is one line", func(t *testing.T) {
		c := &Client{body: BodyCompact}
		output := captureOutput(t, c, func() error {
			return c.printSubscriptionMessage(3, msg)
		})
		assert.Equal(t,
			"[0003 @ 2024-01-02T03:04:05.000000006Z] {\"foo\":\"bar\",\"n\":1}\n",
			output)
		assert.Equal(t, 1, strings.Count(output, "\n"))
	})

	t.Run("verbose level collapses to one line with byte count", func(t *testing.T) {
		c := &Client{body: BodyCompact, verbosityLevel: 1}
		output := captureOutput(t, c, func() error {
			return c.printSubscriptionMessage(3, msg)
		})
		assert.Equal(t,
			"[0003 @ 2024-01-02T03:04:05.000000006Z] 27 bytes {\"foo\":\"bar\",\"n\":1}\n",
			output)
		assert.Equal(t, 1, strings.Count(output, "\n"))
	})

	t.Run("non-JSON payload falls back to raw bytes", func(t *testing.T) {
		c := &Client{body: BodyCompact}
		plain := wsstat.SubscriptionMessage{Data: []byte("hello"), Received: msg.Received}
		output := captureOutput(t, c, func() error {
			return c.printSubscriptionMessage(1, plain)
		})
		assert.Equal(t, "[0001 @ 2024-01-02T03:04:05.000000006Z] hello\n", output)
	})
}

func TestOpenSubscription(t *testing.T) {
	server := newSubscriptionTestServer(t)
	defer server.cleanup()

	t.Run("successful connection", func(t *testing.T) {
		client := NewClient(WithTextMessages([]string{"start"}))
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		ws, sub, err := client.openSubscription(ctx, server.wsURL)
		require.NoError(t, err)
		require.NotNil(t, ws)
		require.NotNil(t, sub)

		sub.Cancel()
		<-sub.Done()
		ws.Close()
	})

	t.Run("with custom headers", func(t *testing.T) {
		client := NewClient(
			WithTextMessages([]string{"start"}),
			WithHeaders([]string{"X-Custom: value"}),
		)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		ws, sub, err := client.openSubscription(ctx, server.wsURL)
		require.NoError(t, err)
		require.NotNil(t, ws)
		require.NotNil(t, sub)

		sub.Cancel()
		<-sub.Done()
		ws.Close()
	})

	t.Run("with buffer size", func(t *testing.T) {
		client := NewClient(
			WithTextMessages([]string{"start"}),
			WithBuffer(100),
		)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		ws, sub, err := client.openSubscription(ctx, server.wsURL)
		require.NoError(t, err)
		require.NotNil(t, ws)
		require.NotNil(t, sub)

		sub.Cancel()
		<-sub.Done()
		ws.Close()
	})
}

func TestSubscriptionPayload(t *testing.T) {
	t.Run("text message", func(t *testing.T) {
		client := NewClient(WithTextMessages([]string{"hello"}))
		msgType, payload, err := client.subscriptionPayload()
		require.NoError(t, err)
		assert.Equal(t, wsstat.TextMessage, msgType)
		assert.Equal(t, []byte("hello"), payload)
	})

	t.Run("JSON-RPC message", func(t *testing.T) {
		client := NewClient(WithRPCMethod("test_method"))
		msgType, payload, err := client.subscriptionPayload()
		require.NoError(t, err)
		assert.Equal(t, wsstat.TextMessage, msgType)

		var decoded map[string]any
		require.NoError(t, json.Unmarshal(payload, &decoded))
		assert.Equal(t, "test_method", decoded["method"])
		assert.Equal(t, "1", decoded["id"])
		assert.Equal(t, "2.0", decoded["jsonrpc"])
	})

	t.Run("empty payload", func(t *testing.T) {
		client := NewClient()
		msgType, payload, err := client.subscriptionPayload()
		require.NoError(t, err)
		assert.Equal(t, wsstat.TextMessage, msgType)
		assert.Nil(t, payload)
	})

	t.Run("text takes precedence over rpc", func(t *testing.T) {
		client := &Client{textMessages: []string{"text"}, rpcMethod: "method"}
		msgType, payload, err := client.subscriptionPayload()
		require.NoError(t, err)
		assert.Equal(t, wsstat.TextMessage, msgType)
		assert.Equal(t, []byte("text"), payload)
	})
}

// TestStreamSubscriptionInterruptIsNotFailure pins that a canceled context ends the stream
// without an error even when fewer than count frames arrived: the caller chose to stop.
func TestStreamSubscriptionInterruptIsNotFailure(t *testing.T) {
	server := newSubscriptionTestServer(t)
	defer server.cleanup()

	c := NewClient(WithTextMessages([]string{"start"}), WithCount(5), WithOutput(OutputRaw))
	require.NoError(t, c.Validate())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	captureOutput(t, c, func() error {
		errCh := make(chan error, 1)
		go func() { errCh <- c.StreamSubscription(ctx, server.wsURL) }()
		server.waitReady(t)
		cancel()
		return <-errCh
	})
}

// TestStreamSubscriptionSummaryWriteError pins that a failed write of the final JSON summary
// fails the run, so a truncated NDJSON stream cannot exit 0. The server sends no frames, so
// the summary is the only record written.
func TestStreamSubscriptionSummaryWriteError(t *testing.T) {
	target := newBurstCloseServer(t, nil)
	c := NewClient(
		WithMode(ModeStream), WithCount(0), WithTextMessages([]string{"start"}),
		WithOutput(OutputJSON), WithStdout(failWriter{}))
	require.NoError(t, c.Validate())

	err := c.StreamSubscription(t.Context(), target)
	require.ErrorIs(t, err, errWriteFailed)
	assert.Contains(t, err.Error(), "failed to write JSON output")
}

// newAbruptCloseServer starts a WebSocket server that reads the client's subscribe frame,
// writes frames, then drops the TCP connection without a close frame.
func newAbruptCloseServer(t *testing.T, frames []string) *url.URL {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		for _, f := range frames {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(f)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	u, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)
	return u
}

// streamRecordTypes runs a JSON stream against target and returns the record types in order,
// plus the subscription_error record if one was emitted.
func streamRecordTypes(t *testing.T, target *url.URL) ([]string, map[string]any) {
	t.Helper()
	c := NewClient(WithMode(ModeStream), WithCount(0),
		WithTextMessages([]string{"start"}), WithOutput(OutputJSON))
	require.NoError(t, c.Validate())

	output := captureOutput(t, c, func() error {
		_ = c.StreamSubscription(t.Context(), target) // exit contract is covered elsewhere
		return nil
	})
	var types []string
	var errRec map[string]any
	for line := range strings.Lines(output) {
		rec := decodeJSONLine(t, line)
		typ, ok := rec["type"].(string)
		require.True(t, ok, "record without a string type: %q", line)
		types = append(types, typ)
		if typ == "subscription_error" {
			errRec = rec
		}
	}
	return types, errRec
}

// TestStreamSubscriptionErrorRecord pins where per-frame subscription errors go: a
// subscription_error record on stdout under -o json, so the NDJSON stream is complete, and
// stderr (never stdout) in text mode. A normal close is not reported as an error record.
func TestStreamSubscriptionErrorRecord(t *testing.T) {
	t.Run("json abrupt close", func(t *testing.T) {
		types, errRec := streamRecordTypes(t, newAbruptCloseServer(t, []string{"frame"}))
		assert.Equal(t,
			[]string{"subscription_message", "subscription_error", "subscription_summary"}, types)
		require.NotNil(t, errRec)
		assert.Equal(t, JSONSchemaVersion, errRec["schema_version"])
		assert.Contains(t, errRec["error"], "EOF")
		assert.NotEmpty(t, errRec["timestamp"])
	})

	t.Run("json normal close has no error record", func(t *testing.T) {
		types, _ := streamRecordTypes(t, newBurstCloseServer(t, []string{"frame"}))
		assert.Equal(t, []string{"subscription_message", "subscription_summary"}, types)
	})

	t.Run("text keeps errors off stdout", func(t *testing.T) {
		target := newAbruptCloseServer(t, []string{"frame"})
		c := NewClient(WithMode(ModeStream), WithCount(0),
			WithTextMessages([]string{"start"}), WithColorMode("never"))
		require.NoError(t, c.Validate())

		output := captureOutput(t, c, func() error {
			_ = c.StreamSubscription(t.Context(), target) // abrupt close: exit contract error
			return nil
		})
		assert.Contains(t, output, "frame")
		assert.NotContains(t, output, "subscription error")
	})

	t.Run("text normal close prints no stderr error", func(t *testing.T) {
		target := newBurstCloseServer(t, []string{"frame"})
		var stderr bytes.Buffer
		c := NewClient(WithMode(ModeStream), WithCount(0),
			WithTextMessages([]string{"start"}), WithColorMode("never"), WithStderr(&stderr))
		require.NoError(t, c.Validate())

		captureOutput(t, c, func() error {
			return c.StreamSubscription(t.Context(), target)
		})
		assert.NotContains(t, stderr.String(), "subscription error")
	})
}

// TestStreamSubscriptionSummaryReportsDropped fills a one-slot buffer before the consumer loop
// starts, so the core drops frames, and checks that the summary reports the loss in JSON and
// text. A zero count stays out of both.
func TestStreamSubscriptionSummaryReportsDropped(t *testing.T) {
	frames := make([]string, 10)
	for i := range frames {
		frames[i] = fmt.Sprintf("frame-%d", i)
	}

	run := func(t *testing.T, output Output, buffer int) (string, uint64) {
		t.Helper()
		target := newBurstCloseServer(t, frames)
		c := NewClient(WithMode(ModeStream), WithCount(0), WithTextMessages([]string{"start"}),
			WithOutput(output), WithBuffer(buffer), WithColorMode("never"))
		require.NoError(t, c.Validate())

		wsClient, subscription, err := c.openSubscription(t.Context(), target)
		require.NoError(t, err)
		defer wsClient.Close()
		select {
		case <-subscription.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("subscription did not finalize before timeout")
		}
		out := captureOutput(t, c, func() error {
			return c.runSubscriptionLoop(t.Context(), wsClient, subscription, target)
		})
		return out, subscription.Dropped()
	}

	lastLine := func(out string) map[string]any {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		return decodeJSONLine(t, lines[len(lines)-1])
	}

	t.Run("json", func(t *testing.T) {
		out, dropped := run(t, OutputJSON, 1)
		require.NotZero(t, dropped)
		summary := lastLine(out)
		require.Equal(t, "subscription_summary", summary["type"])
		entry := asMap(t, asSlice(t, summary["subscriptions"])[0])
		assert.EqualValues(t, dropped, entry["dropped"])
	})

	t.Run("json without drops omits the field", func(t *testing.T) {
		out, dropped := run(t, OutputJSON, 64)
		require.Zero(t, dropped)
		entry := asMap(t, asSlice(t, lastLine(out)["subscriptions"])[0])
		assert.NotContains(t, entry, "dropped")
	})

	t.Run("text", func(t *testing.T) {
		out, dropped := run(t, OutputText, 1)
		require.NotZero(t, dropped)
		assert.Contains(t, out, fmt.Sprintf("Dropped (buffer full): %d\n", dropped))
	})

	t.Run("text without drops omits the line", func(t *testing.T) {
		out, _ := run(t, OutputText, 64)
		assert.NotContains(t, out, "Dropped")
	})
}

// TestPrintSubscriptionStatsDroppedRows checks the per-id rows used for multi-subscription
// results: a row carries its drop count only when frames were dropped.
func TestPrintSubscriptionStatsDroppedRows(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	NewClient(WithStdout(&out)).printSubscriptionStats(map[string]wsstat.SubscriptionStats{
		"a": {MessageCount: 2, ByteCount: 10, Dropped: 3},
		"b": {MessageCount: 1, ByteCount: 5},
	})
	assert.Equal(t, "  a: 2 msgs, 10 bytes, 3 dropped\n  b: 1 msgs, 5 bytes\n", out.String())
}

// TestPrintSubscriptionStatsClose checks that a normal or going-away close renders as a clean
// end, while other errors keep the error label.
func TestPrintSubscriptionStatsClose(t *testing.T) {
	t.Parallel()
	closeErr := func(c websocket.StatusCode, reason string) error {
		return fmt.Errorf("failed to get reader: %w", websocket.CloseError{Code: c, Reason: reason})
	}
	cases := []struct {
		name string
		err  error
		flat string
		row  string
	}{
		{"normal", closeErr(websocket.StatusNormalClosure, ""),
			"  Closed: 1000 (normal)\n", "(closed: 1000 (normal))"},
		{"going away with reason", closeErr(websocket.StatusGoingAway, "restarting"),
			"  Closed: 1001 (going away): restarting\n", "(closed: 1001 (going away): restarting)"},
		{"policy", closeErr(websocket.StatusPolicyViolation, ""),
			"  Error: failed to get reader: ", "(error: failed to get reader: "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			subs := map[string]wsstat.SubscriptionStats{"a": {Error: tc.err}}
			NewClient(WithStdout(&out)).printSubscriptionStats(subs)
			assert.True(t, strings.HasPrefix(out.String(), tc.flat), out.String())

			out.Reset()
			subs["b"] = wsstat.SubscriptionStats{}
			NewClient(WithStdout(&out)).printSubscriptionStats(subs)
			assert.Contains(t, out.String(), "  a: 0 msgs, 0 bytes "+tc.row)
		})
	}
}

// TestStreamEndErr pins the stream end classification. Once the count is met the final error
// is ignored: the loop's own Cancel races whatever the connection does next.
func TestStreamEndErr(t *testing.T) {
	normal := websocket.CloseError{Code: websocket.StatusNormalClosure}
	goingAway := websocket.CloseError{Code: websocket.StatusGoingAway}
	policy := websocket.CloseError{Code: websocket.StatusPolicyViolation}
	cases := []struct {
		name  string
		limit int
		got   int
		final error
		want  string
	}{
		{"count met, canceled", 2, 2, context.Canceled, ""},
		{"count met, EOF", 2, 2, io.EOF, ""},
		{"count met, nil", 2, 2, nil, ""},
		{"unbounded, normal close", 0, 3, normal, ""},
		{"unbounded, going away", 0, 3, goingAway, ""},
		{"unbounded, policy close", 0, 3, policy, "stream ended: "},
		{"unbounded, EOF", 0, 3, io.EOF, "stream ended: EOF"},
		{"short, normal close", 5, 3, normal, "stream ended after 3 of 5 messages"},
		{"short, EOF", 5, 3, io.EOF, "stream ended after 3 of 5 messages: EOF"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := streamEndErr(tc.limit, tc.got, tc.final)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestStreamSubscriptionOnce pins --once: one event, no streaming banner, and no header at all
// under -q.
func TestStreamSubscriptionOnce(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, quiet bool) string {
		t.Helper()
		target := newBurstCloseServer(t, []string{"a", "b"})
		var out bytes.Buffer
		c := NewClient(WithMode(ModeStream), WithStreamOnce(true), WithQuiet(quiet),
			WithTextMessages([]string{"start"}), WithColorMode("never"), WithStdout(&out))
		require.NoError(t, c.Validate())
		require.NoError(t, c.StreamSubscription(t.Context(), target))
		return out.String()
	}

	t.Run("text", func(t *testing.T) {
		t.Parallel()
		out := run(t, false)
		assert.NotContains(t, out, "Streaming subscription events")
		assert.Contains(t, out, "] a\n")
		assert.NotContains(t, out, "] b\n")
	})

	t.Run("quiet", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, "a\n", run(t, true))
	})
}

// TestFinishSubscriptionWriteError pins that a write failure while draining buffered frames is
// reported once: finishSubscription stops there instead of also printing the summary, whose
// write would fail with the same recorded error.
func TestFinishSubscriptionWriteError(t *testing.T) {
	t.Parallel()
	for _, out := range []Output{OutputText, OutputJSON} {
		t.Run(string(out), func(t *testing.T) {
			t.Parallel()
			target := newBurstCloseServer(t, []string{"a", "b"})
			c := NewClient(WithMode(ModeStream), WithOutput(out),
				WithTextMessages([]string{"start"}), WithStdout(failWriter{}))
			require.NoError(t, c.Validate())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			wsClient, subscription, err := c.openSubscription(ctx, target)
			require.NoError(t, err)
			defer wsClient.Close()
			select {
			case <-subscription.Done():
			case <-ctx.Done():
				t.Fatal("subscription did not finalize before timeout")
			}

			err = c.finishSubscription(ctx, wsClient, subscription, target, 0, 0)
			require.ErrorIs(t, err, errWriteFailed)
			assert.Equal(t, 1, strings.Count(err.Error(), errWriteFailed.Error()), err.Error())
		})
	}
}

// TestPeriodicSummaryQuiet pins that -q suppresses the whole --summary-interval tick, including
// the blank separator line that follows a printed summary.
func TestPeriodicSummaryQuiet(t *testing.T) {
	t.Parallel()
	target := newBurstCloseServer(t, nil)
	c := NewClient(WithMode(ModeStream), WithQuiet(true), WithTextMessages([]string{"start"}),
		WithSummaryInterval(time.Second))
	require.NoError(t, c.Validate())

	wsClient, subscription, err := c.openSubscription(t.Context(), target)
	require.NoError(t, err)
	defer wsClient.Close()
	defer subscription.Cancel()

	out := captureOutput(t, c, func() error { return c.periodicSummary(wsClient, target) })
	assert.Empty(t, out)
}
