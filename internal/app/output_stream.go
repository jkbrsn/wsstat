package app

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"github.com/coder/websocket"
	"github.com/jkbrsn/wsstat/v3"
)

// printSubscriptionMessage prints a subscription message.
func (c *Client) printSubscriptionMessage(index int, msg wsstat.SubscriptionMessage) error {
	w := c.out()
	switch c.output {
	case OutputJSON:
		return c.printJSONLine(c.subscriptionMessageJSON(index, msg))
	case OutputRaw:
		return c.writeRaw(msg.Data)
	}

	payload := string(msg.Data)
	if c.quiet {
		// Quiet prints the payload only (no index/timestamp/size chrome), but still
		// honors --body and --clip so rendering matches measure mode's PrintResponse.
		body := payload
		if formatted, err := renderJSON(msg.Data, c.body == BodyCompact); err == nil {
			body = formatted
		}
		fmt.Fprintln(w, c.clipBody(body))
		return c.writeErr()
	}

	singleLine := c.body == BodyCompact
	timestamp := msg.Received.Format(time.RFC3339Nano)
	if c.verbosityLevel >= 1 {
		if singleLine {
			body := payload
			if formatted, err := renderJSON(msg.Data, true); err == nil {
				body = formatted
			}
			line := fmt.Sprintf("[%04d @ %s] %d bytes %s", index, timestamp, msg.Size, body)
			fmt.Fprintln(w, c.clipBody(line))
			return c.writeErr()
		}
		fmt.Fprintf(w, "[%04d @ %s] %d bytes\n", index, timestamp, msg.Size)
		if formatted, err := renderJSON(msg.Data, false); err == nil {
			fmt.Fprintln(w, c.clipBody(formatted))
		} else {
			fmt.Fprintln(w, c.clipBody(payload))
		}
		fmt.Fprintln(w)
		return c.writeErr()
	}

	body := payload
	if formatted, err := renderJSON(msg.Data, singleLine); err == nil {
		body = formatted
	}
	line := fmt.Sprintf("[%04d @ %s] %s", index, timestamp, body)
	fmt.Fprintln(w, c.clipBody(line))
	return c.writeErr()
}

// printSubscriptionSummary prints a subscription summary, returning the first write error.
func (c *Client) printSubscriptionSummary(target *url.URL, result *wsstat.Result) error {
	w := c.out()
	if c.output == OutputRaw {
		// Raw emits payload bytes only; no summary chrome.
		return nil
	}
	if c.output == OutputJSON {
		return c.printJSONLine(c.subscriptionSummaryJSON(target, result))
	}

	fmt.Fprintln(w)
	// -v appends the timing block, which prints the same warnings itself; without it this is
	// the only place a stream run can disclose that it was proxied.
	if c.verbosityLevel < 1 {
		c.printWarnings(resultWarnings(result))
	}
	fmt.Fprintln(w, c.colorizeOrange("Subscription summary"))
	if result.SubscriptionFirstEvent > 0 {
		fmt.Fprintf(w, "  First event latency: %s\n", formatDuration(result.SubscriptionFirstEvent))
	}
	if result.SubscriptionLastEvent > 0 {
		fmt.Fprintf(w, "  Last event: %s since dial\n", formatElapsed(result.SubscriptionLastEvent))
	}
	fmt.Fprintf(w, "  Total messages: %d\n", result.MessageCount)
	var totalBytes uint64
	for _, stats := range result.Subscriptions {
		totalBytes += stats.ByteCount
	}
	fmt.Fprintf(w, "  Total bytes: %d\n", totalBytes)

	c.printSubscriptionStats(result.Subscriptions)

	if c.verbosityLevel >= 1 {
		return c.PrintTimingResults(target, &MeasurementResult{Result: result})
	}
	return c.writeErr()
}

// printSubscriptionStats prints per-subscription stats. The CLI runs one subscription per
// connection, so a single subscription is presented flat; per-id rows remain for library
// results that carry several.
func (c *Client) printSubscriptionStats(subs map[string]wsstat.SubscriptionStats) {
	w := c.out()
	if len(subs) == 1 {
		for _, stats := range subs {
			if stats.MeanInterArrival > 0 {
				fmt.Fprintf(w, "  Mean gap: %s\n", formatDuration(stats.MeanInterArrival))
			}
			if stats.Dropped > 0 {
				fmt.Fprintf(w, "  Dropped (buffer full): %d\n", stats.Dropped)
			}
			if stats.Error != nil {
				fmt.Fprintf(w, "  %s\n", endNote(stats.Error, "Error: ", "Closed: "))
			}
		}
		return
	}
	ids := make([]string, 0, len(subs))
	for id := range subs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		stats := subs[id]
		fmt.Fprintf(w, "  %s: %d msgs, %d bytes", id, stats.MessageCount, stats.ByteCount)
		if stats.MeanInterArrival > 0 {
			fmt.Fprintf(w, ", mean gap %s", formatDuration(stats.MeanInterArrival))
		}
		if stats.Dropped > 0 {
			fmt.Fprintf(w, ", %d dropped", stats.Dropped)
		}
		if stats.Error != nil {
			fmt.Fprintf(w, " (%s)", endNote(stats.Error, "error: ", "closed: "))
		}
		fmt.Fprintln(w)
	}
}

// endNote describes how a subscription ended: a normal or going-away close is a clean end,
// shown with the peer's close reason when it sent one; anything else is an error.
func endNote(err error, errPrefix, closePrefix string) string {
	if !isNormalClose(err) {
		return fmt.Sprintf("%s%v", errPrefix, err)
	}
	var ce websocket.CloseError
	errors.As(err, &ce)
	label := "normal"
	if ce.Code == websocket.StatusGoingAway {
		label = "going away"
	}
	note := fmt.Sprintf("%s%d (%s)", closePrefix, ce.Code, label)
	if ce.Reason != "" {
		note += ": " + ce.Reason
	}
	return note
}
