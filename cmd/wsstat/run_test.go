package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
// the count was met, or an unbounded stream closed normally, exits 0.
func TestRunStreamEndContract(t *testing.T) {
	cases := []struct {
		name    string
		frames  int
		abrupt  bool
		args    []string
		code    int
		errText string
	}{
		{"count above frames exits 1", 3, false, []string{"-c", "5"}, exitRuntime,
			"stream ended after 3 of 5 messages"},
		{"count equal to frames exits 0", 3, false, []string{"-c", "3"}, 0, ""},
		{"count below frames exits 0", 3, false, []string{"-c", "2"}, 0, ""},
		{"unbounded normal close exits 0", 3, false, nil, 0, ""},
		{"unbounded abrupt close exits 1", 3, true, nil, exitRuntime, "stream ended: "},
		{"json count above frames exits 1", 1, false, []string{"-c", "2", "-o", "json"},
			exitRuntime, "stream ended after 1 of 2 messages"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url := burstCloseServer(t, tc.frames, tc.abrupt)
			args := append([]string{"-t", "start"}, tc.args...)
			code, _, err := runCaptured(t, runStream, append(args, url))
			assert.Equal(t, tc.code, code)
			if tc.errText == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errText)
		})
	}
}
