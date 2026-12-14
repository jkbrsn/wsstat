package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// burstCloseServer starts a WebSocket server that reads the client's first frame, writes
// frames text frames back-to-back, then ends the connection: with a normal close frame, or
// when abrupt is true by dropping the TCP connection without one. Torn down via t.Cleanup.
//
//revive:disable-next-line:flag-parameter test-server behavior toggle
func burstCloseServer(t *testing.T, frames int, abrupt bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx := r.Context()
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		for i := range frames {
			msg := fmt.Sprintf("frame-%d", i+1)
			if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
				return
			}
		}
		if abrupt {
			return // deferred CloseNow drops the connection without a close frame
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// runCaptured runs a CLI run function with stdout captured, and maps its error to the process
// exit code main would use. The pipe is drained concurrently so large output cannot block.
func runCaptured(t *testing.T, run func([]string) error, args []string) (int, string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	defer func() { os.Stdout = old }()

	var buf bytes.Buffer
	copied := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(copied)
	}()
	runErr := run(args)
	require.NoError(t, w.Close())
	<-copied
	_ = r.Close()

	return exitCode(runErr), buf.String(), runErr
}

// exitCode maps a run error to the process exit code, mirroring main's dispatch.
func exitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errPingTotalLoss):
		return exitRuntime
	case errors.Is(err, errCheckFailed):
		return exitCheckFailed
	}
	if ce, ok := errors.AsType[*cliError](err); ok {
		return ce.code
	}
	return exitRuntime
}

// TestRunStreamEndContract pins the stream exit contract: a stream that ends on its own before
// -c N frames arrived, or on an abnormal close, exits 1 with the reason; a normal close after
// the count was met, or an unbounded stream closed normally, exits 0. A row with runs > 1
// repeats to catch a scheduling race.
func TestRunStreamEndContract(t *testing.T) {
	cases := []struct {
		name    string
		frames  int
		abrupt  bool
		args    []string
		code    int
		errText string
		runs    int
	}{
		{"count above frames exits 1", 3, false, []string{"-c", "5"}, exitRuntime,
			"stream ended after 3 of 5 messages", 0},
		{"count equal to frames exits 0", 3, false, []string{"-c", "3"}, 0, "", 0},
		{"count below frames exits 0", 3, false, []string{"-c", "2"}, 0, "", 0},
		{"unbounded normal close exits 0", 3, false, nil, 0, "", 0},
		{"unbounded abrupt close exits 1", 3, true, nil, exitRuntime, "stream ended: ", 0},
		{"json count above frames exits 1", 1, false, []string{"-c", "2", "-o", "json"},
			exitRuntime, "stream ended after 1 of 2 messages", 0},
		// The server drops right after the last counted frame, racing the loop's Cancel.
		{"count met then abrupt drop exits 0", 3, true, []string{"-c", "3", "-o", "raw"}, 0, "",
			40},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url := burstCloseServer(t, tc.frames, tc.abrupt)
			args := append([]string{"-t", "start"}, tc.args...)
			args = append(args, url)
			for run := range max(tc.runs, 1) {
				code, _, err := runCaptured(t, runStream, args)
				require.Equal(t, tc.code, code, "run %d: %v", run, err)
				if tc.errText == "" {
					continue
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errText)
			}
		})
	}
}

// countRecords counts the NDJSON records of each type in out.
func countRecords(t *testing.T, out string) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for line := range strings.Lines(out) {
		var rec struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "line %q", line)
		counts[rec.Type]++
	}
	return counts
}

// TestRunMeasureExitCodes runs the measure path end-to-end against a live echo server and
// checks the exit code and what reaches stdout in each output mode.
func TestRunMeasureExitCodes(t *testing.T) {
	url := checkEchoServer(t, nil)
	cases := []struct {
		name  string
		args  []string
		code  int
		check func(t *testing.T, out string)
	}{
		{"ping measure exits 0", []string{"--color", "never", url}, 0,
			func(t *testing.T, out string) {
				assert.Contains(t, out, "Total")
			}},
		{"text echo exits 0", []string{"-t", "hello", "--color", "never", url}, 0,
			func(t *testing.T, out string) {
				assert.Contains(t, out, "Response:")
				assert.Contains(t, out, "hello")
			}},
		{"json emits timing and response", []string{"-o", "json", "-t", "hello", url}, 0,
			func(t *testing.T, out string) {
				assert.Equal(t, map[string]int{"timing": 1, "response": 1}, countRecords(t, out))
			}},
		{"raw emits the payload only", []string{"-o", "raw", "-t", "hello", url}, 0,
			func(t *testing.T, out string) {
				assert.Equal(t, "hello", out)
			}},
		{"unreachable exits 1", []string{"--timeout", "500ms", "ws://127.0.0.1:1"}, exitRuntime,
			nil},
		{"bad count exits 2", []string{"-c", "0", url}, exitUsage, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, _ := runCaptured(t, runMeasure, tc.args)
			assert.Equal(t, tc.code, code)
			if tc.check != nil {
				tc.check(t, out)
			}
		})
	}
}

// TestRunStreamExitCodes runs the stream path end-to-end against a live echo server, which
// answers each sent frame once, and checks the exit code and stdout in each output mode.
func TestRunStreamExitCodes(t *testing.T) {
	url := checkEchoServer(t, nil)
	cases := []struct {
		name  string
		args  []string
		code  int
		check func(t *testing.T, out string)
	}{
		{"count reached exits 0", []string{"-c", "1", "-t", "hi", "--color", "never", url}, 0,
			func(t *testing.T, out string) {
				assert.Contains(t, out, "Streaming subscription events")
				assert.Contains(t, out, "] hi\n")
				assert.Contains(t, out, "Subscription summary")
			}},
		{"once exits 0", []string{"--once", "-o", "raw", "-t", "hi", url}, 0,
			func(t *testing.T, out string) {
				assert.Equal(t, "hi", out)
			}},
		{"repeated -t sends in order", []string{
			"-c", "2", "-o", "raw", "-t", "a", "-t", "b", "--send-delay", "10ms", url,
		}, 0, func(t *testing.T, out string) {
			assert.Equal(t, "ab", out)
		}},
		{"json emits message and summary", []string{"-c", "1", "-o", "json", "-t", "hi", url}, 0,
			func(t *testing.T, out string) {
				want := map[string]int{"subscription_message": 1, "subscription_summary": 1}
				assert.Equal(t, want, countRecords(t, out))
			}},
		{"summary interval adds periodic summaries", []string{
			"-c", "2", "-o", "json", "-t", "a", "-t", "b", "--send-delay", "300ms",
			"--summary-interval", "50ms", url,
		}, 0, func(t *testing.T, out string) {
			counts := countRecords(t, out)
			assert.Equal(t, 2, counts["subscription_message"])
			assert.GreaterOrEqual(t, counts["subscription_summary"], 3,
				"periodic summaries while waiting for the second frame, plus the final one")
		}},
		{"unreachable exits 1", []string{"--timeout", "500ms", "ws://127.0.0.1:1"}, exitRuntime,
			nil},
		{"negative count exits 2", []string{"-c", "-1", url}, exitUsage, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, _ := runCaptured(t, runStream, tc.args)
			assert.Equal(t, tc.code, code)
			if tc.check != nil {
				tc.check(t, out)
			}
		})
	}
}

// replyServer starts a WebSocket server that answers every frame with reply. Torn down via
// t.Cleanup.
func replyServer(t *testing.T, reply string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			if _, _, err := conn.Read(r.Context()); err != nil {
				return
			}
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(reply)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

// TestRunPayloadFidelity checks that JSON payloads reach every output as the server sent
// them: a 20-digit integer (beyond float64 precision) keeps its digits, "<", ">" and "&"
// are not HTML-escaped, and keys keep their order.
func TestRunPayloadFidelity(t *testing.T) {
	const body = `{"big":12345678901234567890,"h":"<b>&</b>","a":1}`
	const pretty = "{\n  \"big\": 12345678901234567890,\n  \"h\": \"<b>&</b>\",\n  \"a\": 1\n}\n"
	const rpc = `{"jsonrpc":"2.0","id":"1","result":` + body + `}`
	echo := checkEchoServer(t, nil)
	rpcURL := replyServer(t, rpc)

	cases := []struct {
		name string
		run  func([]string) error
		args []string
		want string // exact stdout, or a substring of it when sub is set
		file string // exact --file capture, when set
		sub  bool
	}{
		{"measure text", runMeasure, []string{"-q", "-t", body, echo}, pretty, "", false},
		{"measure json", runMeasure, []string{"-o", "json", "-t", body, echo},
			`"payload":` + body + "}", "", true},
		{"measure file", runMeasure, []string{"-q", "-t", body, echo}, pretty, body + "\n", false},
		{"stream text", runStream, []string{"-c", "1", "-q", "-t", body, echo}, pretty, "", false},
		{"stream json", runStream, []string{"-c", "1", "-o", "json", "-t", body, echo},
			`"payload":` + body + "}", "", true},
		{"stream file", runStream, []string{"-c", "1", "-q", "-t", body, echo}, pretty,
			body + "\n", false},
		{"text json-rpc reply json", runMeasure, []string{"-o", "json", "-t", "x", rpcURL},
			`"result":` + body + "}}", "", true},
		{"text json-rpc reply file", runMeasure, []string{"-q", "-t", "x", rpcURL},
			`"result": {`, `{"id":"1","jsonrpc":"2.0","result":` + body + "}\n", true},
		{"rpc json", runMeasure, []string{"-o", "json", "--rpc-method", "m", rpcURL},
			`"payload":` + rpc + "}", "", true},
		{"rpc raw", runMeasure, []string{"-o", "raw", "--rpc-method", "m", rpcURL}, rpc, "", false},
		{"rpc file", runMeasure, []string{"-q", "--rpc-method", "m", rpcURL},
			"\"big\": 12345678901234567890", rpc + "\n", true},
		{"check json detail", runCheck, []string{"-o", "json", echo}, `"ping -> pong"`, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.args
			path := filepath.Join(t.TempDir(), "rec.jsonl")
			if tc.file != "" {
				args = append([]string{"--file", path}, args...)
			}
			code, out, err := runCaptured(t, tc.run, args)
			require.Equal(t, 0, code, "run error: %v", err)
			if tc.sub {
				assert.Contains(t, out, tc.want)
			} else {
				assert.Equal(t, tc.want, out)
			}
			if tc.file != "" {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, tc.file, string(got))
			}
		})
	}
}
