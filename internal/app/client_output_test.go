package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jkbrsn/wsstat/v3"
	"github.com/jkbrsn/wsstat/v3/internal/app/color"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestColorHelpers performs basic sanity checks on ANSI wrapped strings.
func TestColorHelpers(t *testing.T) {
	base := "txt"
	assert.Contains(t, color.WSOrange.Sprint(base), "255;102;0m")
	assert.Contains(t, color.TeaGreen.Sprint(base), "211;249;181m")
}

func TestColorModeControlsOutput(t *testing.T) {
	res := sampleResult(t)
	result := &MeasurementResult{Result: res}

	t.Run("never removes ANSI", func(t *testing.T) {
		client := &Client{colorMode: "never"}
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.NotContains(t, output, "\u001b[")
	})

	t.Run("always forces ANSI", func(t *testing.T) {
		client := &Client{colorMode: "always"}
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.Contains(t, output, "\u001b[38;2;")
	})

	t.Run("auto respects NO_COLOR", func(t *testing.T) {
		client := &Client{colorMode: "auto"}
		t.Setenv("NO_COLOR", "1")

		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.NotContains(t, output, "\u001b[")
	})
}

func TestColorEnabled(t *testing.T) {
	t.Run("always mode", func(t *testing.T) {
		client := &Client{colorMode: "always"}
		assert.True(t, client.colorEnabled())
	})

	t.Run("never mode", func(t *testing.T) {
		client := &Client{colorMode: "never"}
		assert.False(t, client.colorEnabled())
	})

	t.Run("auto mode with NO_COLOR", func(t *testing.T) {
		client := &Client{colorMode: "auto"}
		t.Setenv("NO_COLOR", "1")
		assert.False(t, client.colorEnabled())
	})

	t.Run("auto mode without NO_COLOR uses TTY detection", func(t *testing.T) {
		client := &Client{colorMode: "auto"}
		t.Setenv("NO_COLOR", "") // registers the restore
		require.NoError(t, os.Unsetenv("NO_COLOR"))
		// Result depends on whether stdout is a TTY - just check it doesn't panic
		_ = client.colorEnabled()
	})

	t.Run("empty color mode defaults to auto behavior", func(t *testing.T) {
		client := &Client{colorMode: ""}
		// Should not panic and should return a boolean
		result := client.colorEnabled()
		assert.IsType(t, false, result)
	})

	t.Run("invalid color mode returns false", func(t *testing.T) {
		client := &Client{colorMode: "invalid"}
		assert.False(t, client.colorEnabled())
	})
}

func TestPrintRequestDetailsVerbosityLevels(t *testing.T) {
	res := sampleResult(t)
	result := &MeasurementResult{Result: res}

	t.Run("level0", func(t *testing.T) {
		client := &Client{}
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.Contains(t, output, "Host: example.test\nIP:   192.0.2.1\n")
		assert.NotContains(t, output, "Target")
		assert.NotContains(t, output, "Request headers")
	})

	t.Run("level1", func(t *testing.T) {
		client := &Client{verbosityLevel: 1}
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.Contains(t, output, "Host: example.test\n")
		assert.NotContains(t, output, "Target")
		assert.Contains(t, output, "Messages sent: 2")
		assert.NotContains(t, output, "Request headers")
	})

	t.Run("level2", func(t *testing.T) {
		client := &Client{verbosityLevel: 2}
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.Contains(t, output, "Request headers")
		assert.Contains(t, output, "Response headers")
		assert.Contains(t, output, "Certificate")
	})
}

// TestPrintRequestDetailsHostLabel pins one "Host" label for the hostname at every verbosity
// (never the full URL, whose query string can carry tokens).
func TestPrintRequestDetailsHostLabel(t *testing.T) {
	res := sampleResult(t)
	res.URL.RawQuery = "token=s3cr3t"
	result := &MeasurementResult{Result: res}

	tests := []struct {
		name  string
		level int
		want  string
	}{
		{name: "default", level: 0, want: "Host: example.test\n"},
		{name: "verbose", level: 1, want: "Host: example.test\n"},
		{name: "very verbose", level: 2, want: "Target\n  Host: example.test\n  IP: 192.0.2.1\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{verbosityLevel: tc.level, colorMode: "never"}
			output := captureOutput(t, client, func() error {
				return client.PrintRequestDetails(result)
			})
			assert.Contains(t, output, tc.want)
			assert.NotContains(t, output, "URL:")
			assert.NotContains(t, output, "s3cr3t")
		})
	}
}

// TestPrintRequestDetailsMessagesSent asserts the round-trip count is reported only in measure
// mode; stream and ping print the request details at dial time, before any message.
func TestPrintRequestDetailsMessagesSent(t *testing.T) {
	result := &MeasurementResult{Result: sampleResult(t)}
	tests := []struct {
		name string
		mode Mode
		want bool
	}{
		{name: "measure", mode: ModeMeasure, want: true},
		{name: "stream", mode: ModeStream},
		{name: "ping", mode: ModePing},
	}
	for _, tc := range tests {
		for _, level := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/v%d", tc.name, level), func(t *testing.T) {
				client := &Client{mode: tc.mode, verbosityLevel: level, colorMode: "never"}
				output := captureOutput(t, client, func() error {
					return client.PrintRequestDetails(result)
				})
				if tc.want {
					assert.Contains(t, output, "Messages sent: 2")
					return
				}
				assert.NotContains(t, output, "Messages sent")
			})
		}
	}
}

func TestPrintRequestDetailsProxy(t *testing.T) {
	res := sampleResult(t)
	res.Proxy = "http://proxy.corp:8080"
	result := &MeasurementResult{Result: res}

	t.Run("v", func(t *testing.T) {
		client := &Client{verbosityLevel: 1, colorMode: "never"}
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.Contains(t, output, "\nProxy: http://proxy.corp:8080\n")
	})

	t.Run("vv", func(t *testing.T) {
		client := &Client{verbosityLevel: 2, colorMode: "never"}
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.Contains(t, output, "  IP: 198.51.100.2\n  Proxy: http://proxy.corp:8080\n")
	})
}

// TestPrintRequestDetailsSortedHeaders asserts -vv headers print in key order (not Go's random
// map order) while each header keeps its value order and masking.
func TestPrintRequestDetailsSortedHeaders(t *testing.T) {
	res := sampleResult(t)
	res.RequestHeaders = http.Header{
		"User-Agent":            {"wsstat"},
		"Authorization":         {"Bearer s3cr3t"},
		"Sec-Websocket-Key":     {"<hidden>"},
		"Sec-Websocket-Version": {"13"},
		"Accept":                {"b", "a"},
	}
	res.ResponseHeaders = http.Header{
		"Upgrade":    {"websocket"},
		"Connection": {"Upgrade"},
		"Set-Cookie": {"session=def"},
	}
	result := &MeasurementResult{Result: res}
	client := &Client{verbosityLevel: 2, colorMode: "never"}

	// Repeat to defeat a lucky map iteration order.
	for range 8 {
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.Contains(t, output, "Request headers\n"+
			"  Accept: b, a\n"+
			"  Authorization: [redacted]\n"+
			"  Sec-Websocket-Key: <hidden>\n"+
			"  Sec-Websocket-Version: 13\n"+
			"  User-Agent: wsstat\n"+
			"Response headers\n"+
			"  Connection: Upgrade\n"+
			"  Set-Cookie: [redacted]\n"+
			"  Upgrade: websocket\n")
	}
}

func TestPrintRequestDetailsMasksSecrets(t *testing.T) {
	res := sampleResult(t)
	res.RequestHeaders = http.Header{
		"Authorization":       {"Bearer s3cr3t"},
		"Cookie":              {"session=abc"},
		"Proxy-Authorization": {"Basic zzz"},
		"X-Api-Key":           {"key-12345"},
		"X-Auth-Token":        {"tok-67890"},
		"User-Agent":          {"wsstat"},
	}
	res.ResponseHeaders = http.Header{
		"Set-Cookie": {"session=def"},
		"Server":     {"demo"},
	}
	result := &MeasurementResult{Result: res}

	t.Run("masked by default", func(t *testing.T) {
		client := &Client{verbosityLevel: 2}
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.Contains(t, output, "[redacted]")
		assert.NotContains(t, output, "Bearer s3cr3t")
		assert.NotContains(t, output, "session=abc")
		assert.NotContains(t, output, "Basic zzz")
		assert.NotContains(t, output, "session=def")
		// Non-standard credential headers are masked too.
		assert.NotContains(t, output, "key-12345")
		assert.NotContains(t, output, "tok-67890")
		// Non-sensitive headers are still shown.
		assert.Contains(t, output, "wsstat")
		assert.Contains(t, output, "demo")
	})

	t.Run("shown with show-secrets", func(t *testing.T) {
		client := &Client{verbosityLevel: 2, showSecrets: true}
		output := captureOutput(t, client, func() error {
			return client.PrintRequestDetails(result)
		})
		assert.NotContains(t, output, "[redacted]")
		assert.Contains(t, output, "Bearer s3cr3t")
		assert.Contains(t, output, "session=abc")
		assert.Contains(t, output, "session=def")
		assert.Contains(t, output, "key-12345")
		assert.Contains(t, output, "tok-67890")
	})
}

func TestPrintTimingResultsVerbosityLevels(t *testing.T) {
	base := sampleTimingResult(t)
	ctxURL := base.URL
	result := &MeasurementResult{Result: base}

	t.Run("level0", func(t *testing.T) {
		client := &Client{count: 1}
		output := captureOutput(t, client, func() error {
			return client.PrintTimingResults(ctxURL, result)
		})
		assert.Contains(t, output, "Round-trip time")
		assert.NotContains(t, output, "DNS Lookup    TCP Connection")
	})

	t.Run("level1", func(t *testing.T) {
		client := &Client{count: 1, verbosityLevel: 1}
		output := captureOutput(t, client, func() error {
			return client.PrintTimingResults(ctxURL, result)
		})
		assert.Contains(t, output, "DNS Lookup    TCP Connection")
	})

	t.Run("level2", func(t *testing.T) {
		client := &Client{count: 1, verbosityLevel: 2}
		output := captureOutput(t, client, func() error {
			return client.PrintTimingResults(ctxURL, result)
		})
		assert.Contains(t, output, "DNS Lookup    TCP Connection")
	})
}

// TestPrintTimingResultsDiagram covers the -v timing diagram: an unmeasured RTT renders as "-"
// rather than 0ms, only measure mode labels the column as a mean, and the header never runs past
// the box.
func TestPrintTimingResultsDiagram(t *testing.T) {
	tests := []struct {
		name      string
		scheme    string
		mode      Mode
		msgs      int
		rtt       time.Duration
		wantLabel string
		wantCell  string
	}{
		{name: "measure mean wss", scheme: "wss", mode: ModeMeasure, msgs: 3,
			rtt: 50 * time.Millisecond, wantLabel: "Mean Message RTT", wantCell: "50ms  |\n"},
		{name: "measure mean ws", scheme: "ws", mode: ModeMeasure, msgs: 3,
			rtt: 50 * time.Millisecond, wantLabel: "Mean Message RTT", wantCell: "50ms  |\n"},
		{name: "stream no rtt", scheme: "wss", mode: ModeStream, msgs: 3,
			wantLabel: "Message RTT", wantCell: "       -  |\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := sampleTimingResult(t)
			res.URL.Scheme = tc.scheme
			res.MessageCount = tc.msgs
			res.MessageRTT = tc.rtt
			client := &Client{mode: tc.mode, count: 1, verbosityLevel: 1, colorMode: "never"}
			output := captureOutput(t, client, func() error {
				return client.PrintTimingResults(res.URL, &MeasurementResult{Result: res})
			})
			lines := strings.Split(strings.TrimPrefix(output, "\n"), "\n")
			require.GreaterOrEqual(t, len(lines), 2)
			header, row := lines[0], lines[1]
			assert.True(t, strings.HasSuffix(header, " "+tc.wantLabel), "header %q", header)
			if tc.wantLabel == "Message RTT" {
				assert.NotContains(t, header, "Mean")
			}
			assert.Contains(t, output, tc.wantCell)
			assert.NotContains(t, row, " 0ms")
			// The label ends where its value column closes, like the other headers.
			assert.Len(t, header, len(row)-1, "header %q vs row %q", header, row)
		})
	}
}

// TestPrintTimingResultsDiagramAlignment checks that every cumulative row's pipes land on the
// same columns as the value row, however long the cumulative times get.
func TestPrintTimingResultsDiagramAlignment(t *testing.T) {
	totals := map[string]time.Duration{
		"small":   200 * time.Microsecond,
		"typical": 288979 * time.Microsecond,
		"large":   1340652 * time.Microsecond,
		"max":     9999999 * time.Microsecond,
	}
	pipes := func(line string) []int {
		var cols []int
		for i, r := range line {
			if r == '|' {
				cols = append(cols, i)
			}
		}
		return cols
	}
	for _, scheme := range []string{"ws", "wss"} {
		for name, d := range totals {
			t.Run(scheme+"/"+name, func(t *testing.T) {
				res := sampleTimingResult(t)
				res.URL.Scheme = scheme
				res.DNSLookupDone, res.TCPConnected = d, d
				res.TLSHandshakeDone, res.WSHandshakeDone, res.TotalTime = d, d, d
				client := &Client{mode: ModeMeasure, count: 1, verbosityLevel: 1,
					colorMode: "never"}
				output := captureOutput(t, client, func() error {
					return client.PrintTimingResults(res.URL, &MeasurementResult{Result: res})
				})
				lines := strings.Split(strings.Trim(output, "\n"), "\n")
				cum := 3 // DNS lookup, TCP connected, [TLS done,] WS done
				if scheme == "wss" {
					cum = 4
				}
				require.Len(t, lines, 3+cum+1, output)
				vals := pipes(lines[1])
				assert.Equal(t, vals, pipes(lines[2]), "spacer row\n%s", output)
				for i := 0; i < cum; i++ {
					// Cumulative row i holds the opening pipe and the last cum-i value pipes.
					want := append([]int{vals[0]}, vals[len(vals)-(cum-i):]...)
					assert.Equal(t, want, pipes(lines[3+i]), "row %d\n%s", i, output)
				}
				assert.Len(t, lines[0], len(lines[1])-1, output)
			})
		}
	}
}

func TestPrintTimingResultsJSON(t *testing.T) {
	base := sampleTimingResult(t)
	client := &Client{
		output: OutputJSON,
		count:  2,
	}
	result := &MeasurementResult{Result: base}
	ctxURL := base.URL
	output := captureOutput(t, client, func() error {
		return client.PrintTimingResults(ctxURL, result)
	})
	payload := decodeJSONLine(t, output)
	assert.Equal(t, "timing", payload["type"])
	assert.Equal(t, "mean", payload["mode"])
	counts := asMap(t, payload["counts"])
	assert.EqualValues(t, client.Count(), counts["requested"])
	assert.EqualValues(t, base.MessageCount, counts["messages"])
	durations := asMap(t, payload["durations_ms"])
	assert.EqualValues(t, base.MessageRTT.Milliseconds(), durations["message_rtt"])
	assert.EqualValues(t, base.TotalTime.Milliseconds(), durations["total"])
	target := asMap(t, payload["target"])
	assert.Equal(t, base.URL.String(), target["url"])
}

func TestPrintTimingResultsUTF8Warning(t *testing.T) {
	t.Run("json envelope", func(t *testing.T) {
		base := sampleTimingResult(t)
		base.InvalidUTF8Frames = 2
		client := &Client{output: OutputJSON, count: 1}
		output := captureOutput(t, client, func() error {
			return client.PrintTimingResults(base.URL, &MeasurementResult{Result: base})
		})
		payload := decodeJSONLine(t, output)
		warnings, ok := payload["warnings"].([]any)
		require.True(t, ok, "warnings field missing: %v", payload)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "UTF-8")
	})

	t.Run("text output", func(t *testing.T) {
		base := sampleTimingResult(t)
		base.InvalidUTF8Frames = 1
		client := &Client{output: OutputText, count: 1, colorMode: "never"}
		output := captureOutput(t, client, func() error {
			return client.PrintTimingResults(base.URL, &MeasurementResult{Result: base})
		})
		assert.Contains(t, output, "warning:")
		assert.Contains(t, output, "UTF-8")
	})

	t.Run("absent when zero", func(t *testing.T) {
		base := sampleTimingResult(t)
		client := &Client{output: OutputJSON, count: 1}
		output := captureOutput(t, client, func() error {
			return client.PrintTimingResults(base.URL, &MeasurementResult{Result: base})
		})
		payload := decodeJSONLine(t, output)
		_, ok := payload["warnings"]
		assert.False(t, ok, "warnings should be omitted when there are none")
	})
}

func TestPrintResponseJSON(t *testing.T) {
	t.Run("map payload", func(t *testing.T) {
		client := &Client{
			output:    OutputJSON,
			rpcMethod: "eth_blockNumber",
		}
		result := &MeasurementResult{
			Response: map[string]any{"jsonrpc": "2.0", "result": "0x1"},
		}
		output := captureOutput(t, client, func() error {
			return client.PrintResponse(result)
		})
		payload := decodeJSONLine(t, output)
		assert.Equal(t, "response", payload["type"])
		assert.Equal(t, "eth_blockNumber", payload["rpc_method"])
		response := asMap(t, payload["payload"])
		assert.Equal(t, "0x1", response["result"])
	})

	t.Run("plain string payload", func(t *testing.T) {
		client := &Client{
			output: OutputJSON,
		}
		result := &MeasurementResult{
			Response: "hello world",
		}
		output := captureOutput(t, client, func() error {
			return client.PrintResponse(result)
		})
		payload := decodeJSONLine(t, output)
		assert.Equal(t, "response", payload["type"])
		assert.Equal(t, "hello world", payload["payload"])
	})
}

func TestPrintResponseRaw(t *testing.T) {
	t.Run("string verbatim, no label or newline", func(t *testing.T) {
		client := &Client{output: OutputRaw}
		result := &MeasurementResult{Response: "hello world"}
		output := captureOutput(t, client, func() error {
			return client.PrintResponse(result)
		})
		assert.Equal(t, "hello world", output)
	})

	t.Run("json-rpc map marshaled verbatim", func(t *testing.T) {
		client := &Client{output: OutputRaw, rpcMethod: "eth_blockNumber"}
		result := &MeasurementResult{
			Response: map[string]any{"jsonrpc": "2.0", "result": "0x1"},
		}
		output := captureOutput(t, client, func() error {
			return client.PrintResponse(result)
		})
		assert.NotContains(t, output, "Response:")
		assert.False(t, strings.HasSuffix(output, "\n"), "raw adds no trailing newline")
		var decoded map[string]any
		require.NoError(t, json.Unmarshal([]byte(output), &decoded))
		assert.Equal(t, "0x1", decoded["result"])
	})
}

func TestPrintResponseBodyRendering(t *testing.T) {
	response := map[string]any{"jsonrpc": "2.0", "result": "0x1"}

	t.Run("auto pretty-prints the measured response", func(t *testing.T) {
		client := &Client{output: OutputText, body: BodyAuto, colorMode: "never"}
		result := &MeasurementResult{Response: response}
		output := captureOutput(t, client, func() error {
			return client.PrintResponse(result)
		})
		assert.Contains(t, output, "Response: ")
		assert.Contains(t, output, "\"result\": \"0x1\"", "auto indents the body")
		assert.Greater(t, strings.Count(output, "\n"), 1, "auto is multi-line")
	})

	t.Run("compact one-lines the measured response", func(t *testing.T) {
		client := &Client{output: OutputText, body: BodyCompact, colorMode: "never"}
		result := &MeasurementResult{Response: response}
		output := captureOutput(t, client, func() error {
			return client.PrintResponse(result)
		})
		assert.Contains(t, output, "\"result\":\"0x1\"", "compact has no spaces")
		assert.Equal(t, 1, strings.Count(output, "\n"), "compact is one line")
	})

	// A text echo of JSON (not JSON-RPC) reaches PrintResponse as a plain string;
	// --body must still shape it, matching how stream messages are rendered.
	t.Run("auto pretty-prints a plain-JSON text response", func(t *testing.T) {
		client := &Client{output: OutputText, body: BodyAuto, colorMode: "never"}
		result := &MeasurementResult{Response: `{"foo":"bar"}`}
		output := captureOutput(t, client, func() error {
			return client.PrintResponse(result)
		})
		assert.Contains(t, output, "\"foo\": \"bar\"", "auto indents the body")
		assert.Greater(t, strings.Count(output, "\n"), 1, "auto is multi-line")
	})

	t.Run("compact one-lines a multi-line-JSON text response", func(t *testing.T) {
		client := &Client{output: OutputText, body: BodyCompact, colorMode: "never"}
		result := &MeasurementResult{Response: "{\n  \"foo\": \"bar\"\n}"}
		output := captureOutput(t, client, func() error {
			return client.PrintResponse(result)
		})
		assert.Contains(t, output, "\"foo\":\"bar\"", "compact has no spaces")
		assert.Equal(t, 1, strings.Count(output, "\n"), "compact is one line")
	})

	t.Run("non-JSON text response printed as-is", func(t *testing.T) {
		client := &Client{output: OutputText, body: BodyAuto, colorMode: "never"}
		result := &MeasurementResult{Response: "pong"}
		output := captureOutput(t, client, func() error {
			return client.PrintResponse(result)
		})
		assert.Contains(t, output, "Response: pong")
	})
}

// TestProxyAnnotationInTimingOutput asserts a proxied run says so in both output contracts.
// The timings are still reported, so the annotation is what keeps them from being read as the
// target's: without it, dns_lookup/tcp_connection silently describe the proxy hop instead.
func TestProxyAnnotationInTimingOutput(t *testing.T) {
	target, err := url.Parse("wss://example.com/ws")
	require.NoError(t, err)

	t.Run("direct run is unannotated", func(t *testing.T) {
		result := &wsstat.Result{URL: target, DNSLookup: time.Millisecond}
		assert.Empty(t, resultWarnings(result))

		summary := NewClient().buildTimingSummaryFromResult(target, result)
		require.NotNil(t, summary.Target)
		assert.Empty(t, summary.Target.Proxy)
		assert.Empty(t, summary.Warnings)
	})

	t.Run("proxied run carries the proxy and the caveat", func(t *testing.T) {
		result := &wsstat.Result{
			URL:       target,
			DNSLookup: time.Millisecond,
			Proxy:     "http://proxy:8080",
		}

		warnings := resultWarnings(result)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "http://proxy:8080")
		assert.Contains(t, warnings[0], wsstat.ProxyTimingCaveat)

		summary := NewClient().buildTimingSummaryFromResult(target, result)
		require.NotNil(t, summary.Target)
		assert.Equal(t, "http://proxy:8080", summary.Target.Proxy)
		require.Len(t, summary.Warnings, 1)

		// The field must survive marshaling under the documented key.
		encoded, err := json.Marshal(summary)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		decodedTarget, ok := decoded["target"].(map[string]any)
		require.True(t, ok, "timing record must carry a target object")
		assert.Equal(t, "http://proxy:8080", decodedTarget["proxy"])
		assert.Len(t, decoded["warnings"], 1)
	})

	t.Run("proxy warning coexists with the UTF-8 warning", func(t *testing.T) {
		result := &wsstat.Result{
			URL:               target,
			Proxy:             "http://proxy:8080",
			InvalidUTF8Frames: 2,
		}
		warnings := resultWarnings(result)
		require.Len(t, warnings, 2)
		assert.Contains(t, warnings[0], "UTF-8")
		assert.Contains(t, warnings[1], "proxy")
	})
}

// TestProxyAnnotationInStreamOutput asserts a proxied stream run discloses the proxy in both
// output contracts. The subscription summary is the only report stream mode prints at default
// verbosity, so without this the proxy is invisible unless -v is passed.
func TestProxyAnnotationInStreamOutput(t *testing.T) {
	target, err := url.Parse("wss://example.com/ws")
	require.NoError(t, err)
	result := &wsstat.Result{URL: target, Proxy: "http://proxy:8080", MessageCount: 3}

	t.Run("text summary warns at default verbosity", func(t *testing.T) {
		client := &Client{output: OutputText, colorMode: "never"}
		output := captureOutput(t, client, func() error {
			return client.printSubscriptionSummary(target, result)
		})
		assert.Contains(t, output, "warning:")
		assert.Contains(t, output, "http://proxy:8080")
		assert.Equal(t, 1, strings.Count(output, "warning:"))
	})

	t.Run("text summary does not repeat the warning under -v", func(t *testing.T) {
		client := &Client{output: OutputText, colorMode: "never", verbosityLevel: 1}
		output := captureOutput(t, client, func() error {
			return client.printSubscriptionSummary(target, result)
		})
		assert.Equal(t, 1, strings.Count(output, "warning:"),
			"the timing block prints the warning itself")
	})

	t.Run("direct run is unannotated", func(t *testing.T) {
		client := &Client{output: OutputText, colorMode: "never"}
		output := captureOutput(t, client, func() error {
			return client.printSubscriptionSummary(target, &wsstat.Result{URL: target})
		})
		assert.NotContains(t, output, "warning:")
	})

	t.Run("JSON summary carries the warning", func(t *testing.T) {
		summary := NewClient().subscriptionSummaryJSON(target, result)
		require.Len(t, summary.Warnings, 1)
		assert.Contains(t, summary.Warnings[0], "http://proxy:8080")

		encoded, err := json.Marshal(summary)
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		assert.Len(t, decoded["warnings"], 1)
		decodedTarget, ok := decoded["target"].(map[string]any)
		require.True(t, ok, "subscription summary must carry a target object")
		assert.Equal(t, "http://proxy:8080", decodedTarget["proxy"])
	})
}

// TestProxyAnnotationInPingOutput asserts a proxied ping run discloses the proxy. The PING
// header is a dial breakdown of the hop to the proxy, and every RTT includes that hop.
func TestProxyAnnotationInPingOutput(t *testing.T) {
	target, err := url.Parse("wss://example.com/ws")
	require.NoError(t, err)

	t.Run("header warns about the proxy", func(t *testing.T) {
		client := &Client{output: OutputText, colorMode: "never"}
		result := &wsstat.Result{URL: target, Proxy: "http://proxy:8080"}
		output := captureOutput(t, client, func() error {
			return client.printPingHeader(target, result)
		})
		assert.Contains(t, output, "PING")
		assert.Contains(t, output, "http://proxy:8080")
		assert.Contains(t, output, wsstat.ProxyTimingCaveat)
	})

	t.Run("direct run is unannotated", func(t *testing.T) {
		client := &Client{output: OutputText, colorMode: "never"}
		output := captureOutput(t, client, func() error {
			return client.printPingHeader(target, &wsstat.Result{URL: target})
		})
		assert.NotContains(t, output, "warning:")
	})

	t.Run("JSON summary carries the proxy", func(t *testing.T) {
		report := &PingReport{Target: target, Proxy: "http://proxy:8080", Sent: 1, Received: 1}
		encoded, err := json.Marshal(NewClient().pingSummaryJSONFor(report))
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		assert.Equal(t, "http://proxy:8080", decoded["proxy"])
	})

	t.Run("direct JSON summary omits the proxy", func(t *testing.T) {
		report := &PingReport{Target: target, Sent: 1, Received: 1}
		encoded, err := json.Marshal(NewClient().pingSummaryJSONFor(report))
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		assert.NotContains(t, decoded, "proxy")
	})
}

// TestProxyAnnotationInCheckReport asserts a proxied check run says whose behavior it scored.
// A terminating proxy answers the probes itself, so an unannotated pass reads as a verdict on
// the target when it is a verdict on the proxy.
func TestProxyAnnotationInCheckReport(t *testing.T) {
	target, err := url.Parse("wss://example.com/ws")
	require.NoError(t, err)
	entries := []CheckEntry{{ID: checkUpgrade, Group: "handshake", Status: CheckPass}}

	t.Run("direct run is unannotated", func(t *testing.T) {
		report := &CheckReport{Target: target, Entries: entries}
		assert.Empty(t, checkWarnings(report))

		encoded, err := json.Marshal(buildCheckReportJSON(report))
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		assert.NotContains(t, decoded, "proxy")
		assert.NotContains(t, decoded, "warnings")
	})

	t.Run("proxied run carries the proxy and the caveat", func(t *testing.T) {
		report := &CheckReport{Target: target, Proxy: "http://proxy:8080", Entries: entries}
		warnings := checkWarnings(report)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "http://proxy:8080")
		assert.Contains(t, warnings[0], checkProxyCaveat)

		client := &Client{output: OutputText, colorMode: "never"}
		output := captureOutput(t, client, func() error {
			client.printCheckText(report)
			return nil
		})
		assert.Contains(t, output, "http://proxy:8080")

		encoded, err := json.Marshal(buildCheckReportJSON(report))
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(encoded, &decoded))
		assert.Equal(t, "http://proxy:8080", decoded["proxy"])
		assert.Len(t, decoded["warnings"], 1)
	})

	t.Run("quiet suppresses the caveat with the rest of the chrome", func(t *testing.T) {
		report := &CheckReport{Target: target, Proxy: "http://proxy:8080", Entries: entries}
		client := &Client{output: OutputText, colorMode: "never", quiet: true}
		output := captureOutput(t, client, func() error {
			client.printCheckText(report)
			return nil
		})
		assert.NotContains(t, output, "warning:")
	})
}

// TestTLSKeyExchangeOutput dials a real TLS server and checks that the negotiated key-exchange
// group and the HelloRetryRequest flag reach the JSON timing target and the -vv TLS block.
func TestTLSKeyExchangeOutput(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_ = conn.CloseRead(r.Context())
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	target, err := url.Parse("wss" + strings.TrimPrefix(srv.URL, "https"))
	require.NoError(t, err)

	client := NewClient(WithInsecure(true))
	result, err := client.MeasureLatency(t.Context(), target)
	require.NoError(t, err)
	require.NotNil(t, result.Result.TLSState)

	t.Run("json", func(t *testing.T) {
		c := &Client{output: OutputJSON}
		output := captureOutput(t, c, func() error {
			return c.PrintTimingResults(target, result)
		})
		tlsInfo := asMap(t, asMap(t, decodeJSONLine(t, output)["target"])["tls"])
		assert.NotEmpty(t, tlsInfo["curve"])
		assert.NotContains(t, tlsInfo, "hello_retry_request", "omitted when false")
	})

	t.Run("text -vv", func(t *testing.T) {
		c := &Client{verbosityLevel: 2}
		output := captureOutput(t, c, func() error {
			return c.PrintRequestDetails(result)
		})
		curve := result.Result.TLSState.CurveID.String()
		assert.Contains(t, output, "Key Exchange: "+curve)
		assert.Contains(t, output, "HelloRetryRequest: false")
	})

	t.Run("text -v", func(t *testing.T) {
		c := &Client{verbosityLevel: 1}
		output := captureOutput(t, c, func() error {
			return c.PrintRequestDetails(result)
		})
		assert.Contains(t, output, "TLS key exchange: ")
		assert.NotContains(t, output, "HelloRetryRequest")
	})

	t.Run("HelloRetryRequest wording matches between -v and -vv", func(t *testing.T) {
		res := sampleResult(t)
		res.TLSState.HelloRetryRequest = true
		hrr := &MeasurementResult{Result: res}
		for _, level := range []int{1, 2} {
			c := &Client{verbosityLevel: level, colorMode: "never"}
			output := captureOutput(t, c, func() error {
				return c.PrintRequestDetails(hrr)
			})
			assert.Contains(t, output, "HelloRetryRequest: true", "verbosity %d", level)
		}
	})
}

// TestTextOutputWriteError pins the write-error policy: text output propagates a failed write
// to the caller, as the JSON and raw paths do, so a failed write fails the run.
func TestTextOutputWriteError(t *testing.T) {
	t.Parallel()
	target, err := url.Parse("wss://example.test/ws")
	require.NoError(t, err)
	measured := func(t *testing.T) *MeasurementResult {
		t.Helper()
		return &MeasurementResult{Result: sampleResult(t), Response: "pong"}
	}

	tests := []struct {
		name  string
		opts  []Option
		print func(t *testing.T, c *Client) error
	}{
		{"request details", nil, func(t *testing.T, c *Client) error {
			return c.PrintRequestDetails(measured(t))
		}},
		{"request details -vv", []Option{WithVerbosity(2)}, func(t *testing.T, c *Client) error {
			return c.PrintRequestDetails(measured(t))
		}},
		{"timing", nil, func(t *testing.T, c *Client) error {
			return c.PrintTimingResults(target, measured(t))
		}},
		{"timing -v", []Option{WithVerbosity(1)}, func(t *testing.T, c *Client) error {
			return c.PrintTimingResults(target, measured(t))
		}},
		{"response", nil, func(t *testing.T, c *Client) error {
			return c.PrintResponse(measured(t))
		}},
		{"raw response", []Option{WithOutput(OutputRaw)}, func(t *testing.T, c *Client) error {
			return c.PrintResponse(measured(t))
		}},
		{"ping summary", nil, func(_ *testing.T, c *Client) error {
			return c.printPingSummary(&PingReport{Target: target, Sent: 1, Received: 1})
		}},
		{"check", nil, func(_ *testing.T, c *Client) error {
			return c.PrintCheckResults(&CheckReport{Target: target})
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := NewClient(append(tc.opts, WithStdout(failWriter{}), WithColorMode("never"))...)
			require.NoError(t, c.Validate())
			assert.ErrorIs(t, tc.print(t, c), errWriteFailed)
		})
	}

	t.Run("stream", func(t *testing.T) {
		t.Parallel()
		server := newBurstCloseServer(t, []string{"a", "b"})
		c := NewClient(WithMode(ModeStream), WithCount(0), WithTextMessages([]string{"start"}),
			WithStdout(failWriter{}))
		require.NoError(t, c.Validate())
		assert.ErrorIs(t, c.StreamSubscription(t.Context(), server), errWriteFailed)
	})
}
