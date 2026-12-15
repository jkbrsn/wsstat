package app

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jkbrsn/wsstat/v3"
)

// dialTimingSummary renders the one-line dial-phase breakdown for the ping header. The tls
// segment is omitted for ws:// targets (no TLS handshake).
func dialTimingSummary(result *wsstat.Result) string {
	segs := []string{
		"dns " + formatDuration(result.DNSLookup),
		"tcp " + formatDuration(result.TCPConnection),
	}
	if result.TLSHandshake > 0 {
		segs = append(segs, "tls "+formatDuration(result.TLSHandshake))
	}
	segs = append(segs, "ws "+formatDuration(result.WSHandshake))
	return strings.Join(segs, ", ")
}

// printPingHeader prints the "PING <url> (dns .. tcp .. ws ..)" line from the dial timings.
// JSON/raw output and -q suppress it (the dial breakdown is measure mode's job and stays out
// of the JSON contract in v1); -v adds the target/TLS request-detail block.
func (c *Client) printPingHeader(target *url.URL, result *wsstat.Result) error {
	if c.output != OutputText || c.quiet {
		return nil
	}
	fmt.Fprintf(c.out(), "%s %s (%s)\n",
		c.colorizeOrange("PING"), target.Redacted(), dialTimingSummary(result))
	// The header line is the dial breakdown, so it carries the same proxy caveat as measure
	// mode's timings. The request-detail block below adds the Proxy line only under -v.
	c.printWarnings(resultWarnings(result))
	if c.verbosityLevel >= 1 {
		return c.PrintRequestDetails(&MeasurementResult{Result: result})
	}
	return c.writeErr()
}

// printPingReply prints a single ping outcome. JSON emits one ping_reply record; text prints a
// colored line (green pong, orange timeout, red connection loss). -q suppresses text reply lines
// (the summary block is still printed), matching `ping -q`.
func (c *Client) printPingReply(
	seq int, rtt time.Duration, outcome pingOutcome, reason string,
) error {
	w := c.out()
	if c.output == OutputJSON {
		return c.printJSONLine(c.pingReplyJSONFor(seq, rtt, outcome, reason))
	}
	if c.output == OutputRaw || c.quiet {
		return nil
	}
	switch outcome {
	case pingPong:
		fmt.Fprintf(w, "%s seq=%d rtt=%s\n", c.colorizeGreen("pong:"), seq, formatDuration(rtt))
	case pingTimeout:
		fmt.Fprintf(w, "%s seq=%d (%s)\n", c.colorizeOrange("timeout:"), seq, c.pingTimeout())
	case pingDead:
		fmt.Fprintf(w, "%s seq=%d %s\n", c.colorizeRed("lost:"), seq, reason)
	default:
		// pingCanceled is handled before printing; nothing to render.
	}
	return c.writeErr()
}

// colorizeLossPct colors a loss percentage by severity: green at 0%, red at total loss,
// orange in between, mirroring the pong/timeout/lost reply-line colors.
func (c *Client) colorizeLossPct(pct float64) string {
	s := fmt.Sprintf("%.1f%%", pct)
	switch {
	case pct <= 0:
		return c.colorizeGreen(s)
	case pct >= pctScale:
		return c.colorizeRed(s)
	default:
		return c.colorizeOrange(s)
	}
}

// printPingSummary prints the closing statistics block. JSON emits one ping_summary record;
// text prints a "STATS <url> (...)" line mirroring the PING header, omitting the rtt line
// when no pong was received. Printed on every termination path, including under -q, where it is
// the only output and so skips the blank separator line.
func (c *Client) printPingSummary(report *PingReport) error {
	w := c.out()
	if c.output == OutputJSON {
		return c.printJSONLine(c.pingSummaryJSONFor(report))
	}
	if c.output == OutputRaw {
		return nil
	}
	if !c.quiet {
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "%s %s (%d sent, %d received, %s loss)\n",
		c.colorizeOrange("STATS"), report.Target.Redacted(),
		report.Sent, report.Received, c.colorizeLossPct(report.LossPct()))
	if report.Received > 0 {
		fmt.Fprintf(w, "rtt: min=%s avg=%s max=%s stddev=%s\n",
			c.colorizeGreen(msString(report.Min)+msUnit),
			c.colorizeGreen(msString(report.Avg)+msUnit),
			c.colorizeGreen(msString(report.Max)+msUnit),
			c.colorizeGreen(msString(report.Stddev)+msUnit))
	}
	return c.writeErr()
}
