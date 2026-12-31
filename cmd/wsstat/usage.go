package main

import (
	"fmt"
	"io"
)

// revive:disable:line-length-limit aligned help text

// usageHeading is the "USAGE:" section header shared across subcommand help text.
const usageHeading = "USAGE:"

// Subcommand names, used to vary the shared help sections per mode.
const (
	modeMeasure = "measure"
	modeStream  = "stream"
	modePing    = "ping"
	modeCheck   = "check"
)

// printHelpFor prints command-specific usage when a known subcommand name follows
// `help`/`-h`/`--help` (e.g. `wsstat help stream`), falling back to the top-level usage.
func printHelpFor(rest []string, w io.Writer) {
	if len(rest) > 0 {
		switch rest[0] {
		case modeMeasure:
			printMeasureUsage(w)
			return
		case modeStream:
			printStreamUsage(w)
			return
		case modePing:
			printPingUsage(w)
			return
		case modeCheck:
			printCheckUsage(w)
			return
		}
	}
	printTopUsage(w)
}

// printTopUsage prints the top-level usage listing the two subcommands.
func printTopUsage(w io.Writer) {
	fmt.Fprintf(w, "wsstat %s\n", version)
	fmt.Fprintln(w, "Measure latency on WebSocket connections")
	fmt.Fprintln(w)
	fmt.Fprintln(w, usageHeading)
	fmt.Fprintln(w, "  wsstat <url>                    measure connection latency (bare form)")
	fmt.Fprintln(w, "  wsstat measure [options] <url>  measure connection latency")
	fmt.Fprintln(w, "  wsstat stream  [options] <url>  stream subscription events")
	fmt.Fprintln(w, "  wsstat ping    [options] <url>  ping/pong latency over time")
	fmt.Fprintln(w, "  wsstat check   [options] <url>  RFC 6455 conformance checks")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "COMMANDS:")
	fmt.Fprintln(w, "  measure   send ping/text/JSON-RPC and report timing (DNS, TCP, TLS, WS, RTT)")
	fmt.Fprintln(w, "  stream    keep the connection open and forward incoming frames")
	fmt.Fprintln(w, "  ping      send a ping frame every interval and report per-ping RTT + a summary")
	fmt.Fprintln(w, "  check     run observational RFC 6455 conformance checks and report pass/warn/fail")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  --version                       print program version and exit")
	fmt.Fprintln(w, "  -h, --help                      show this help")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "EXIT CODES:")
	fmt.Fprintln(w, "  0   success (also --help and --version)")
	fmt.Fprintln(w, "  1   runtime failure (dial, measurement, stream, or output write)")
	fmt.Fprintln(w, "  2   usage error (bad flag or argument)")
	fmt.Fprintln(w, "  3   one or more checks failed (check mode)")
	fmt.Fprintln(w, "  130 interrupted (second Ctrl-C forces teardown)")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Under -o json a runtime failure (exit 1) prints a {\"type\":\"error\"} envelope to stdout.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Run 'wsstat measure -h', 'wsstat stream -h', 'wsstat ping -h', or 'wsstat check -h' for command-specific flags.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Examples:")
	fmt.Fprintln(w, "  wsstat wss://echo.example.com")
	fmt.Fprintln(w, "  wsstat measure -t \"ping\" wss://echo.example.com")
	fmt.Fprintln(w, "  wsstat measure --rpc-method eth_blockNumber wss://rpc.example.com/ws")
	fmt.Fprintln(w, "  wsstat stream --summary-interval 5s wss://stream.example.com/feed")
	fmt.Fprintln(w, "  wsstat stream --once -o json wss://api.example.com/ws")
	fmt.Fprintln(w, "  wsstat ping -c 5 wss://echo.example.com")
	fmt.Fprintln(w, "  wsstat check wss://echo.example.com")
}

// The -t usage line differs per mode: stream sends each -t in order on the open
// connection; measure accepts exactly one.
const (
	textDescSingle     = "text message to send (@file or @- reads file/stdin)"
	textDescRepeatable = "text message to send (repeatable; @file or @- reads file/stdin)"
)

// printInputFlags prints the outbound-payload section with the mode's -t description.
func printInputFlags(w io.Writer, textDesc string) {
	fmt.Fprintln(w, "Input (choose one):")
	fmt.Fprintln(w, "      --rpc-method <string>      JSON-RPC method name to send (ids count from 1, jsonrpc=2.0)")
	fmt.Fprintln(w, "      --rpc-version <string>     JSON-RPC version for --rpc-method: 2.0 or 1.0 [default: 2.0]")
	fmt.Fprintln(w, "  -t, --text <string>            "+textDesc)
	fmt.Fprintln(w)
}

// printOutputFlags prints the output section for mode ("measure", "stream", "ping", "check").
// Ping and check have no response payloads, so --file/--body/--clip and their notes are omitted
// and raw is hidden (rejected by validation); the stream-frame and rpc-decode raw notes appear
// only where they apply.
func printOutputFlags(w io.Writer, mode string) {
	noPayload := mode == modePing || mode == modeCheck

	fmt.Fprintln(w, "Output:")
	if noPayload {
		// No response payloads, so raw is rejected by validation and hidden here.
		fmt.Fprintln(w, "  -o, --output <string>          output contract: text or json [default: text]")
	} else {
		fmt.Fprintln(w, "  -o, --output <string>          output contract: text, json, raw [default: text]")
	}
	if !noPayload {
		fmt.Fprintln(w, "  -f, --file <path>              also record response payloads to PATH as NDJSON (fails if PATH exists)")
		fmt.Fprintln(w, "      --body <string>            text body rendering: auto, compact [default: auto]")
		fmt.Fprintln(w, "      --clip                     clip each rendered line to terminal width (TTY only)")
	}
	switch mode {
	case modePing:
		fmt.Fprintln(w, "  -q, --quiet                    suppress per-ping lines; print only the summary")
	case modeCheck:
		fmt.Fprintln(w, "  -q, --quiet                    suppress per-check lines; print only the summary")
	default:
		fmt.Fprintln(w, "  -q, --quiet                    suppress all output except the response")
	}
	if mode == modeCheck {
		// Check prints the same at -vv as -v, so the -vv and --show-secrets lines are hidden.
		fmt.Fprintln(w, "  -v, --verbose                  show per-check detail and timing")
	} else {
		fmt.Fprintln(w, "  -v, --verbose                  increase verbosity (level 1)")
		fmt.Fprintln(w, "  -vv                            increase verbosity (level 2)")
		fmt.Fprintln(w, "      --show-secrets             show sensitive header values in -vv (masked by default)")
	}
	fmt.Fprintln(w, "      --color <string>           color output: auto, always, never [default: auto]")
	fmt.Fprintln(w)
	switch {
	case mode == modeCheck:
		fmt.Fprintln(w, "  Note: -q, -v apply only to -o text; -o json is schema-stable.")
	case noPayload:
		fmt.Fprintln(w, "  Note: --show-secrets, -q, -v, -vv apply only to -o text; -o json is schema-stable.")
	default:
		fmt.Fprintln(w, "  Note: --body, --clip, --show-secrets, -q, -v, -vv apply only to -o text; -o json is schema-stable.")
	}
	fmt.Fprintln(w, "        NO_COLOR (any value) in the environment forces color off under --color auto.")
	if !noPayload {
		fmt.Fprintln(w, "        -o raw with --rpc-method emits the response frame as compact JSON.")
	}
	if mode == modeStream {
		fmt.Fprintln(w, "        -o raw concatenates stream frames undelimited (binary-safe); use -o json for delimited streaming.")
	}
	if !noPayload {
		fmt.Fprintln(w, "        --file is additive and orthogonal to -o: it records response bodies only; summaries and chrome still go to stdout.")
	}
	fmt.Fprintln(w)
}

// printConnectionFlags prints the dial- and transport-level section. mode drops the flags a
// subcommand rejects (check: --max-message-size).
func printConnectionFlags(w io.Writer, mode string) {
	fmt.Fprintln(w, "Connection:")
	fmt.Fprintln(w, "  -H, --header <string>          HTTP header to include (repeatable; \"Key: Value\")")
	fmt.Fprintln(w, "      --resolve <string>         resolve host:port to address (repeatable; \"HOST:PORT:ADDRESS\")")
	fmt.Fprintln(w, "  -k, --insecure                 skip TLS certificate verification (use with caution)")
	fmt.Fprintln(w, "      --timeout <duration>       read/dial timeout (e.g., 30s, 1m) [default: 5s]")
	fmt.Fprintln(w, "      --close-timeout <duration> max wait for the peer's close echo [default: 3s; capped at 5s]")
	if mode != modeCheck {
		fmt.Fprintln(w, "      --max-message-size <size>  max inbound message, e.g. 512K or 16M [default: 16M]; -1 disables")
	}
	fmt.Fprintln(w, "      --subprotocol <name>       WebSocket subprotocol(s) to negotiate (comma-separated)")
	fmt.Fprintln(w, "      --validate-utf8            validate UTF-8 on inbound text frames; warn on violations")
	fmt.Fprintln(w)
}

// printDiagnosticFlags prints the diagnostics section (identical everywhere).
func printDiagnosticFlags(w io.Writer) {
	fmt.Fprintln(w, "Diagnostics:")
	fmt.Fprintln(w, "      --debug                    emit core debug logs to stderr (independent of -v/-vv)")
	fmt.Fprintln(w, "      --version                  print program version and exit")
}

// printMeasureUsage prints usage for the measure subcommand.
func printMeasureUsage(w io.Writer) {
	fmt.Fprintln(w, "wsstat measure - measure WebSocket connection latency")
	fmt.Fprintln(w)
	fmt.Fprintln(w, usageHeading)
	fmt.Fprintln(w, "  wsstat measure [options] <url>")
	fmt.Fprintln(w, "  wsstat [options] <url>   (bare form)")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Measure:")
	fmt.Fprintln(w, "  -c, --count <int>              number of interactions to perform [default: 1; >= 1]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Note: timing is aggregated across all interactions; the response shown is the first.")
	fmt.Fprintln(w, "        Repeated -t requires the stream subcommand; measure sends a single message.")
	fmt.Fprintln(w)
	printInputFlags(w, textDescSingle)
	printOutputFlags(w, modeMeasure)
	printConnectionFlags(w, modeMeasure)
	printDiagnosticFlags(w)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Verbosity Levels (text output):")
	fmt.Fprintln(w, "  (default)                      minimal request info with summary timings")
	fmt.Fprintln(w, "  -v                             adds target/TLS summaries and timing diagram")
	fmt.Fprintln(w, "  -vv                            includes full TLS certificates and headers")
}

// printStreamUsage prints usage for the stream subcommand.
func printStreamUsage(w io.Writer) {
	fmt.Fprintln(w, "wsstat stream - stream WebSocket subscription events")
	fmt.Fprintln(w)
	fmt.Fprintln(w, usageHeading)
	fmt.Fprintln(w, "  wsstat stream [options] <url>")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Stream:")
	fmt.Fprintln(w, "  -c, --count <int>              number of events to receive [default: 0 = unlimited]")
	fmt.Fprintln(w, "      --once                     exit after the first event")
	fmt.Fprintln(w, "      --send-delay <duration>    delay between successive -t sends [default: 1s]")
	fmt.Fprintln(w, "  -b, --buffer <int>             delivery buffer size in messages [default: 32]")
	fmt.Fprintln(w, "      --summary-interval <duration>")
	fmt.Fprintln(w, "                                 print stat summaries every interval (e.g., 5s, 1m) [default: disabled]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Note: -t may be repeated; each message is sent in order on the same connection, --send-delay apart.")
	fmt.Fprintln(w, "        If the receive limit (-c, --once) is reached first, remaining sends are skipped.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Exit 1 if the stream ends without Ctrl-C before -c events arrived, or (with -c 0) on any")
	fmt.Fprintln(w, "  close other than normal (1000) or going away (1001); otherwise exit 0.")
	fmt.Fprintln(w)
	printInputFlags(w, textDescRepeatable)
	printOutputFlags(w, modeStream)
	printConnectionFlags(w, modeStream)
	printDiagnosticFlags(w)
}

// printPingUsage prints usage for the ping subcommand.
func printPingUsage(w io.Writer) {
	fmt.Fprintln(w, "wsstat ping - continuous WebSocket ping/pong latency monitoring")
	fmt.Fprintln(w)
	fmt.Fprintln(w, usageHeading)
	fmt.Fprintln(w, "  wsstat ping [options] <url>")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Ping:")
	fmt.Fprintln(w, "  -c, --count <int>              number of pings to send [default: 0 = until interrupted]")
	fmt.Fprintln(w, "  -i, --interval <duration>      delay between pings, e.g. 500ms, 2s [0 = default (1s); min 10ms]")
	fmt.Fprintln(w, "  -w, --deadline <duration>      max total run time, e.g. 10s [default: 0 = none]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Dials once and sends a ping frame every interval on that connection, printing a")
	fmt.Fprintln(w, "  per-ping RTT line and, at the end, a summary (sent/received/loss and rtt")
	fmt.Fprintln(w, "  min/avg/max/stddev). A missed pong (no reply within --timeout, default 5s) is")
	fmt.Fprintln(w, "  reported and the run continues, like ping(8); the run ends at --count, on Ctrl-C or")
	fmt.Fprintln(w, "  --deadline, or when the connection closes.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Exit 0 if at least one pong was received (partial loss included); exit 1 on total")
	fmt.Fprintln(w, "  loss or dial failure, so `wsstat ping -c 3 <url>` works as a liveness gate.")
	fmt.Fprintln(w)
	printOutputFlags(w, modePing)
	printConnectionFlags(w, modePing)
	printDiagnosticFlags(w)
}

// printCheckUsage prints usage for the check subcommand.
func printCheckUsage(w io.Writer) {
	fmt.Fprintln(w, "wsstat check - observational RFC 6455 conformance checks")
	fmt.Fprintln(w)
	fmt.Fprintln(w, usageHeading)
	fmt.Fprintln(w, "  wsstat check [options] <url>")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Runs a small set of observational RFC 6455 checks (handshake correctness,")
	fmt.Fprintln(w, "  subprotocol/extension/version negotiation, ping/pong, fragmentation tolerance,")
	fmt.Fprintln(w, "  and close semantics) in a few seconds over at most 5 connections plus one plain")
	fmt.Fprintln(w, "  HTTP request, reporting pass/warn/fail/skip per check in the text or JSON output")
	fmt.Fprintln(w, "  contract. Every exchange is well-formed: no malformed frames, no connection storm.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Exit 0 when no check fails (warnings included); exit 3 when any check fails, so")
	fmt.Fprintln(w, "  `wsstat check <url>` works as a CI conformance gate. An unreachable endpoint, an")
	fmt.Fprintln(w, "  interrupted run (first Ctrl-C), or an output failure is a runtime error (exit 1).")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  With --subprotocol, the given values are offered alongside the built-in")
	fmt.Fprintln(w, "  \"wsstat-check\" on the subprotocol-echo connection.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Skipped by design (blocked by the client always emitting valid, masked frames):")
	fmt.Fprintln(w, "  unsolicited-pong tolerance, client masking enforcement, and the Tier 2 adversarial")
	fmt.Fprintln(w, "  probes (invalid UTF-8, RSV bits, reserved/invalid opcodes and close codes,")
	fmt.Fprintln(w, "  oversized/fragmented control frames), plus limits and performance checks.")
	fmt.Fprintln(w)
	printOutputFlags(w, modeCheck)
	printConnectionFlags(w, modeCheck)
	printDiagnosticFlags(w)
}
