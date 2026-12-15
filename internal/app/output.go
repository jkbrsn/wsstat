package app

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jkbrsn/wsstat/v3"
	"github.com/jkbrsn/wsstat/v3/internal/app/color"
	"github.com/mattn/go-isatty"
	"golang.org/x/term"
)

// resultWarnings collects non-fatal standards warnings surfaced from a measurement Result, for
// display in both text and JSON output. Returns nil when there is nothing to warn about.
func resultWarnings(result *wsstat.Result) []string {
	if result == nil {
		return nil
	}
	var warnings []string
	if result.InvalidUTF8Frames > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"%d inbound text frame(s) failed UTF-8 validation", result.InvalidUTF8Frames))
	}
	if warn := proxyWarning(result.Proxy, wsstat.ProxyTimingCaveat); warn != "" {
		warnings = append(warnings, warn)
	}
	return warnings
}

// proxyWarning renders the caveat for a proxied run, or "" when the run was direct. The results
// are still reported, so say plainly what they describe: silently attributing a proxy hop to the
// target is the failure mode worth warning about.
func proxyWarning(proxy, caveat string) string {
	if proxy == "" {
		return ""
	}
	return fmt.Sprintf("routed through proxy %s; %s", proxy, caveat)
}

// printWarnings prints each warning as a "warning: ..." line, the text-mode counterpart of the
// warnings array carried by the JSON records.
func (c *Client) printWarnings(warnings []string) {
	for _, warn := range warnings {
		fmt.Fprintf(c.out(), "%s %s\n", c.colorizeOrange("warning:"), warn)
	}
}

// colorEnabled returns true if color output is enabled, based on both color mode and terminal
// detection.
func (c *Client) colorEnabled() bool {
	switch c.colorMode {
	case "always":
		return true
	case "auto", "":
	default:
		// never
		return false
	}

	if _, disabled := os.LookupEnv("NO_COLOR"); disabled {
		return false
	}

	fd, ok := fdOf(c.stdoutW())
	return ok && (isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd))
}

// fdOf returns the file descriptor behind w, when w is a file. Terminal detection (color,
// --clip) only applies to file-backed output; any other writer is treated as not a terminal.
func fdOf(w io.Writer) (uintptr, bool) {
	f, ok := w.(interface{ Fd() uintptr })
	if !ok {
		return 0, false
	}
	return f.Fd(), true
}

// colorizeOrange returns the text with orange color applied if color output is enabled.
func (c *Client) colorizeOrange(text string) string {
	if !c.colorEnabled() {
		return text
	}
	return color.WSOrange.Sprint(text)
}

// colorizeGreen returns the text with green color applied if color output is enabled.
func (c *Client) colorizeGreen(text string) string {
	if !c.colorEnabled() {
		return text
	}
	return color.TeaGreen.Sprint(text)
}

// colorizeRed returns the text with red color applied if color output is enabled. Used for
// ping connection-death lines.
func (c *Client) colorizeRed(text string) string {
	if !c.colorEnabled() {
		return text
	}
	return color.Red.Sprint(text)
}

// printJSONLine prints a JSON line.
func (c *Client) printJSONLine(payload any) error {
	data, err := marshalJSON(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal JSON output: %w", err)
	}
	if _, err := c.out().Write(append(data, '\n')); err != nil {
		return fmt.Errorf("failed to write JSON output: %w", err)
	}
	return nil
}

// truncMarker is appended to lines clipped to terminal width.
const truncMarker = "..."

// writeRaw writes payload bytes to the output verbatim: no label, color, or trailing
// newline. Used by the raw output contract in both measure and stream modes.
//
// Raw adds nothing, ever. Payloads may be binary frames, so any injected delimiter
// (e.g. a per-frame newline) would corrupt them and is ambiguous for text payloads
// that contain newlines. Stream frames are therefore concatenated undelimited; the
// JSON output contract (one NDJSON envelope per frame) is the parseable path.
func (c *Client) writeRaw(b []byte) error {
	if _, err := c.out().Write(b); err != nil {
		return fmt.Errorf("failed to write raw output: %w", err)
	}
	return nil
}

// clipBody clips each line of a (possibly multi-line) rendered body to the
// terminal width when --clip is set and stdout is a terminal. When clipping is
// disabled or the width cannot be determined (e.g. piped/redirected output), s
// is returned unchanged.
func (c *Client) clipBody(s string) string {
	return c.clipBodyWithPrefix(s, 0)
}

// clipBodyWithPrefix behaves like clipBody but reserves prefixWidth columns on
// the first line for a label printed before the body (e.g. a colored "Response: "
// that cannot itself be clipped without corrupting its ANSI codes). Continuation
// lines of a multi-line body get the full width.
func (c *Client) clipBodyWithPrefix(s string, prefixWidth int) string {
	if !c.clip {
		return s
	}
	width := c.terminalWidth()
	if width <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		w := width
		if i == 0 {
			if w -= prefixWidth; w < 0 {
				w = 0
			}
		}
		lines[i] = clipToWidth(line, w)
	}
	return strings.Join(lines, "\n")
}

// terminalWidth returns the column count of the output, or 0 when the output is not
// a terminal or its size cannot be determined.
func (c *Client) terminalWidth() int {
	f, ok := fdOf(c.stdoutW())
	if !ok {
		return 0
	}
	fd := int(f)
	if !term.IsTerminal(fd) {
		return 0
	}
	w, _, err := term.GetSize(fd)
	if err != nil {
		return 0
	}
	return w
}

// clipToWidth shortens s to at most width display columns (counted as runes),
// replacing the tail with truncMarker when truncation occurs.
func clipToWidth(s string, width int) string {
	if width <= 0 || utf8.RuneCountInString(s) <= width {
		return s
	}
	markerLen := utf8.RuneCountInString(truncMarker)
	if width <= markerLen {
		return string([]rune(truncMarker)[:width])
	}
	keep := width - markerLen
	runes := 0
	for i := range s {
		if runes == keep {
			return s[:i] + truncMarker
		}
		runes++
	}
	return s
}

// printVerbose prints the request details with verbosity level 1.
func (c *Client) printVerbose(result *wsstat.Result) {
	w := c.out()
	const printValueTemp = "%s: %s\n"

	fmt.Fprintf(w, printValueTemp, c.colorizeOrange("Host"), result.URL.Hostname())
	for _, values := range result.IPs {
		fmt.Fprintf(w, printValueTemp, c.colorizeOrange("IP"), values)
	}
	if result.Proxy != "" {
		fmt.Fprintf(w, printValueTemp, c.colorizeOrange("Proxy"), result.Proxy)
	}
	// Only measure mode has a round-trip count; stream and ping print a dial-time snapshot.
	if c.mode == ModeMeasure {
		fmt.Fprintf(w, "%s: %d\n", c.colorizeOrange("Messages sent"), result.MessageCount)
	}
	for key, values := range result.RequestHeaders {
		if key == "Sec-WebSocket-Version" {
			fmt.Fprintf(w, printValueTemp,
				c.colorizeOrange("WS version"), strings.Join(values, ", "))
		}
	}
	if result.TLSState != nil {
		fmt.Fprintf(w, printValueTemp,
			c.colorizeOrange("TLS version"), tls.VersionName(result.TLSState.Version))
		if result.TLSState.CurveID != 0 {
			fmt.Fprintf(w, printValueTemp,
				c.colorizeOrange("TLS key exchange"), result.TLSState.CurveID)
		}
		if result.TLSState.HelloRetryRequest {
			fmt.Fprintf(w, "%s: %t\n", c.colorizeOrange("HelloRetryRequest"), true)
		}
	}
}

// printVVerbose prints the request details with verbosity level 2.
func (c *Client) printVVerbose(result *wsstat.Result) {
	w := c.out()
	const printIndentedValueTemp = "  %s: %s\n"

	fmt.Fprintln(w, c.colorizeOrange("Target"))
	fmt.Fprintf(w, printIndentedValueTemp, c.colorizeGreen("Host"), result.URL.Hostname())
	for _, ip := range result.IPs {
		fmt.Fprintf(w, printIndentedValueTemp, c.colorizeGreen("IP"), ip)
	}
	if result.Proxy != "" {
		fmt.Fprintf(w, printIndentedValueTemp, c.colorizeGreen("Proxy"), result.Proxy)
	}
	if c.mode == ModeMeasure {
		fmt.Fprintf(w, "  %s: %d\n", c.colorizeGreen("Messages sent"), result.MessageCount)
	}
	fmt.Fprintln(w)
	if result.TLSState != nil {
		fmt.Fprintln(w, c.colorizeOrange("TLS"))
		fmt.Fprintf(w, printIndentedValueTemp,
			c.colorizeGreen("Version"), tls.VersionName(result.TLSState.Version))
		fmt.Fprintf(w, printIndentedValueTemp,
			c.colorizeGreen("Cipher Suite"), tls.CipherSuiteName(result.TLSState.CipherSuite))
		if result.TLSState.CurveID != 0 {
			fmt.Fprintf(w, printIndentedValueTemp,
				c.colorizeGreen("Key Exchange"), result.TLSState.CurveID)
		}
		fmt.Fprintf(w, "  %s: %t\n",
			c.colorizeGreen("HelloRetryRequest"), result.TLSState.HelloRetryRequest)
		for i, cert := range result.TLSState.PeerCertificates {
			fmt.Fprintf(w, "  %s: %d\n", c.colorizeGreen("Certificate"), i+1)
			fmt.Fprintf(w, "    Subject: %s\n", cert.Subject)
			fmt.Fprintf(w, "    Issuer: %s\n", cert.Issuer)
			fmt.Fprintf(w, "    Not Before: %s\n", cert.NotBefore)
			fmt.Fprintf(w, "    Not After: %s\n", cert.NotAfter)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, c.colorizeOrange("Request headers"))
	c.printHeaders(result.RequestHeaders)
	fmt.Fprintln(w, c.colorizeOrange("Response headers"))
	c.printHeaders(result.ResponseHeaders)
}

// printHeaders prints one indented line per header for -vv output, sorted by name so runs
// diff cleanly. Values keep their wire order and are masked per headerValue.
func (c *Client) printHeaders(h http.Header) {
	for _, key := range slices.Sorted(maps.Keys(h)) {
		fmt.Fprintf(c.out(), "  %s: %s\n", c.colorizeGreen(key), c.headerValue(key, h[key]))
	}
}

// sensitiveHeaders are the standard header names whose values are masked in -vv output
// unless --show-secrets is set. Compared case-insensitively against the canonical form.
var sensitiveHeaders = map[string]bool{
	"Authorization":       true,
	"Proxy-Authorization": true,
	"Cookie":              true,
	"Set-Cookie":          true,
}

// sensitiveHeaderSubstrings flag non-standard credential headers (e.g. X-Api-Key,
// X-Auth-Token, X-Amz-Security-Token) that the standard set above misses; many WS/RPC
// endpoints authenticate via custom headers. Matched case-insensitively as substrings of
// the header name, so masking errs toward over-redacting (revealed by --show-secrets).
var sensitiveHeaderSubstrings = []string{
	"auth", "cookie", "token", "secret", "api-key", "apikey", "password",
}

// isSensitiveHeader reports whether a header's value should be masked in -vv output.
func isSensitiveHeader(key string) bool {
	canonical := http.CanonicalHeaderKey(key)
	if sensitiveHeaders[canonical] {
		return true
	}
	lower := strings.ToLower(canonical)
	for _, s := range sensitiveHeaderSubstrings {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

// headerValue renders a header's values for -vv output, masking sensitive ones unless
// --show-secrets is set.
func (c *Client) headerValue(key string, values []string) string {
	if !c.showSecrets && isSensitiveHeader(key) {
		return "[redacted]"
	}
	return strings.Join(values, ", ")
}

// PrintRequestDetails prints connection and request information to stdout.
// Output verbosity is controlled by client configuration:
//   - verbosity 0: host and IP only
//   - verbosity 1: adds all IPs, proxy, message count (measure mode only), TLS version
//   - verbosity 2+: adds full TLS details, certificates, and all headers
//
// In JSON format mode, this outputs nothing (details are in timing JSON).
// Returns an error if result is nil or contains no result data.
func (c *Client) PrintRequestDetails(result *MeasurementResult) error {
	w := c.out()
	if result == nil || result.Result == nil {
		return errors.New("no results available")
	}
	if c.quiet {
		return nil
	}
	// JSON puts request details in the timing envelope; raw emits payload bytes
	// only. Both suppress the human request-detail block.
	if c.output == OutputJSON || c.output == OutputRaw {
		return nil
	}

	fmt.Fprintln(w)

	switch {
	case c.verbosityLevel >= 2:
		c.printVVerbose(result.Result)
	case c.verbosityLevel >= 1:
		c.printVerbose(result.Result)
	default:
		fmt.Fprintf(w, "%s: %s\n", c.colorizeGreen("Host"), result.Result.URL.Hostname())
		if len(result.Result.IPs) > 0 {
			fmt.Fprintf(w, "%s:   %s\n", c.colorizeGreen("IP"), result.Result.IPs[0])
		}
	}

	return c.writeErr()
}

// writeResponseLine appends one response payload to the response sink as a single NDJSON line.
// It is a no-op when no sink is configured. JSON payloads are compacted to one line so a
// stream of JSON-RPC responses is valid .jsonl; non-JSON payloads are written verbatim. The
// trailing newline delimits records and assumes text/JSON frames (binary frames, like the raw
// output contract, are not newline-safe).
func (c *Client) writeResponseLine(data []byte) error {
	if c.respSink == nil {
		return nil
	}
	line := data
	if compact, err := renderJSON(data, true); err == nil {
		line = []byte(compact)
	}
	if _, err := c.respSink.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("failed to write response file: %w", err)
	}
	return nil
}
