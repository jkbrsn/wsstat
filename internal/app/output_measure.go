package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"unicode/utf8"

	"github.com/jkbrsn/wsstat/v3"
)

// buildTimingSummaryFromResult builds a timing summary from a result.
func (c *Client) buildTimingSummaryFromResult(u *url.URL, result *wsstat.Result) timingSummaryJSON {
	mode := "single"
	if c.count > 1 || (result != nil && result.MessageCount > 1) {
		mode = "mean"
	}
	summary := timingSummaryJSON{
		Schema:    JSONSchemaVersion,
		Type:      "timing",
		Mode:      mode,
		Counts:    timingCountsJSON{Requested: c.count},
		Durations: timingDurationsJSON{},
	}
	if result != nil {
		summary.Counts.Messages = result.MessageCount
		summary.Target = buildTimingTarget(result, u)
		summary.Durations.DNSLookup = msPtr(result.DNSLookup)
		summary.Durations.TCPConnection = msPtr(result.TCPConnection)
		summary.Durations.TLSHandshake = msPtr(result.TLSHandshake)
		summary.Durations.WSHandshake = msPtr(result.WSHandshake)
		summary.Durations.MessageRTT = msPtr(result.MessageRTT)
		summary.Durations.Total = msPtr(result.TotalTime)
		if timeline := buildTimingTimeline(result); timeline != nil {
			summary.Timeline = timeline
		}
		summary.Warnings = resultWarnings(result)
	}
	return summary
}

// printTimingResultsBasic prints a concise timing summary used for verbosity level 0.
func (c *Client) printTimingResultsBasic(result *wsstat.Result, count int) {
	w := c.out()
	const printValueTemp = "%s: %s\n"

	fmt.Fprintln(w)
	rttString := "Round-trip time"
	if count > 1 {
		rttString = "Mean round-trip time"
	}
	msgCountString := "message"
	if result.MessageCount > 1 {
		msgCountString = "messages"
	}
	fmt.Fprintf(w,
		"%s: %s (%d %s)\n",
		rttString,
		c.colorizeOrange(msString(result.MessageRTT)+msUnit),
		result.MessageCount,
		msgCountString)
	fmt.Fprintf(w,
		printValueTemp,
		"Total time",
		c.colorizeOrange(msString(result.TotalTime)+msUnit))
	fmt.Fprintln(w)
}

// printTimingResultsTiered formats and prints the WebSocket statistics to the terminal
// in a tiered fashion.
func (c *Client) printTimingResultsTiered(result *wsstat.Result, u *url.URL, label string) {
	w := c.out()
	const wssPrintTemplate = `
  DNS Lookup    TCP Connection    TLS Handshake    WS Handshake    %-17s
|%s  |      %s  |     %s  |    %s  |   %s  |
|           |                 |                |               |              |
|  DNS lookup:%s        |                |               |              |
|                 TCP connected:%s       |               |              |
|                                       TLS done:%s      |              |
|                                                        WS done:%s     |
-                                                                         Total:%s
`
	const wsPrintTemplate = `
  DNS Lookup    TCP Connection    WS Handshake    %-17s
|%s  |      %s  |    %s  |  %s   |
|           |                 |               |              |
|  DNS lookup:%s        |               |              |
|                 TCP connected:%s      |              |
|                                       WS done:%s     |
-                                                        Total:%s
`

	switch u.Scheme {
	case "wss":
		fmt.Fprintf(w, wssPrintTemplate,
			label,
			c.colorizeGreen(formatPadLeft(result.DNSLookup)),
			c.colorizeGreen(formatPadLeft(result.TCPConnection)),
			c.colorizeGreen(formatPadLeft(result.TLSHandshake)),
			c.colorizeGreen(formatPadLeft(result.WSHandshake)),
			c.colorizeGreen(formatPadLeft(result.MessageRTT)),
			c.colorizeGreen(formatPadRight(result.DNSLookupDone)),
			c.colorizeGreen(formatPadRight(result.TCPConnected)),
			c.colorizeGreen(formatPadRight(result.TLSHandshakeDone)),
			c.colorizeGreen(formatPadRight(result.WSHandshakeDone)),
			c.colorizeOrange(formatPadRight(result.TotalTime)),
		)
	default:
		// ws as default
		fmt.Fprintf(w, wsPrintTemplate,
			label,
			c.colorizeGreen(formatPadLeft(result.DNSLookup)),
			c.colorizeGreen(formatPadLeft(result.TCPConnection)),
			c.colorizeGreen(formatPadLeft(result.WSHandshake)),
			c.colorizeGreen(formatPadLeft(result.MessageRTT)),
			c.colorizeGreen(formatPadRight(result.DNSLookupDone)),
			c.colorizeGreen(formatPadRight(result.TCPConnected)),
			c.colorizeGreen(formatPadRight(result.WSHandshakeDone)),
			c.colorizeOrange(formatPadRight(result.TotalTime)),
		)
	}
	fmt.Fprintln(w)
}

// PrintResponse prints the WebSocket server response to stdout, returning any
// write error so a failed or closed stdout propagates as a non-zero exit.
// Output depends on the configured output contract:
//   - json: structured JSON envelope with schema_version
//   - raw: payload bytes verbatim, no label/color/newline (structured JSON-RPC
//     responses are re-marshaled compactly, since the original frame bytes are
//     decoded before reaching this layer)
//   - text: "Response:" label; any JSON body (JSON-RPC or plain) rendered per
//     --body (auto pretty, compact one-line), non-JSON printed as-is
//
// Does nothing if result is nil or result.Response is nil.
func (c *Client) PrintResponse(result *MeasurementResult) error {
	if result == nil || result.Response == nil {
		return nil
	}

	response := result.Response

	switch c.output {
	case OutputJSON:
		return c.printJSONLine(responseOutputJSON{
			Schema:    JSONSchemaVersion,
			Type:      "response",
			RPCMethod: c.rpcMethod,
			Payload:   normalizeResponseForJSON(response),
		})
	case OutputRaw:
		return c.writeRaw(rawResponseBytes(response))
	}

	const labelText = "Response: "
	baseMessage := c.colorizeOrange("Response") + ": "
	prefixWidth := utf8.RuneCountInString(labelText)
	if c.quiet {
		baseMessage = ""
		prefixWidth = 0
	}
	clip := func(s string) string { return c.clipBodyWithPrefix(s, prefixWidth) }

	compact := c.body == BodyCompact
	// renderBody applies --body (auto pretty / compact one-line) to any JSON
	// payload, falling back to the plain text when it is not JSON. This matches
	// how stream messages are rendered, so a measured response that happens to be
	// JSON (not only JSON-RPC) is shaped by --body too.
	renderBody := func(data []byte, fallback string) string {
		if formatted, ferr := renderJSON(data, compact); ferr == nil {
			return formatted
		}
		return fallback
	}
	var err error
	emit := func(body string) {
		_, err = fmt.Fprintf(c.out(), "%s%s\n", baseMessage, clip(body))
	}
	switch v := response.(type) {
	case map[string]any:
		if _, isJSON := v["jsonrpc"]; isJSON || c.rpcMethod != "" {
			responseJSON, merr := json.Marshal(v)
			if merr != nil {
				return fmt.Errorf("failed to marshal response: %w", merr)
			}
			emit(renderBody(responseJSON, string(responseJSON)))
		} else {
			emit(fmt.Sprintf("%v", v))
		}
	case []any:
		emit(fmt.Sprintf("%v", v))
	case []byte:
		emit(renderBody(v, string(v)))
	case string:
		emit(renderBody([]byte(v), v))
	default:
		emit(fmt.Sprintf("%v", v))
	}
	if err != nil {
		return fmt.Errorf("failed to write response: %w", err)
	}
	return nil
}

// RecordResponse appends a measured response payload to the response sink (see
// recordResponse). It is a no-op when no sink is configured or the result carries no
// response (e.g. ping-mode measure), so a measure run with --file but no payload simply
// produces an empty file.
func (c *Client) RecordResponse(result *MeasurementResult) error {
	if c.respSink == nil || result == nil || result.Response == nil {
		return nil
	}
	return c.writeResponseLine(rawResponseBytes(result.Response))
}

// rawResponseBytes renders a measured response as verbatim bytes for the raw
// output contract. Structured (JSON-RPC) responses are marshaled compactly.
func rawResponseBytes(v any) []byte {
	switch r := v.(type) {
	case []byte:
		return r
	case string:
		return []byte(r)
	case json.RawMessage:
		return []byte(r)
	default:
		if b, err := json.Marshal(r); err == nil {
			return b
		}
		return fmt.Appendf(nil, "%v", r)
	}
}

// PrintTimingResults prints connection timing statistics to stdout.
// Output format depends on client configuration:
//   - JSON mode: outputs structured timing JSON with schema_version
//   - verbosity 0: outputs simple round-trip time and total
//   - verbosity 1+: outputs detailed timing diagram showing all phases
//
// Returns an error if result is nil or contains no result data.
func (c *Client) PrintTimingResults(u *url.URL, result *MeasurementResult) error {
	if result == nil || result.Result == nil {
		return errors.New("no results available")
	}

	if c.quiet {
		return nil
	}

	if c.output == OutputJSON {
		return c.printJSONLine(c.buildTimingSummaryFromResult(u, result.Result))
	}
	// Raw emits payload bytes only; no timing report.
	if c.output == OutputRaw {
		return nil
	}

	c.printWarnings(resultWarnings(result.Result))

	switch {
	case c.verbosityLevel <= 0:
		c.printTimingResultsBasic(result.Result, c.count)
	default:
		rttLabel := "Message RTT"
		if c.count > 1 || result.Result.MessageCount > 1 {
			rttLabel = "Mean Message RTT"
		}
		c.printTimingResultsTiered(result.Result, u, rttLabel)
	}

	return c.writeErr()
}
