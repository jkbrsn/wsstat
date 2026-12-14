package wsstat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

const (
	subscriptionIDPrefix = "subscription-"
)

// errSubscribeDeadline is the cancel cause of a subscription whose Subscribe ctx hit its
// deadline. It is private so a cause inherited from the dial ctx cannot be mistaken for it.
var errSubscribeDeadline = fmt.Errorf("wsstat: subscribe context: %w", context.DeadlineExceeded)

// Subscription captures a long-lived stream registered through Subscribe.
// Counters are updated atomically by the WSStat instance.
type Subscription struct {
	ID string

	cancel   context.CancelCauseFunc
	done     <-chan struct{}
	messages *uint64
	bytes    *uint64
	dropped  *uint64
	updates  <-chan SubscriptionMessage
}

// subscriptionDecoder converts an incoming frame into an arbitrary representation.
type subscriptionDecoder func(messageType int, data []byte) (any, error)

// subscriptionMatcher returns true when the provided frame should be delivered to the
// subscription. The decoded value is only non-nil if a Decoder is configured.
type subscriptionMatcher func(messageType int, data []byte, decoded any) bool

// SubscriptionOptions configures how WSStat establishes and demultiplexes a subscription.
type SubscriptionOptions struct {
	// ID can be provided to preassign a human-readable identifier. If empty, WSStat
	// allocates an incremental identifier that never matches an ID already used on the
	// WSStat. Reusing the ID of a subscription that has ended replaces its stats in
	// Result.
	ID string

	// MessageType and Payload describe the initial frame sent to initiate the subscription.
	MessageType int
	Payload     []byte

	// decoder transforms inbound frames into a convenient representation before dispatching
	// to subscription consumers. If nil, frames are passed through as raw bytes.
	decoder subscriptionDecoder

	// matcher determines whether a given frame belongs to this subscription. When nil, the
	// subscription claims every inbound frame, which the dispatcher can only honor while it
	// is the sole subscription on the connection — see Subscribe.
	// TODO(subscription-matcher): export this to make multi-subscription connections reachable.
	matcher subscriptionMatcher

	// Buffer controls the per-subscription delivery queue length. Zero implies the default.
	// A frame arriving while the queue is full is dropped and counted in Dropped.
	Buffer int
}

// SubscriptionStats snapshots per-subscription metrics for reporting through Result.
// Error is the error that ended the subscription; it is nil when the subscription ended
// through Cancel, cancellation of its context, or the caller's Close or CloseWith on the
// WSStat. A deadline on the Subscribe or DialContext context reports
// context.DeadlineExceeded; a connection failure or a server-initiated close keeps its error.
type SubscriptionStats struct {
	FirstEvent   time.Duration
	LastEvent    time.Duration
	MessageCount uint64 // data frames delivered to Updates
	ByteCount    uint64 // payload bytes of the delivered frames
	// Dropped counts data frames discarded because the Updates buffer was full. They are
	// excluded from MessageCount, ByteCount, the event times and MeanInterArrival.
	Dropped          uint64
	MeanInterArrival time.Duration
	Error            error
}

// SubscriptionMessage represents a single frame delivered to a subscription consumer.
type SubscriptionMessage struct {
	MessageType int
	Data        []byte
	Decoded     any
	Received    time.Time
	Err         error
	Size        int
}

// subscriptionState tracks the state of a subscription.
type subscriptionState struct {
	id string

	ctx       context.Context
	cancel    context.CancelCauseFunc
	stopWatch func() bool // unregisters the caller-context watch; nil without one
	done      chan struct{}
	mu        sync.Mutex
	closed    bool

	matcher subscriptionMatcher
	decoder subscriptionDecoder

	buffer chan SubscriptionMessage
	stats  subscriptionMetrics

	// Live counters shared with the Subscription handle; written under mu.
	messages *uint64
	bytes    *uint64
	dropped  *uint64
}

// subscriptionMetrics tracks the metrics of a subscription.
type subscriptionMetrics struct {
	firstEvent        time.Time
	lastEvent         time.Time
	messageCount      uint64
	totalInterArrival time.Duration
	lastArrival       time.Time
	finalErr          error
}

// Cancel stops the subscription and prevents further deliveries.
func (s *Subscription) Cancel() {
	if s == nil || s.cancel == nil {
		return
	}
	s.cancel(nil)
}

// Unsubscribe is an alias for Cancel and preserves semantic clarity for callers.
func (s *Subscription) Unsubscribe() {
	s.Cancel()
}

// Done returns a channel that closes once the subscription is fully torn down.
func (s *Subscription) Done() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.done
}

// Updates exposes the buffered stream of subscription messages.
func (s *Subscription) Updates() <-chan SubscriptionMessage {
	if s == nil {
		return nil
	}
	return s.updates
}

// MessageCount reports the number of data frames delivered to the Updates buffer. Frames
// dropped on a full buffer are not included; see Dropped.
func (s *Subscription) MessageCount() uint64 {
	if s == nil || s.messages == nil {
		return 0
	}
	return atomic.LoadUint64(s.messages)
}

// ByteCount reports the aggregate payload size of the frames counted by MessageCount.
func (s *Subscription) ByteCount() uint64 {
	if s == nil || s.bytes == nil {
		return 0
	}
	return atomic.LoadUint64(s.bytes)
}

// Dropped reports the number of data frames discarded because the Updates buffer was full.
func (s *Subscription) Dropped() uint64 {
	if s == nil || s.dropped == nil {
		return 0
	}
	return atomic.LoadUint64(s.dropped)
}

// Subscribe registers a long-lived listener using the supplied options and context.
// The returned Subscription can be used to consume streamed frames until cancellation.
//
// A connection carries one subscription at a time: with no way to attribute an inbound frame
// to one of several listeners, a subscription claims every frame it sees. Subscribing again
// while one is active returns ErrSubscriptionConflict rather than leaving both silent. Cancel
// the first subscription (and wait for its Done channel) before registering another, or dial a
// second connection to consume two streams at once.
func (ws *WSStat) Subscribe(ctx context.Context, opts SubscriptionOptions) (*Subscription, error) {
	if ws.conn.Load() == nil {
		return nil, errors.New("websocket connection is not established")
	}

	if opts.MessageType == 0 {
		opts.MessageType = TextMessage
	}

	bufferSize := opts.Buffer
	if bufferSize <= 0 {
		bufferSize = ws.defaultSubscriptionBuffer
	}

	combinedCtx, cancel := context.WithCancelCause(ws.ctx)

	state := &subscriptionState{
		matcher: opts.matcher,
		decoder: opts.decoder,
		buffer:  make(chan SubscriptionMessage, bufferSize),
		done:    make(chan struct{}),
		cancel:  cancel,
		ctx:     combinedCtx,
		id:      opts.ID,

		messages: new(uint64),
		bytes:    new(uint64),
		dropped:  new(uint64),
	}

	// Register before starting any goroutine, so a rejected registration leaves nothing
	// running behind it.
	sub, err := ws.registerSubscription(state)
	if err != nil {
		cancel(nil)
		return nil, err
	}

	// Ensure caller-provided context cancels the subscription if terminated early, marking a
	// deadline in the cause so it is reported. The stop func is installed under mu so
	// finalize either sees it or has already run, in which case there is nothing left to watch.
	if ctx != nil {
		state.mu.Lock()
		if !state.closed {
			state.stopWatch = context.AfterFunc(ctx, func() {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					cancel(errSubscribeDeadline)
					return
				}
				cancel(nil)
			})
		}
		state.mu.Unlock()
	}

	go ws.watchSubscription(state)

	// Send the initial subscription request if a payload is provided. The write is
	// deliberately untimed: subscription responses are consumed by the dispatch path
	// and never recorded as reads, so a timed write here would unbalance the
	// write/read ledgers and zero out MessageRTT for mixed sessions.
	if len(opts.Payload) > 0 {
		ws.enqueueWrite(opts.MessageType, opts.Payload)
	}

	return sub, nil
}

// newSubscriptionID generates a new subscription ID.
func (ws *WSStat) newSubscriptionID() string {
	val := ws.nextSubscriptionID.Add(1)
	return fmt.Sprintf("%s%d", subscriptionIDPrefix, val)
}

// SubscribeOnce registers a subscription and waits for the first delivered message before
// canceling the subscription. The returned message is a snapshot of the first delivery.
func (ws *WSStat) SubscribeOnce(
	ctx context.Context,
	opts SubscriptionOptions,
) (SubscriptionMessage, error) {
	sub, err := ws.Subscribe(ctx, opts)
	if err != nil {
		return SubscriptionMessage{}, err
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	var msg SubscriptionMessage
	var ok bool
	select {
	case msg, ok = <-sub.Updates():
	case <-sub.Done():
		// finalize closes the buffer before done, so a frame delivered just before the
		// subscription ended is still buffered; prefer it over the closed error.
		select {
		case msg, ok = <-sub.Updates():
		default:
		}
	case <-ctxDone:
	}
	sub.Cancel()
	<-sub.Done()

	if !ok {
		if ctx != nil && ctx.Err() != nil {
			return SubscriptionMessage{}, ctx.Err()
		}
		return SubscriptionMessage{},
			errors.New("subscription closed before delivering a message")
	}
	if msg.Err != nil {
		return SubscriptionMessage{}, msg.Err
	}
	return msg, nil
}

// trackSubscriptionEvent tracks the first and last events of a subscription.
func (ws *WSStat) trackSubscriptionEvent(ts time.Time) {
	if ts.IsZero() {
		return
	}
	ws.subscriptionMu.Lock()
	defer ws.subscriptionMu.Unlock()
	if ws.subscriptionFirstEvent.IsZero() || ts.Before(ws.subscriptionFirstEvent) {
		ws.subscriptionFirstEvent = ts
	}
	if ts.After(ws.subscriptionLastEvent) {
		ws.subscriptionLastEvent = ts
	}
}

// deliverSubscriptionMessage delivers a message to a subscription.
func (ws *WSStat) deliverSubscriptionMessage(
	state *subscriptionState,
	message SubscriptionMessage,
) {
	if state == nil {
		return
	}

	now := message.Received
	state.mu.Lock()
	if state.closed {
		state.mu.Unlock()
		return
	}
	// Stats describe delivered frames only: a frame dropped on a full buffer is counted in
	// Dropped and nowhere else, so MessageCount, ByteCount and MeanInterArrival stay coherent.
	select {
	case state.buffer <- message:
	default:
		if message.Err == nil {
			atomic.AddUint64(state.dropped, 1)
		}
		state.mu.Unlock()
		ws.log.Warn().Str("subscription", state.id).
			Msg("subscription buffer full; dropping message")
		return
	}
	if state.stats.firstEvent.IsZero() {
		state.stats.firstEvent = now
	}
	state.stats.lastEvent = now
	// Count data frames only: an error envelope carries no payload, and counting it would both
	// over-report MessageCount and make it disagree with MeanInterArrival, which divides by the
	// locked count. The atomics move under the lock so a finalize snapshot cannot miss one.
	if message.Err == nil {
		if !state.stats.lastArrival.IsZero() {
			state.stats.totalInterArrival += now.Sub(state.stats.lastArrival)
		}
		state.stats.lastArrival = now
		state.stats.messageCount++
		atomic.AddUint64(state.messages, 1)
		atomic.AddUint64(state.bytes, uint64(message.Size))
	}
	state.mu.Unlock()

	ws.trackSubscriptionEvent(now)
}

// dispatchIncoming dispatches an incoming frame to the appropriate subscription.
func (ws *WSStat) dispatchIncoming(read *wsRead) bool {
	states := ws.activeSubscriptions()
	if len(states) == 0 {
		return false
	}

	// Use the read pump's arrival stamp so subscription and request/response
	// paths report the same moment for the same frame.
	receivedAt := read.at
	if receivedAt.IsZero() {
		receivedAt = time.Now()
	}

	if read.err != nil {
		for _, state := range states {
			envelope := SubscriptionMessage{
				MessageType: read.messageType,
				Received:    receivedAt,
				Err:         read.err,
			}
			ws.deliverSubscriptionMessage(state, envelope)
			ws.finalizeSubscription(state, read.err)
		}
		return true
	}

	deliverAll := len(states) == 1
	claimed := false
	for _, state := range states {
		if state == nil {
			continue
		}
		if state.ctx.Err() != nil {
			// Same meaning as the watcher's finalize: a frame racing a Cancel must not turn
			// the cancel into an error.
			ws.finalizeSubscription(state, ctxEndErr(state.ctx))
			continue
		}

		decoded := any(nil)
		var decodeErr error
		if state.decoder != nil {
			decoded, decodeErr = state.decoder(read.messageType, read.data)
		}

		match := false
		if state.matcher != nil {
			match = state.matcher(read.messageType, read.data, decoded)
		} else if deliverAll {
			match = true
		}

		// Deliver only frames this subscription claimed. A decode error is reported via the
		// envelope's Err for a matched frame, but must not surface on subscriptions the frame
		// never belonged to (which would inflate their error stats with unrelated traffic).
		if !match {
			continue
		}

		// coder/websocket's Read returns a fresh slice per frame and nothing else keeps
		// read.data once a subscription claims it, so the sole subscriber can own it. Clone
		// only when several subscriptions could each receive the same frame.
		payload := read.data
		if !deliverAll {
			payload = bytes.Clone(read.data)
		}
		envelope := SubscriptionMessage{
			MessageType: read.messageType,
			Data:        payload,
			Decoded:     decoded,
			Received:    receivedAt,
			Err:         decodeErr,
			Size:        len(payload),
		}
		ws.deliverSubscriptionMessage(state, envelope)
		claimed = true
	}

	return claimed
}

// hasActiveSubscriptions reports whether any subscription is currently registered.
func (ws *WSStat) hasActiveSubscriptions() bool {
	ws.subscriptionMu.RLock()
	defer ws.subscriptionMu.RUnlock()
	return len(ws.subscriptions) > 0
}

// activeSubscriptions returns a snapshot of the active subscriptions.
func (ws *WSStat) activeSubscriptions() []*subscriptionState {
	ws.subscriptionMu.RLock()
	defer ws.subscriptionMu.RUnlock()

	if len(ws.subscriptions) == 0 {
		return nil
	}

	states := make([]*subscriptionState, 0, len(ws.subscriptions))
	for _, state := range ws.subscriptions {
		states = append(states, state)
	}
	return states
}

// watchSubscription watches a subscription for its completion or cancellation.
func (ws *WSStat) watchSubscription(state *subscriptionState) {
	if state == nil {
		return
	}
	<-state.ctx.Done()
	ws.finalizeSubscription(state, ctxEndErr(state.ctx))
}

// ctxEndErr is the final error for a subscription whose context ended: nil for a cancel (the
// caller's Cancel, Close or context), context.DeadlineExceeded for a deadline on the dial or
// Subscribe context.
func ctxEndErr(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		errors.Is(context.Cause(ctx), errSubscribeDeadline) {
		return context.DeadlineExceeded
	}
	return nil
}

// registerSubscription registers a subscription, or reports ErrSubscriptionConflict when the
// combination is one the dispatcher cannot serve. A subscription with no matcher claims every
// inbound frame, which is only well-defined while it is the sole subscription; alongside a
// second one the dispatcher can no longer attribute frames and claims nothing for either, so
// both go silent and unclaimed frames back up until the read pump blocks for good. Refusing the
// registration turns that silent hang into an error at the call that caused it. The check runs
// under the same write lock as the insert, so concurrent Subscribe calls cannot both pass it.
func (ws *WSStat) registerSubscription(state *subscriptionState) (*Subscription, error) {
	ws.subscriptionMu.Lock()
	defer ws.subscriptionMu.Unlock()

	if len(ws.subscriptions) > 0 {
		if state.matcher == nil {
			return nil, ErrSubscriptionConflict
		}
		for _, existing := range ws.subscriptions {
			if existing.matcher == nil {
				return nil, ErrSubscriptionConflict
			}
		}
	}

	if state.id == "" {
		state.id = ws.newSubscriptionID()
		for ws.subscriptionIDTaken(state.id) {
			state.id = ws.newSubscriptionID()
		}
	} else if _, live := ws.subscriptions[state.id]; live {
		return nil, errDuplicateSubscriptionID
	}
	// Reusing an ended subscription's ID replaces its archived stats.
	delete(ws.subscriptionArchive, state.id)

	if ws.subscriptions == nil {
		ws.subscriptions = make(map[string]*subscriptionState)
	}
	ws.subscriptions[state.id] = state

	sub := &Subscription{
		ID:       state.id,
		cancel:   state.cancel,
		done:     state.done,
		messages: state.messages,
		bytes:    state.bytes,
		dropped:  state.dropped,
		updates:  state.buffer,
	}

	return sub, nil
}

// subscriptionIDTaken reports whether id names a live or archived subscription. The caller
// must hold subscriptionMu.
func (ws *WSStat) subscriptionIDTaken(id string) bool {
	_, live := ws.subscriptions[id]
	_, archived := ws.subscriptionArchive[id]
	return live || archived
}

// finalizeSubscription finalizes a subscription upon its completion or cancellation.
func (ws *WSStat) finalizeSubscription(state *subscriptionState, finalErr error) {
	if state == nil {
		return
	}
	state.mu.Lock()
	if state.closed {
		state.mu.Unlock()
		return
	}
	state.closed = true
	// An end initiated by the caller's Close reports nil, like Cancel. Close races several
	// finalizers (the context watcher, Close's own loop, and the read pump with the close-echo
	// error), so the meaning is decided here, by whether the caller closed, not by which one
	// wins. A pump-initiated teardown (connection failure) keeps its error.
	if finalErr != nil && !ws.callerClosed.Load() {
		state.stats.finalErr = finalErr
	}
	metricsCopy := state.stats
	counts := state.loadCounts()
	buffer := state.buffer
	done := state.done
	stopWatch := state.stopWatch
	state.mu.Unlock()

	if stopWatch != nil {
		stopWatch()
	}

	if buffer != nil {
		close(buffer)
	}
	if state.cancel != nil {
		state.cancel(nil)
	}
	subStats := SubscriptionStats{
		FirstEvent:       ws.durationSinceDial(metricsCopy.firstEvent),
		LastEvent:        ws.durationSinceDial(metricsCopy.lastEvent),
		MessageCount:     counts.messages,
		ByteCount:        counts.bytes,
		Dropped:          counts.dropped,
		MeanInterArrival: 0,
		Error:            metricsCopy.finalErr,
	}
	if metricsCopy.messageCount > 1 {
		subStats.MeanInterArrival =
			metricsCopy.totalInterArrival / time.Duration(metricsCopy.messageCount-1)
	}
	ws.removeSubscription(state.id, &subStats)
	if done != nil {
		close(done)
	}
}

// subscriptionCounts is a point-in-time read of a subscription's live counters.
type subscriptionCounts struct {
	messages, bytes, dropped uint64
}

// loadCounts reads the live counters. Callers hold mu so the three agree.
func (state *subscriptionState) loadCounts() subscriptionCounts {
	return subscriptionCounts{
		messages: atomic.LoadUint64(state.messages),
		bytes:    atomic.LoadUint64(state.bytes),
		dropped:  atomic.LoadUint64(state.dropped),
	}
}

// snapshotSubscriptionStats snapshots the subscription stats.
func (ws *WSStat) snapshotSubscriptionStats() (
	stats map[string]SubscriptionStats,
	firstEvent time.Time,
	lastEvent time.Time,
) {
	ws.subscriptionMu.RLock()
	defer ws.subscriptionMu.RUnlock()

	size := len(ws.subscriptions) + len(ws.subscriptionArchive)
	if size == 0 {
		return nil, time.Time{}, time.Time{}
	}

	snap := make(map[string]SubscriptionStats, size)
	for id, state := range ws.subscriptions {
		state.mu.Lock()
		s := state.stats
		counts := state.loadCounts()
		stats := SubscriptionStats{
			FirstEvent:       ws.durationSinceDial(s.firstEvent),
			LastEvent:        ws.durationSinceDial(s.lastEvent),
			MessageCount:     counts.messages,
			ByteCount:        counts.bytes,
			Dropped:          counts.dropped,
			MeanInterArrival: 0,
			Error:            s.finalErr,
		}
		if s.messageCount > 1 {
			stats.MeanInterArrival = s.totalInterArrival / time.Duration(s.messageCount-1)
		}
		state.mu.Unlock()
		snap[id] = stats
	}
	maps.Copy(snap, ws.subscriptionArchive)

	return snap, ws.subscriptionFirstEvent, ws.subscriptionLastEvent
}

// removeSubscription removes a subscription by ID.
func (ws *WSStat) removeSubscription(id string, stats *SubscriptionStats) {
	ws.subscriptionMu.Lock()
	defer ws.subscriptionMu.Unlock()

	if ws.subscriptions != nil {
		delete(ws.subscriptions, id)
	}
	if stats != nil {
		if ws.subscriptionArchive == nil {
			ws.subscriptionArchive = make(map[string]SubscriptionStats)
		}
		ws.subscriptionArchive[id] = *stats
	}
}
