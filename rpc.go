package wsstat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"
)

// maxExactFloat is the bound below which float64 represents every integer exactly.
const maxExactFloat = 1 << 53

// exchange sends msg as a text frame and returns the response to it: the reply to one of ids
// if there are any, otherwise the next message received.
func (ws *WSStat) exchange(msg []byte, ids []any) ([]byte, error) {
	sent := time.Now()
	ws.WriteMessage(TextMessage, msg)
	if len(ids) == 0 {
		_, p, err := ws.ReadMessage()
		return p, err
	}
	return ws.readReply(msg, ids, sent)
}

// readReply reads until the reply to req arrives, dropping other messages without recording a
// read timing for them. One that arrived before req was sent is never the reply, even if its id
// matches (a duplicate reply to an earlier request with the same id). The read timeout bounds
// the whole wait: the read pump's own bound restarts with every frame, so a peer that keeps
// sending would never trip it.
func (ws *WSStat) readReply(req []byte, ids []any, sent time.Time) ([]byte, error) {
	var (
		expire   <-chan time.Time
		deadline time.Time
	)
	if !ws.unboundedReads {
		timer := time.NewTimer(ws.timeout)
		defer timer.Stop()
		expire, deadline = timer.C, sent.Add(ws.timeout)
	}
	for skipped := 0; ; skipped++ {
		msg, err := ws.nextRead(expire)
		if err != nil {
			return nil, err
		}
		late := msg.err == nil && !deadline.IsZero() && msg.at.After(deadline)
		// Both read bounds return the bare sentinel. A wrapped one is some other timeout, such as
		// that of a pong the peer does not take, and is reported as it is.
		if late || (!msg.torn && msg.err == context.DeadlineExceeded) {
			return nil, noReplyError(ids, ws.timeout, skipped)
		}
		if msg.err != nil || msg.torn ||
			(!msg.at.Before(sent) && isRPCReply(msg.data, req, ids)) {
			_, p, err := ws.handleRead(msg)
			return p, err
		}
	}
}

// noReplyError reports that no reply with any of ids arrived in time.
func noReplyError(ids []any, timeout time.Duration, skipped int) error {
	var v any = ids
	if len(ids) == 1 {
		v = ids[0]
	}
	id, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return fmt.Errorf("no reply with id %s within %s (other messages received: %d): %w",
		id, timeout, skipped, context.DeadlineExceeded)
}

// rpcRequestIDs returns the ids of the JSON-RPC requests in msg, a single request or a batch.
// It is empty when there is no id to match a reply by: msg is not JSON-RPC, or holds only
// notifications (no id, or a null one). A request without a "jsonrpc" member counts as
// JSON-RPC 1.0 if it has the params array that version requires.
func rpcRequestIDs(msg []byte) []any {
	var ids []any
	for _, m := range rpcObjects(msg) {
		if !startsWith(m["method"], '"') {
			continue
		}
		version := string(m["jsonrpc"])
		if version != `"2.0"` && version != `"1.0"` &&
			(version != "" || !startsWith(m["params"], '[')) {
			continue
		}
		if id := rpcID(m["id"]); id != nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// isRPCReply reports whether frame answers req, whose ids are given. A batch is answered by the
// first frame that replies to any of its requests. An error with a null or missing id answers a
// request the peer could not read, which can only be req, as one exchange runs at a time. An
// object with a method and no outcome is a request of the peer's own, whatever its id, unless
// the frame is req itself, sent back by an echo server.
func isRPCReply(frame, req []byte, ids []any) bool {
	if bytes.Equal(frame, req) {
		return true
	}
	return slices.ContainsFunc(rpcObjects(frame), func(m map[string]json.RawMessage) bool {
		if m["method"] != nil && m["result"] == nil && m["error"] == nil {
			return false
		}
		if id := string(m["id"]); id == "" || id == "null" {
			return startsWith(m["error"], '{')
		}
		return slices.Contains(ids, rpcID(m["id"]))
	})
}

// rpcObjects returns the object in data, or those in it when it is an array (a batch).
func rpcObjects(data []byte) []map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) == nil {
		return []map[string]json.RawMessage{m}
	}
	var batch []json.RawMessage
	if json.Unmarshal(data, &batch) != nil {
		return nil
	}
	objs := make([]map[string]json.RawMessage, 0, len(batch))
	for _, raw := range batch {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) == nil {
			objs = append(objs, m)
		}
	}
	return objs
}

// rpcID decodes an id into a comparable value: a string, a number, or nil for anything else.
// Numbers are float64 where that is exact, so that 1 equals 1.0, and json.Number beyond.
func rpcID(raw json.RawMessage) any {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var id any
	if dec.Decode(&id) != nil {
		return nil
	}
	switch id := id.(type) {
	case string:
		return id
	case json.Number:
		if f, err := id.Float64(); err == nil && math.Abs(f) < maxExactFloat {
			return f
		}
		return id
	default:
		return nil
	}
}

// startsWith reports whether the JSON value raw begins with c, which tells its type.
func startsWith(raw json.RawMessage, c byte) bool {
	return len(raw) > 0 && raw[0] == c
}
