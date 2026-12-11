package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClientValidate exercises the validation logic for counts and mutually-exclusive flags.
func TestClientValidate(t *testing.T) {
	t.Run("negative count", func(t *testing.T) {
		c := &Client{count: -1}
		assert.Error(t, c.Validate())
	})

	t.Run("mutually exclusive", func(t *testing.T) {
		c := &Client{count: 1, textMessages: []string{"hi"}, rpcMethod: "foo"}
		assert.Error(t, c.Validate())
	})

	t.Run("defaults to one when unset", func(t *testing.T) {
		c := &Client{}
		require.NoError(t, c.Validate())
		assert.Equal(t, 1, c.Count())
	})

	t.Run("valid", func(t *testing.T) {
		c := &Client{count: 2, textMessages: []string{"hi"}}
		require.NoError(t, c.Validate())
	})

	t.Run("stream unlimited allowed", func(t *testing.T) {
		c := &Client{mode: ModeStream}
		require.NoError(t, c.Validate())
		assert.Equal(t, 0, c.Count())
	})

	t.Run("stream with explicit count ok", func(t *testing.T) {
		c := &Client{count: 3, mode: ModeStream}
		require.NoError(t, c.Validate())
	})

	t.Run("stream once with count 0 ok", func(t *testing.T) {
		c := &Client{mode: ModeStream, once: true}
		require.NoError(t, c.Validate())
		assert.Equal(t, 1, c.Count())
	})

	t.Run("stream once with count 1 ok", func(t *testing.T) {
		c := &Client{mode: ModeStream, once: true, count: 1}
		require.NoError(t, c.Validate())
		assert.Equal(t, 1, c.Count())
	})

	t.Run("stream once forbids count > 1", func(t *testing.T) {
		c := &Client{mode: ModeStream, once: true, count: 2}
		assert.Error(t, c.Validate())
	})

	t.Run("invalid output", func(t *testing.T) {
		c := &Client{output: "xml"}
		assert.Error(t, c.Validate())
	})

	t.Run("json output allowed", func(t *testing.T) {
		c := &Client{output: "json"}
		require.NoError(t, c.Validate())
		assert.Equal(t, OutputJSON, c.Output())
	})

	t.Run("text output normalizes", func(t *testing.T) {
		c := &Client{output: "TEXT"}
		require.NoError(t, c.Validate())
		assert.Equal(t, OutputText, c.Output())
	})

	t.Run("raw output allowed", func(t *testing.T) {
		c := &Client{output: "raw"}
		require.NoError(t, c.Validate())
		assert.Equal(t, OutputRaw, c.Output())
	})

	t.Run("invalid body", func(t *testing.T) {
		c := &Client{body: "truncate"}
		assert.Error(t, c.Validate())
	})

	t.Run("compact body allowed", func(t *testing.T) {
		c := &Client{body: "compact"}
		require.NoError(t, c.Validate())
		assert.Equal(t, BodyCompact, c.Body())
	})

	t.Run("negative buffer", func(t *testing.T) {
		c := &Client{buffer: -1}
		assert.Error(t, c.Validate())
	})

	t.Run("negative summary interval", func(t *testing.T) {
		c := &Client{summaryInterval: -1}
		assert.Error(t, c.Validate())
	})

	t.Run("negative send delay", func(t *testing.T) {
		c := &Client{sendDelay: -1}
		assert.Error(t, c.Validate())
	})

	t.Run("multiple text messages require stream mode", func(t *testing.T) {
		c := &Client{textMessages: []string{"a", "b"}}
		assert.Error(t, c.Validate())
	})

	t.Run("multiple text messages allowed in stream mode", func(t *testing.T) {
		c := &Client{mode: ModeStream, textMessages: []string{"a", "b"}}
		require.NoError(t, c.Validate())
	})

	t.Run("invalid color", func(t *testing.T) {
		c := &Client{colorMode: "purple"}
		assert.Error(t, c.Validate())
	})

	for _, mode := range []string{"always", "never"} {
		t.Run("color "+mode+" allowed", func(t *testing.T) {
			c := &Client{colorMode: mode}
			require.NoError(t, c.Validate())
		})
	}
}

// TestValidatePing exercises the ModePing branch: the interval default/floor and the rejection
// of measure/stream-only knobs.
func TestValidatePing(t *testing.T) {
	t.Parallel()

	t.Run("defaults interval to 1s", func(t *testing.T) {
		c := &Client{mode: ModePing}
		require.NoError(t, c.Validate())
		assert.Equal(t, time.Second, c.Interval())
	})

	t.Run("unlimited count allowed", func(t *testing.T) {
		c := &Client{mode: ModePing, count: 0}
		require.NoError(t, c.Validate())
		assert.Equal(t, 0, c.Count())
	})

	t.Run("interval below floor rejected", func(t *testing.T) {
		c := &Client{mode: ModePing, interval: time.Millisecond}
		assert.ErrorContains(t, c.Validate(), "at least")
	})

	t.Run("interval above timeout allowed", func(t *testing.T) {
		// Unbounded reads keep the connection alive between pings, so a long interval no
		// longer needs to stay below --timeout.
		c := &Client{mode: ModePing, interval: 30 * time.Second, timeout: 5 * time.Second}
		require.NoError(t, c.Validate())
	})

	rejections := []struct {
		name   string
		client Client
	}{
		{"text", Client{mode: ModePing, textMessages: []string{"hi"}}},
		{"rpc method", Client{mode: ModePing, rpcMethod: "eth_x"}},
		{"once", Client{mode: ModePing, once: true}},
		{"buffer", Client{mode: ModePing, buffer: 8}},
		{"summary interval", Client{mode: ModePing, summaryInterval: time.Second}},
		{"send delay", Client{mode: ModePing, sendDelay: time.Second}},
		{"raw output", Client{mode: ModePing, output: "raw"}},
		{"file sink", Client{mode: ModePing, responseFilePath: "cap.ndjson"}},
	}
	for _, tc := range rejections {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			assert.Error(t, tc.client.Validate())
		})
	}
}

func TestValidateDefaults(t *testing.T) {
	t.Run("count defaults to 1 in measure mode", func(t *testing.T) {
		c := &Client{count: 0}
		require.NoError(t, c.Validate())
		assert.Equal(t, 1, c.count)
	})

	t.Run("count stays 0 in stream mode", func(t *testing.T) {
		c := &Client{count: 0, mode: ModeStream}
		require.NoError(t, c.Validate())
		assert.Equal(t, 0, c.count)
	})

	t.Run("output defaults to text", func(t *testing.T) {
		c := &Client{output: ""}
		require.NoError(t, c.Validate())
		assert.Equal(t, OutputText, c.output)
	})

	t.Run("body defaults to auto", func(t *testing.T) {
		c := &Client{body: ""}
		require.NoError(t, c.Validate())
		assert.Equal(t, BodyAuto, c.body)
	})

	t.Run("color mode defaults to auto", func(t *testing.T) {
		c := &Client{colorMode: ""}
		require.NoError(t, c.Validate())
		assert.Equal(t, "auto", c.colorMode)
	})
}
