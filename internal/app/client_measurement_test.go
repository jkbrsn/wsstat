package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMeasureText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(-1)
		ctx := r.Context()

		for {
			msgType, msg, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if err := conn.Write(ctx, msgType, msg); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	t.Run("single text message", func(t *testing.T) {
		client := NewClient(WithTextMessages([]string{"hello"}), WithCount(1))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		result, err := client.measureText(ctx, wsURL, nil)
		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.NotNil(t, result.Result)
		assert.Equal(t, "hello", result.Response)
		assert.Equal(t, 1, result.Result.MessageCount)
	})

	t.Run("multiple text messages", func(t *testing.T) {
		client := NewClient(WithTextMessages([]string{"test"}), WithCount(3))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		result, err := client.measureText(ctx, wsURL, nil)
		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.Equal(t, 3, result.Result.MessageCount)
	})

	t.Run("no messages leaves Response nil", func(t *testing.T) {
		client := NewClient(WithTextMessages([]string{"hello"}), WithCount(0))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		result, err := client.measureText(ctx, wsURL, nil)
		require.NoError(t, err)
		require.NotNil(t, result)
		// No response must render as nothing, not the empty slice literal.
		assert.Nil(t, result.Response)
	})

	t.Run("context cancellation", func(t *testing.T) {
		client := NewClient(WithTextMessages([]string{"test"}), WithCount(1))
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately

		_, err := client.measureText(ctx, wsURL, nil)
		assert.Error(t, err)
	})
}

func TestMeasureJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(-1)
		ctx := r.Context()

		for {
			var msg map[string]any
			if err := wsjson.Read(ctx, conn, &msg); err != nil {
				return
			}
			response := map[string]any{
				"jsonrpc": "2.0",
				"id":      msg["id"],
				"result":  "success",
			}
			if err := wsjson.Write(ctx, conn, response); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	t.Run("single JSON-RPC message", func(t *testing.T) {
		client := NewClient(WithRPCMethod("test_method"), WithCount(1))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		result, err := client.measureJSON(ctx, wsURL, nil)
		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.NotNil(t, result.Result)
		assert.Equal(t, 1, result.Result.MessageCount)

		assert.Equal(t, `{"id":"1","jsonrpc":"2.0","result":"success"}`, result.Response)
	})

	t.Run("multiple JSON-RPC messages", func(t *testing.T) {
		client := NewClient(WithRPCMethod("test_method"), WithCount(5))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		result, err := client.measureJSON(ctx, wsURL, nil)
		require.NoError(t, err)
		assert.Equal(t, 5, result.Result.MessageCount)
	})
}

// TestMeasureJSONSkipsUnrelated greets first and repeats the previous reply before each new one,
// so only distinct ids tell the replies apart.
func TestMeasureJSONSkipsUnrelated(t *testing.T) {
	const delay = 50 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		last := map[string]any{"event": "hello"}
		for {
			if err := wsjson.Write(r.Context(), conn, last); err != nil {
				return
			}
			var msg map[string]any
			if err := wsjson.Read(r.Context(), conn, &msg); err != nil {
				return
			}
			time.Sleep(delay)
			last = map[string]any{"id": msg["id"], "result": "ok"}
			if err := wsjson.Write(r.Context(), conn, last); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	for version, want := range map[string]string{
		"2.0": `{"id":"1","result":"ok"}`, "1.0": `{"id":1,"result":"ok"}`,
	} {
		t.Run(version, func(t *testing.T) {
			client := NewClient(
				WithRPCMethod("m"), WithRPCVersion(version), WithCount(3))
			result, err := client.measureJSON(t.Context(), wsURL, nil)
			require.NoError(t, err)
			assert.Equal(t, want, result.Response)
			assert.Equal(t, 3, result.Result.MessageCount)
			assert.GreaterOrEqual(t, result.Result.MessageRTT, delay)
		})
	}
}

func TestMeasurePing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(-1)
		ctx := r.Context()

		// coder answers incoming pings with a pong automatically inside the read loop,
		// so no manual ping handler is needed.
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	wsURL, err := url.Parse("ws" + strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)

	t.Run("single ping", func(t *testing.T) {
		client := NewClient(WithCount(1))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		result, err := client.measurePing(ctx, wsURL, nil)
		require.NoError(t, err)
		assert.NotNil(t, result)
		assert.NotNil(t, result.Result)
		assert.Nil(t, result.Response)
		assert.Equal(t, 1, result.Result.MessageCount)
	})

	t.Run("multiple pings", func(t *testing.T) {
		client := NewClient(WithCount(3))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		result, err := client.measurePing(ctx, wsURL, nil)
		require.NoError(t, err)
		assert.Equal(t, 3, result.Result.MessageCount)
	})
}

func TestProcessTextResponse(t *testing.T) {
	t.Run("keeps plain text", func(t *testing.T) {
		result, err := processTextResponse("not json", OutputText, "2.0")
		require.NoError(t, err)
		assert.Equal(t, "not json", result)
	})

	t.Run("decodes json rpc", func(t *testing.T) {
		payload := `{"jsonrpc":"2.0","result":"ok"}`
		result, err := processTextResponse(payload, OutputText, "2.0")
		require.NoError(t, err)
		asMap, ok := result.(map[string]any)
		assert.True(t, ok, "expected JSON-RPC response to decode into a map, got %T", result)
		assert.Equal(t, json.RawMessage(`"ok"`), asMap["result"])
	})

	t.Run("respects raw format", func(t *testing.T) {
		payload := `{"jsonrpc":"2.0","result":"ok"}`
		result, err := processTextResponse(payload, OutputRaw, "2.0")
		require.NoError(t, err)
		assert.Equal(t, payload, result)
	})

	t.Run("json format parses like auto", func(t *testing.T) {
		payload := `{"jsonrpc":"2.0","result":"ok"}`
		result, err := processTextResponse(payload, OutputJSON, "2.0")
		require.NoError(t, err)
		asMap, ok := result.(map[string]any)
		assert.True(t, ok, "expected JSON-RPC response to decode into a map, got %T", result)
		assert.Equal(t, json.RawMessage(`"ok"`), asMap["result"])
	})
}

func TestDecodeAsJSONRPC(t *testing.T) {
	t.Run("valid JSON-RPC", func(t *testing.T) {
		input := `{"jsonrpc":"2.0","result":"ok","id":"1"}`
		result, err := decodeAsJSONRPC(input, "2.0")
		require.NoError(t, err)
		assert.Equal(t, "2.0", result["jsonrpc"])
		assert.Equal(t, json.RawMessage(`"ok"`), result["result"])
	})

	t.Run("plain JSON without jsonrpc field", func(t *testing.T) {
		input := `{"result":"ok"}`
		_, err := decodeAsJSONRPC(input, "2.0")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid JSON-RPC version")
	})

	t.Run("invalid JSON", func(t *testing.T) {
		input := `{invalid json`
		_, err := decodeAsJSONRPC(input, "2.0")
		assert.Error(t, err)
	})

	t.Run("empty string", func(t *testing.T) {
		_, err := decodeAsJSONRPC("", "2.0")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not JSON")
	})

	t.Run("plain text", func(t *testing.T) {
		input := "not json at all"
		_, err := decodeAsJSONRPC(input, "2.0")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not JSON")
	})

	t.Run("whitespace trimming", func(t *testing.T) {
		input := `  {"jsonrpc":"2.0","result":"ok"}  `
		result, err := decodeAsJSONRPC(input, "2.0")
		require.NoError(t, err)
		assert.Equal(t, "2.0", result["jsonrpc"])
	})
}
