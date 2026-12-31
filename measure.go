package wsstat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
)

// MeasureText establishes a WebSocket connection to target, sends each message in msgs as a text
// frame, reads one response per message, closes the connection, and returns the measured Result
// together with the responses in order. A single message is a one-element slice. Custom headers
// and other settings are supplied via opts (e.g. WithHeaders, WithTimeout). The whole operation
// honors ctx; a nil or already-canceled ctx aborts before dialing.
//
// The response to a message is the next message received, and Result.MessageRTT is the time to
// it. If the server sends messages of its own (a greeting, a notification), one of those can be
// taken for the response. For JSON-RPC requests, use WithMatchRPCID or MeasureJSON.
func MeasureText(
	ctx context.Context, target *url.URL, msgs []string, opts ...Option,
) (*Result, []string, error) {
	ws := New(opts...)
	defer ws.Close()

	if err := ws.DialContext(ctx, target, nil); err != nil {
		return nil, nil, fmt.Errorf("dial: %w", err)
	}

	responses := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		var ids []any
		if ws.matchRPCID {
			ids = rpcRequestIDs([]byte(msg))
		}
		p, err := ws.exchange([]byte(msg), ids)
		if err != nil {
			return nil, nil, fmt.Errorf("read message: %w", err)
		}
		responses = append(responses, string(p))
	}

	ws.Close()
	return ws.ExtractResult(), responses, nil
}

// MeasureJSON behaves like MeasureText but encodes each element of msgs as JSON and decodes each
// response as JSON. Settings are supplied via opts.
//
// The response to a JSON-RPC request is the reply with the same id. Messages received before it
// are skipped and count in neither the responses nor the Result's round trips. If no such reply
// arrives within the timeout (see WithTimeout; WithUnboundedReads lifts it), the error says so
// and wraps context.DeadlineExceeded. An error with a null or missing id, as servers send for
// a request they cannot read, also counts as the reply. A batch is answered by the first message
// that replies to any of its requests.
//
// A JSON-RPC request is an object with a string "method", a string or number "id", and either a
// "jsonrpc" member of "2.0" or "1.0" or, without that member, a "params" array. The response to
// anything else, including a notification or a request with a null id, is the next message
// received.
//
// Response numbers decode as float64, which loses precision beyond 2^53. For exact numbers,
// use MeasureText and decode the responses yourself.
func MeasureJSON(
	ctx context.Context, target *url.URL, msgs []any, opts ...Option,
) (*Result, []any, error) {
	ws := New(opts...)
	defer ws.Close()

	if err := ws.DialContext(ctx, target, nil); err != nil {
		return nil, nil, fmt.Errorf("dial: %w", err)
	}

	responses := make([]any, 0, len(msgs))
	for _, msg := range msgs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		b, err := json.Marshal(msg)
		if err != nil {
			return nil, nil, fmt.Errorf("encode message: %w", err)
		}
		resp, err := decodeRead(ws.exchange(b, rpcRequestIDs(b)))
		if err != nil {
			return nil, nil, fmt.Errorf("read message: %w", err)
		}
		responses = append(responses, resp)
	}

	ws.Close()
	return ws.ExtractResult(), responses, nil
}

// MeasurePing establishes a connection to target, performs count ping/pong round-trips, closes the
// connection, and returns the measured Result. Settings are supplied via opts.
func MeasurePing(
	ctx context.Context, target *url.URL, count int, opts ...Option,
) (*Result, error) {
	if count < 0 {
		return nil, fmt.Errorf("count must be non-negative, got %d", count)
	}
	ws := New(opts...)
	defer ws.Close()

	if err := ws.DialContext(ctx, target, nil); err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}

	for range count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := ws.PingPong(); err != nil {
			return nil, fmt.Errorf("ping: %w", err)
		}
	}

	ws.Close()
	return ws.ExtractResult(), nil
}
