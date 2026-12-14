package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmitJSONError(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, EmitJSONError(&buf, errors.New("measuring latency: dial tcp: refused")))

	out := buf.String()
	assert.True(t, strings.HasSuffix(out, "\n"), "envelope must be newline-terminated for NDJSON")

	var env struct {
		Schema string `json:"schema_version"`
		Type   string `json:"type"`
		Error  string `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &env))
	assert.Equal(t, JSONSchemaVersion, env.Schema)
	assert.Equal(t, "error", env.Type)
	assert.Equal(t, "measuring latency: dial tcp: refused", env.Error)
}

var errWriteFailed = errors.New("write boom")

// failWriter rejects every write, standing in for a closed or full stdout.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errWriteFailed }

func TestEmitJSONErrorWriteFailure(t *testing.T) {
	err := EmitJSONError(failWriter{}, errors.New("x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "write error envelope")
}

func TestParseJSONPayload(t *testing.T) {
	t.Run("compacts without decoding", func(t *testing.T) {
		got, ok := parseJSONPayload([]byte(" {\"n\": 12345678901234567890,\n \"h\": \"<&>\"} "))
		require.True(t, ok)
		assert.Equal(t, json.RawMessage(`{"n":12345678901234567890,"h":"<&>"}`), got)
	})

	t.Run("invalid UTF-8 is not embedded raw", func(t *testing.T) {
		_, ok := parseJSONPayload([]byte("\"\xff\""))
		assert.False(t, ok)
	})

	t.Run("trailing data is not JSON", func(t *testing.T) {
		_, ok := parseJSONPayload([]byte(`{} {}`))
		assert.False(t, ok)
	})
}
