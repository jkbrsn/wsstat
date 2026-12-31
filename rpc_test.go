package wsstat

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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rpcServer greets each connection, then hands every message received to reply.
func rpcServer(
	t *testing.T, reply func(req string, n int, send func(string) error),
) *url.URL {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		send := func(s string) error {
			return conn.Write(context.Background(), websocket.MessageText, []byte(s))
		}
		_ = send(`{"event":"status","status":"online"}`)
		for n := 0; ; n++ {
			_, p, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			reply(string(p), n, send)
		}
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse("ws" + strings.TrimPrefix(srv.URL, "http"))
	require.NoError(t, err)
	return u
}

func TestMeasureJSONMatchesReplyID(t *testing.T) {
	t.Parallel()
	const delay = 100 * time.Millisecond
	target := rpcServer(t, func(_ string, n int, send func(string) error) {
		replies := []string{
			`{"jsonrpc":"2.0","id":1,"result":"a"}`,
			`{"jsonrpc":"2.0","id":2,"error":{"code":-32601,"message":"b"}}`,
			`{"jsonrpc":"2.0","id":3,"result":"c"}`,
		}
		// Out of order: the other requests' replies, stale or early, come first.
		for i, r := range replies {
			if i != n {
				_ = send(r)
			}
		}
		_ = send("not json")
		time.Sleep(delay)
		_ = send(replies[n])
	})

	req := func(id int) any { return map[string]any{"jsonrpc": "2.0", "id": id, "method": "m"} }
	result, responses, err := MeasureJSON(t.Context(), target, []any{req(1), req(2), req(3)})
	require.NoError(t, err)
	require.Len(t, responses, 3)
	for i, r := range responses {
		assert.InDelta(t, i+1, r.(map[string]any)["id"], 0)
	}
	assert.Equal(t, 3, result.MessageCount)
	assert.GreaterOrEqual(t, result.MessageRTT, delay)
	assert.GreaterOrEqual(t, result.FirstMessageResponse, result.WSHandshakeDone+delay)
}

func TestMeasureTextMatchRPCID(t *testing.T) {
	t.Parallel()
	const req, reply = `{"id":"x","method":"m","params":[]}`, `{"id":"x","result":1.0}`
	target := rpcServer(t, func(_ string, _ int, send func(string) error) {
		_ = send(reply)
	})

	_, responses, err := MeasureText(t.Context(), target, []string{req}, WithMatchRPCID())
	require.NoError(t, err)
	assert.Equal(t, []string{reply}, responses)

	// Without the option, or for a message with no id to match, the next message is the response.
	const greeting = `{"event":"status","status":"online"}`
	_, responses, err = MeasureText(t.Context(), target, []string{req})
	require.NoError(t, err)
	assert.Equal(t, []string{greeting}, responses)
	_, responses, err = MeasureText(t.Context(), target, []string{"hi"}, WithMatchRPCID())
	require.NoError(t, err)
	assert.Equal(t, []string{greeting}, responses)
}

// TestMeasureJSONReusedID has the server duplicate its first reply, so the copy is already there
// when the second request goes out with the same id.
func TestMeasureJSONReusedID(t *testing.T) {
	t.Parallel()
	target := rpcServer(t, func(_ string, n int, send func(string) error) {
		if n == 0 {
			_ = send(`{"id":1,"result":"first"}`)
			_ = send(`{"id":1,"result":"duplicate"}`)
			return
		}
		_ = send(`{"id":1,"result":"second"}`)
	})
	ws := New()
	defer ws.Close()
	require.NoError(t, ws.DialContext(t.Context(), target, nil))
	req := []byte(`{"jsonrpc":"2.0","id":1,"method":"m"}`)

	_, err := ws.exchange(req, rpcRequestIDs(req))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(ws.readChan) == 1 },
		time.Second, time.Millisecond)
	p, err := ws.exchange(req, rpcRequestIDs(req))
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":1,"result":"second"}`, string(p))
}

func TestMeasureJSONNoMatchingReply(t *testing.T) {
	t.Parallel()
	const timeout = 300 * time.Millisecond
	cases := map[string]func(string, int, func(string) error){
		"silent": func(string, int, func(string) error) {},
		// Each frame restarts the read pump's own timeout, so only the overall bound ends this.
		"chatty": func(_ string, _ int, send func(string) error) {
			for send(`{"jsonrpc":"2.0","method":"tick"}`) == nil {
				time.Sleep(10 * time.Millisecond)
			}
		},
	}
	for name, reply := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			target := rpcServer(t, reply)
			start := time.Now()
			_, _, err := MeasureJSON(t.Context(), target,
				[]any{json.RawMessage(`{"jsonrpc":"2.0","id":"7","method":"m"}`)},
				WithTimeout(timeout), WithCloseGrace(50*time.Millisecond))
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.ErrorContains(t, err, `no reply with id "7" within 300ms`)
			assert.Less(t, time.Since(start), 1500*time.Millisecond)
		})
	}
}

func TestMeasureJSONEncodeError(t *testing.T) {
	t.Parallel()
	_, _, err := MeasureJSON(t.Context(), echoServerAddrWs, []any{make(chan int)})
	assert.ErrorContains(t, err, "encode message")
}

func TestIsRPCReply(t *testing.T) {
	t.Parallel()
	const (
		v2    = `{"jsonrpc":"2.0","method":"m","id":`
		big   = `9007199254740993`
		batch = `[` + v2 + `1},` + v2 + `2}]`
		v1    = `{"id":1,"method":"m","params":[]}`
	)
	cases := []struct {
		name, req, frame string
		matchable, want  bool
	}{
		{"number", v2 + `1}`, `{"id":1,"result":0}`, true, true},
		{"equal number, other spelling", v2 + `1}`, `{"id":1.0,"result":0}`, true, true},
		{"string is not number", v2 + `"1"}`, `{"id":1,"result":0}`, true, false},
		{"escaped string", v2 + `"ab"}`, `{"id":"\u0061b","result":0}`, true, true},
		{"big ids differ", v2 + big + `}`, `{"id":9007199254740992,"result":0}`, true, false},
		{"big ids equal", v2 + big + `}`, `{"id":` + big + `,"result":0}`, true, true},
		{"no id in frame", v2 + `1}`, `{"result":0}`, true, false},
		{"error without readable id", v2 + `1}`, `{"id":null,"error":{"code":-32700}}`, true, true},
		{"error without id", v2 + `1}`, `{"error":{"code":-32600}}`, true, true},
		{"error with invalid id", v2 + `1}`, `{"id":false,"error":{"code":1}}`, true, false},
		{"reply naming the method", v2 + `1}`, `{"id":1,"method":"m","result":0}`, true, true},
		{"null id, no error", v2 + `1}`, `{"id":null,"result":0}`, true, false},
		{"peer's own request", v2 + `1}`, `{"jsonrpc":"2.0","method":"ping","id":1}`, true, false},
		{"echo", v2 + `1}`, v2 + `1}`, true, true},
		{"batch", batch, `[{"id":2,"result":0},{"id":1,"result":0}]`, true, true},
		{"other batch", `[` + v2 + `1}]`, `[{"id":2,"result":0}, 3]`, true, false},
		{"1.0 request", v1, `{"id":1,"result":0,"error":null}`, true, true},
		{"null id", v2 + `null}`, "", false, false},
		{"notification", `{"jsonrpc":"2.0","method":"m"}`, "", false, false},
		{"not JSON-RPC", `{"id":1,"method":"m"}`, "", false, false},
		{"other version", `{"jsonrpc":false,"id":1,"method":"m"}`, "", false, false},
		{"not an object", `1`, "", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ids := rpcRequestIDs([]byte(tc.req))
			require.Equal(t, tc.matchable, len(ids) > 0)
			if tc.matchable {
				assert.Equal(t, tc.want, isRPCReply([]byte(tc.frame), []byte(tc.req), ids))
			}
		})
	}
}
