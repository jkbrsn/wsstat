package app

import (
	"errors"
	"fmt"
	"strings"
)

// checkWarnings collects the non-fatal caveats attached to a check run. Returns nil when there
// is nothing to warn about.
func checkWarnings(report *CheckReport) []string {
	if report == nil {
		return nil
	}
	warn := proxyWarning(report.Proxy, checkProxyCaveat)
	if warn == "" {
		return nil
	}
	return []string{warn}
}

// checkLabels maps each check ID to a short human label shown at default verbosity. The dynamic
// per-run detail (a passing/failing reason) is appended only under -v.
var checkLabels = map[string]string{
	checkUpgrade:       "101 upgrade",
	checkAccept:        "Sec-WebSocket-Accept valid",
	checkHeaders:       "Upgrade/Connection headers",
	checkSubprotoNone:  "subprotocol (none offered)",
	checkSubprotoEcho:  "subprotocol echo",
	checkDeflate:       "permessage-deflate",
	checkVersionReject: "unsupported version rejected",
	checkPingPong:      "ping/pong",
	checkFragmentation: "fragmented text",
	checkCloseEcho:     "close handshake",
}

// PrintCheckResults renders a check report to stdout. JSON emits exactly one check_report
// record; text prints the grouped pass/warn/fail layout (or, under -q, only the summary line).
func (c *Client) PrintCheckResults(report *CheckReport) error {
	if report == nil {
		return errors.New("no check report available")
	}
	if c.output == OutputJSON {
		return c.printJSONLine(buildCheckReportJSON(report))
	}
	c.printCheckText(report)
	return c.writeErr()
}

// printCheckText prints the grouped text report under a "CHECK <url>" line, mirroring ping's
// PING header. Group headers are emitted as entries cross a group boundary (entries arrive in
// canonical catalog order, grouped by prefix).
func (c *Client) printCheckText(report *CheckReport) {
	w := c.out()
	if c.quiet {
		fmt.Fprintln(w, checkSummaryLine(report))
		return
	}
	if report.Target != nil {
		fmt.Fprintf(w, "%s %s\n", c.colorizeOrange("CHECK"), report.Target.Redacted())
	}
	c.printWarnings(checkWarnings(report))
	group := ""
	for _, e := range report.Entries {
		if e.Group != group {
			group = e.Group
			fmt.Fprintln(w, c.colorizeOrange(groupHeading(group)))
		}
		fmt.Fprintln(w, c.checkLine(e))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, checkSummaryLine(report))
}

// checkLine renders one check entry. Default verbosity shows the marker and static label; -v
// appends the dynamic detail and the wall time spent on the check.
func (c *Client) checkLine(e CheckEntry) string {
	label := checkLabels[e.ID]
	if label == "" {
		label = e.ID
	}
	line := fmt.Sprintf("  %s %s", c.checkMarker(e.Status), label)
	if c.verbosityLevel < 1 {
		return line
	}
	if e.Detail != "" {
		line += "  " + e.Detail
	}
	if e.Took > 0 {
		line += fmt.Sprintf(" (%s)", formatDuration(e.Took))
	}
	return line
}

// checkMarker returns the status marker: colored glyphs when color is enabled, ASCII tokens
// (padded to a common width for alignment) otherwise.
func (c *Client) checkMarker(s CheckStatus) string {
	if !c.colorEnabled() {
		switch s {
		case CheckPass:
			return "ok  "
		case CheckWarn:
			return "warn"
		case CheckFail:
			return "FAIL"
		default:
			return "skip"
		}
	}
	switch s {
	case CheckPass:
		return c.colorizeGreen("✓") // check mark
	case CheckWarn:
		return c.colorizeOrange("⚠") // warning sign
	case CheckFail:
		return c.colorizeRed("✗") // ballot X
	default:
		return "-" // skip
	}
}

// groupHeading capitalizes a check group name for its section header.
func groupHeading(group string) string {
	if group == "" {
		return group
	}
	return strings.ToUpper(group[:1]) + group[1:]
}

// checkSummaryLine renders the closing "N passed, M warning(s), K failed" tally, appending a
// skipped count only when any check was skipped.
func checkSummaryLine(report *CheckReport) string {
	parts := []string{
		fmt.Sprintf("%d passed", report.Passed()),
		fmt.Sprintf("%d %s", report.Warned(), pluralize("warning", report.Warned())),
		fmt.Sprintf("%d failed", report.Failed()),
	}
	if report.Skipped() > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", report.Skipped()))
	}
	return strings.Join(parts, ", ")
}

// pluralize appends an "s" to word unless n is exactly one.
func pluralize(word string, n int) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// buildCheckReportJSON assembles the check_report JSON record from a report.
func buildCheckReportJSON(report *CheckReport) checkReportJSON {
	out := checkReportJSON{
		Schema:   JSONSchemaVersion,
		Type:     "check_report",
		Proxy:    report.Proxy,
		Passed:   report.Passed(),
		Warned:   report.Warned(),
		Failed:   report.Failed(),
		Skipped:  report.Skipped(),
		Warnings: checkWarnings(report),
	}
	if report.Target != nil {
		out.URL = report.Target.String()
	}
	out.Checks = make([]checkEntryJSON, 0, len(report.Entries))
	for _, e := range report.Entries {
		out.Checks = append(out.Checks, checkEntryJSON{
			ID:     e.ID,
			Group:  e.Group,
			Status: e.Status.String(),
			Detail: e.Detail,
			TookMs: msFloat(e.Took),
		})
	}
	return out
}
