package app

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"unicode/utf8"

	"github.com/jkbrsn/wsstat/v3"
)

// JSONSchemaVersion is the schema version for JSON output
const JSONSchemaVersion = "1.0"

// MeasurementResult holds the outcome of a WebSocket measurement operation
type MeasurementResult struct {
	Result   *wsstat.Result // Timing and connection details
	Response any            // Response payload (type varies by message type)
}

type timingSummaryJSON struct {
	Schema    string              `json:"schema_version"`
	Type      string              `json:"type"`
	Mode      string              `json:"mode"`
	Target    *timingTargetJSON   `json:"target,omitempty"`
	Counts    timingCountsJSON    `json:"counts"`
	Durations timingDurationsJSON `json:"durations_ms"`
	Timeline  *timingTimelineJSON `json:"timeline_ms,omitempty"`
	Warnings  []string            `json:"warnings,omitempty"`
}

type timingCountsJSON struct {
	Requested int `json:"requested"`
	Messages  int `json:"messages"`
}

type timingTargetJSON struct {
	URL  string         `json:"url,omitempty"`
	Host string         `json:"host,omitempty"`
	IPs  []string       `json:"ips,omitempty"`
	TLS  *timingTLSJSON `json:"tls,omitempty"`
	// Proxy is set when the handshake was routed through a proxy, in which case the sibling
	// durations describe the hop to it rather than to the target and tls, when present,
	// describes the proxy's own connection. See wsstat.Result.Proxy.
	Proxy string `json:"proxy,omitempty"`
}

type timingTLSJSON struct {
	Version          string `json:"version,omitempty"`
	CipherSuite      string `json:"cipher_suite,omitempty"`
	PeerCertificates int    `json:"peer_certificates,omitempty"`
	// Curve is the negotiated key-exchange group (e.g. X25519MLKEM768); omitted when the
	// handshake used no (EC)DHE exchange.
	Curve string `json:"curve,omitempty"`
	// HelloRetryRequest is true when the server asked the client to retry its hello with a
	// different key share, which costs the handshake an extra round trip.
	HelloRetryRequest bool `json:"hello_retry_request,omitempty"`
}

type timingDurationsJSON struct {
	DNSLookup     *float64 `json:"dns_lookup,omitempty"`
	TCPConnection *float64 `json:"tcp_connection,omitempty"`
	TLSHandshake  *float64 `json:"tls_handshake,omitempty"`
	WSHandshake   *float64 `json:"ws_handshake,omitempty"`
	MessageRTT    *float64 `json:"message_rtt,omitempty"`
	Total         *float64 `json:"total,omitempty"`
}

type timingTimelineJSON struct {
	DNSLookupDone        *float64 `json:"dns_lookup_done,omitempty"`
	TCPConnected         *float64 `json:"tcp_connected,omitempty"`
	TLSHandshakeDone     *float64 `json:"tls_handshake_done,omitempty"`
	WSHandshakeDone      *float64 `json:"ws_handshake_done,omitempty"`
	FirstMessageResponse *float64 `json:"first_message_response,omitempty"`
	Total                *float64 `json:"total,omitempty"`
}

type responseOutputJSON struct {
	Schema    string `json:"schema_version"`
	Type      string `json:"type"`
	RPCMethod string `json:"rpc_method,omitempty"`
	Payload   any    `json:"payload,omitempty"`
}

type subscriptionSummaryJSON struct {
	Schema        string                  `json:"schema_version"`
	Type          string                  `json:"type"`
	Target        *timingTargetJSON       `json:"target,omitempty"`
	FirstEventMs  *float64                `json:"first_event_ms,omitempty"`
	LastEventMs   *float64                `json:"last_event_ms,omitempty"`
	TotalMessages int                     `json:"total_messages"`
	Subscriptions []subscriptionEntryJSON `json:"subscriptions,omitempty"`
	Warnings      []string                `json:"warnings,omitempty"`
}

type subscriptionEntryJSON struct {
	ID                 string   `json:"id"`
	Messages           uint64   `json:"messages"`
	Bytes              uint64   `json:"bytes"`
	Dropped            uint64   `json:"dropped,omitempty"` // frames lost to a full buffer
	FirstEventMs       *float64 `json:"first_event_ms,omitempty"`
	LastEventMs        *float64 `json:"last_event_ms,omitempty"`
	MeanInterArrivalMs *float64 `json:"mean_inter_arrival_ms,omitempty"`
	Error              string   `json:"error,omitempty"`
}

// pingReplyJSON is one NDJSON record per ping in ping mode. On a pong rtt_ms is set; on a
// timeout or connection death lost is true and error carries the detail (rtt_ms omitted).
// A pong sets RTTMs (a non-nil pointer, so a sub-microsecond RTT that rounds to 0.0 still
// serializes); a lost reply leaves it nil and sets Lost + Error.
type pingReplyJSON struct {
	Schema string   `json:"schema_version"`
	Type   string   `json:"type"` // "ping_reply"
	Seq    int      `json:"seq"`
	RTTMs  *float64 `json:"rtt_ms,omitempty"` // nil (omitted) when lost
	Lost   bool     `json:"lost,omitempty"`
	Error  string   `json:"error,omitempty"` // timeout / close detail
}

// pingSummaryJSON is the final NDJSON record in ping mode: counts, loss, and RTT aggregates.
// The RTT fields are pointers so they stay present (and zero-valued, e.g. a single-sample
// stddev) whenever a pong was received, and are omitted only when received == 0.
type pingSummaryJSON struct {
	Schema string `json:"schema_version"`
	Type   string `json:"type"` // "ping_summary"
	URL    string `json:"url"`
	// Proxy is set when the run was routed through a proxy, in which case every RTT below
	// includes the hop to it. See wsstat.Result.Proxy.
	Proxy    string   `json:"proxy,omitempty"`
	Sent     int      `json:"sent"`
	Received int      `json:"received"`
	LossPct  float64  `json:"loss_pct"`
	MinMs    *float64 `json:"min_ms,omitempty"` // nil (omitted) when received == 0
	AvgMs    *float64 `json:"avg_ms,omitempty"`
	MaxMs    *float64 `json:"max_ms,omitempty"`
	StddevMs *float64 `json:"stddev_ms,omitempty"`
}

// errorOutputJSON is the schema-stable error envelope emitted under -o json when a runtime
// failure occurs, so a `wsstat ... -o json | jq` pipeline always receives a parseable record
// on the failure path instead of falling back to plain stderr text.
type errorOutputJSON struct {
	Schema string `json:"schema_version"`
	Type   string `json:"type"`
	Error  string `json:"error"`
}

// EmitJSONError writes a structured error envelope (type "error") to w, terminated by a
// newline to match the NDJSON data stream. The CLI calls this on the runtime-failure path
// under the JSON output contract; the envelope goes to stdout alongside any data already
// streamed, so consumers parsing the stream see the failure as one final record.
func EmitJSONError(w io.Writer, err error) error {
	env := errorOutputJSON{
		Schema: JSONSchemaVersion,
		Type:   "error",
		Error:  err.Error(),
	}
	data, mErr := marshalJSON(env)
	if mErr != nil {
		return fmt.Errorf("failed to marshal error envelope: %w", mErr)
	}
	if _, wErr := w.Write(append(data, '\n')); wErr != nil {
		return fmt.Errorf("failed to write error envelope: %w", wErr)
	}
	return nil
}

// checkEntryJSON is one conformance check's outcome inside a check_report record.
type checkEntryJSON struct {
	ID     string  `json:"id"`
	Group  string  `json:"group"`
	Status string  `json:"status"` // "pass" | "warn" | "fail" | "skip"
	Detail string  `json:"detail,omitempty"`
	TookMs float64 `json:"took_ms"`
}

// checkReportJSON is the single record emitted in check mode: the ordered check catalog plus
// per-status counts, so a `wsstat check -o json` consumer sees one self-describing object.
type checkReportJSON struct {
	Schema string `json:"schema_version"`
	Type   string `json:"type"` // "check_report"
	URL    string `json:"url"`
	// Proxy is set when the run was routed through a proxy; warnings then carries the caveat
	// about what the verdicts below actually describe. See wsstat.Result.Proxy.
	Proxy    string           `json:"proxy,omitempty"`
	Checks   []checkEntryJSON `json:"checks"`
	Passed   int              `json:"passed"`
	Warned   int              `json:"warned"`
	Failed   int              `json:"failed"`
	Skipped  int              `json:"skipped"`
	Warnings []string         `json:"warnings,omitempty"`
}

type subscriptionMessageJSON struct {
	Schema      string `json:"schema_version"`
	Type        string `json:"type"`
	Index       int    `json:"index,omitempty"`
	Timestamp   string `json:"timestamp,omitempty"`
	Size        int    `json:"size,omitempty"`
	MessageType string `json:"message_type,omitempty"`
	Payload     any    `json:"payload,omitempty"`
}

// subscriptionErrorJSON is the NDJSON record for a subscription error in stream mode: the read
// error that ended the subscription (other than a normal or going-away close).
type subscriptionErrorJSON struct {
	Schema    string `json:"schema_version"`
	Type      string `json:"type"` // "subscription_error"
	Timestamp string `json:"timestamp,omitempty"`
	Error     string `json:"error"`
}

func buildTimingTarget(result *wsstat.Result, fallback *url.URL) *timingTargetJSON {
	if result == nil {
		return nil
	}
	var target timingTargetJSON
	if result.URL != nil {
		target.URL = result.URL.String()
		target.Host = result.URL.Hostname()
	} else if fallback != nil {
		target.URL = fallback.String()
		target.Host = fallback.Hostname()
	}
	if len(result.IPs) > 0 {
		target.IPs = append([]string(nil), result.IPs...)
	}
	target.Proxy = result.Proxy
	if result.TLSState != nil {
		tlsInfo := &timingTLSJSON{
			Version: tls.VersionName(result.TLSState.Version),
		}
		if result.TLSState.CipherSuite != 0 {
			tlsInfo.CipherSuite = tls.CipherSuiteName(result.TLSState.CipherSuite)
		}
		if len(result.TLSState.PeerCertificates) > 0 {
			tlsInfo.PeerCertificates = len(result.TLSState.PeerCertificates)
		}
		if result.TLSState.CurveID != 0 {
			tlsInfo.Curve = result.TLSState.CurveID.String()
		}
		tlsInfo.HelloRetryRequest = result.TLSState.HelloRetryRequest
		target.TLS = tlsInfo
	}
	if target.URL == "" && target.Host == "" && len(target.IPs) == 0 && target.TLS == nil &&
		target.Proxy == "" {
		return nil
	}
	return &target
}

func buildTimingTimeline(result *wsstat.Result) *timingTimelineJSON {
	timeline := timingTimelineJSON{
		DNSLookupDone:        msPtr(result.DNSLookupDone),
		TCPConnected:         msPtr(result.TCPConnected),
		TLSHandshakeDone:     msPtr(result.TLSHandshakeDone),
		WSHandshakeDone:      msPtr(result.WSHandshakeDone),
		FirstMessageResponse: msPtr(result.FirstMessageResponse),
		Total:                msPtr(result.TotalTime),
	}
	if timeline.DNSLookupDone == nil && timeline.TCPConnected == nil &&
		timeline.TLSHandshakeDone == nil && timeline.WSHandshakeDone == nil &&
		timeline.FirstMessageResponse == nil && timeline.Total == nil {
		return nil
	}
	return &timeline
}

// renderJSON reformats JSON data for display without decoding it, so numbers, key order and
// string escapes stay as received. When compact is true the output is a single line;
// otherwise it is indented with two spaces.
//
// revive:disable:flag-parameter allow
func renderJSON(data []byte, compact bool) (string, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return "", errors.New("empty data")
	}
	if trimmed[0] != '{' && trimmed[0] != '[' {
		return "", errors.New("not JSON")
	}
	var out bytes.Buffer
	var err error
	if compact {
		err = json.Compact(&out, trimmed)
	} else {
		err = json.Indent(&out, trimmed, "", "  ")
	}
	if err != nil {
		return "", fmt.Errorf("invalid JSON: %w", err)
	}
	return out.String(), nil
}

// marshalJSON is json.Marshal without HTML escaping, so "<", ">" and "&" in payloads and
// messages are written as-is.
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func normalizeResponseForJSON(value any) any {
	switch v := value.(type) {
	case []byte:
		if payload, ok := parseJSONPayload(v); ok {
			return payload
		}
		return string(v)
	case string:
		if payload, ok := parseJSONPayload([]byte(v)); ok {
			return payload
		}
		return v
	case json.RawMessage:
		if payload, ok := parseJSONPayload([]byte(v)); ok {
			return payload
		}
		return string(v)
	default:
		return v
	}
}

// parseJSONPayload returns data as a compacted json.RawMessage when it holds a single JSON
// value, so it embeds in a JSON record with numbers, key order and escapes intact. Invalid
// UTF-8 is rejected, leaving the caller to fall back to a (sanitized) string.
func parseJSONPayload(data []byte) (any, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || !utf8.Valid(trimmed) {
		return nil, false
	}
	var out bytes.Buffer
	if err := json.Compact(&out, trimmed); err != nil {
		return nil, false
	}
	return json.RawMessage(out.Bytes()), true
}

func messageTypeLabel(messageType int) string {
	switch messageType {
	case wsstat.TextMessage:
		return "text"
	case wsstat.BinaryMessage:
		return "binary"
	default:
		// coder never surfaces close/ping/pong frames from Read; they are handled
		// inside the library and never reach this label path.
		return ""
	}
}
