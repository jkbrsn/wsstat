// Package wsstat measures the latency of WebSocket connections.
// It wraps the coder/websocket package and includes latency measurements in the Result struct.
package wsstat

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"
)

const (
	// defaultTimeout is the default read/dial timeout for WSStat instances.
	defaultTimeout = 5 * time.Second
	// defaultCloseGrace bounds how long Close waits for the peer's closing-handshake
	// echo before forcing the socket shut. Above realistic worldwide RTT (clean 1000
	// closes stay clean) yet below coder's hard-coded 5s, so a non-echoing peer cannot
	// stall teardown for the full 5s.
	defaultCloseGrace = 3 * time.Second
	// maxCloseGrace is coder's hard-coded close-handshake cap. Close never waits longer, so
	// the in-flight write drain that shares the grace cannot stretch it past this either.
	maxCloseGrace = 5 * time.Second
	// defaultChanBufferSize is the default size of read/write channels.
	defaultChanBufferSize = 8
	// defaultSubscriptionBufferSize is the default queue length for subscription deliveries.
	defaultSubscriptionBufferSize = 32
	// defaultReadLimit bounds a single inbound message (16 MiB). Covers realistic payloads
	// while keeping coder's OOM guard; raise or disable via WithReadLimit.
	defaultReadLimit = 16 << 20
	// maxErrBodyBytes caps how much of a failed-handshake response body is read into the
	// returned error, so a hostile server cannot reflect an unbounded body into it.
	maxErrBodyBytes = 4 << 10

	// maxCloseReasonBytes is the largest close-handshake reason CloseWith accepts: the RFC 6455
	// control-frame payload limit (125 bytes) minus the 2-byte close code.
	maxCloseReasonBytes = 123

	// TextMessage denotes a UTF-8 encoded text message (e.g. JSON). Numerically identical to
	// websocket.MessageText so the public int-based API stays stable across the transport swap.
	TextMessage = 1
	// BinaryMessage denotes a binary data message. Numerically identical to
	// websocket.MessageBinary.
	BinaryMessage = 2
)

// toCoderType converts the public int message type to coder's websocket.MessageType.
func toCoderType(mt int) websocket.MessageType {
	return websocket.MessageType(mt)
}

// fromCoderType converts coder's websocket.MessageType back to the public int message type.
func fromCoderType(mt websocket.MessageType) int {
	return int(mt)
}

// Exported error sentinels for the failure classes library consumers branch on. Returned
// (via errors.Is) by the connection methods; the one-shot Measure* functions propagate them.
var (
	// ErrConnectionNotEstablished is returned when a read or ping is attempted before a
	// successful dial.
	ErrConnectionNotEstablished = errors.New("wsstat: connection not established")
	// ErrClosed is returned when an operation is attempted on a closed connection.
	ErrClosed = errors.New("wsstat: connection closed")
	// ErrSubscriptionConflict is returned by Subscribe when registering the subscription
	// would leave the dispatcher unable to tell whose frame is whose. See Subscribe.
	ErrSubscriptionConflict = errors.New(
		"wsstat: a connection supports only one subscription")
)

// errDuplicateSubscriptionID is returned by Subscribe when SubscriptionOptions.ID matches a
// live subscription. Unexported while ErrSubscriptionConflict keeps external callers to one
// live subscription, which makes it unreachable for them.
var errDuplicateSubscriptionID = errors.New("wsstat: subscription ID already in use")

// documentedDefaultHeaders lists the known headers the WebSocket library sets by default.
var documentedDefaultHeaders = map[string][]string{
	"Upgrade":               {"websocket"}, // Constant value
	"Connection":            {"Upgrade"},   // Constant value
	"Sec-WebSocket-Version": {"13"},        // Constant value

	// A nonce value; dynamically generated for each request
	"Sec-WebSocket-Key": {"<hidden>"},

	// Set only if subprotocols are specified
	// "Sec-WebSocket-Protocol",
}

// WSStat wraps the coder/websocket package with latency measuring capabilities.
//
// Concurrency: DialContext must complete (single-threaded) before any other method is
// called. After a successful dial, ExtractResult and Close are safe to call concurrently
// with each other and with the read/write/subscription methods; ExtractResult takes a
// consistent snapshot even while Close is finalizing the Result. Close is idempotent and
// may be called from multiple goroutines. WriteMessage/WriteMessageJSON and
// ReadMessage/ReadMessageJSON/PingPong are not internally serialized against each other:
// concurrent writers (or concurrent readers) interleave on the shared channels, so callers
// that need ordering must coordinate it. Subscribe/SubscribeOnce are safe to call
// concurrently.
type WSStat struct {
	log zerolog.Logger

	conn       atomic.Pointer[websocket.Conn]
	netConn    atomic.Pointer[net.Conn] // raw transport conn, for forced teardown on close
	httpClient *http.Client
	timings    *wsTimings
	result     *Result
	// resultMu guards calculateResultLocked, the ExtractResult copy, closeDone, and what a
	// dialAttempt records.
	resultMu sync.Mutex

	readChan  chan *wsRead
	writeChan chan *wsWrite

	subscriptionMu            sync.RWMutex
	subscriptions             map[string]*subscriptionState
	subscriptionArchive       map[string]SubscriptionStats
	nextSubscriptionID        atomic.Uint64
	defaultSubscriptionBuffer int
	subscriptionFirstEvent    time.Time
	subscriptionLastEvent     time.Time

	ctx    context.Context
	cancel context.CancelFunc
	// readCtx bounds the read pump's reads. Unlike ctx it is not derived from the dial
	// context, and teardown cancels it only after the closing handshake: coder kills the
	// connection the moment a read context ends, so reading under ctx would drop the socket
	// on caller cancellation before the handshake could send its Close frame.
	readCtx    context.Context
	readCancel context.CancelFunc
	closeOnce  sync.Once
	closed     atomic.Bool // set once Close begins; distinguishes closed from never-dialed
	// callerClosed is set only by the exported Close (and CloseWith), not by the pumps'
	// self-teardown, so a subscription ended by the caller can report a nil Error while one
	// ended by a connection failure keeps it.
	callerClosed atomic.Bool
	dialed       atomic.Bool // set once DialContext starts the pumps; the instance is single-use
	wgPumps      sync.WaitGroup

	// instance configuration
	timeout        time.Duration
	closeGrace     time.Duration
	tlsConf        *tls.Config
	resolves       map[string]string // DNS resolution overrides: "host:port" → "address"
	readLimit      int64             // max inbound message size; -1 disables the limit
	subprotocols   []string          // WebSocket subprotocols to negotiate
	headers        http.Header       // headers merged into every handshake
	compress       bool              // negotiate permessage-deflate
	validateUTF8   bool              // validate UTF-8 on inbound text frames
	unboundedReads bool              // drop the read pump's per-read timeout (long-lived sessions)
	discardReads   bool              // drop unclaimed inbound data frames instead of queueing them
	matchRPCID     bool              // MeasureText pairs JSON-RPC requests with replies by id
	invalidUTF8    atomic.Int64      // count of text frames that failed UTF-8 validation

	// Close-handshake frame, settable via CloseWith before teardown. A single pointer so
	// code and reason are read and written together: nil means the default
	// StatusNormalClosure with an empty reason, and the first CloseWith to swap it in wins
	// both fields atomically.
	closeFrame atomic.Pointer[closeFrame]

	// recvCloseStatus records the peer's close status observed on a read error in the read
	// pump, so the code survives even when the buffered error read loses the delivery race
	// with teardown. -1 until a close frame arrives (see ReceivedCloseStatus).
	recvCloseStatus atomic.Int64
	// closeEchoLost marks that a failed read (the bounded read's timeout, coder's internal
	// pong or protocol-error close write, a local kill before teardown) or a write's timeout
	// (a message or ping) tore the connection down: coder kills the conn when a read or write
	// context ends, and its Close masks the resulting net.ErrClosed as nil, so a nil close
	// error no longer implies the peer echoed; recordCloseEcho must not fabricate an echo
	// from it.
	closeEchoLost atomic.Bool
	// pumpErr is the error that made a pump give up on the connection, first write wins. It is
	// what subscriptions report when the resulting teardown ends them; nil when the connection
	// ended by cancellation (Close, or the dial context).
	pumpErr atomic.Pointer[error]
	// writeMu is held across a write (the write pump's or WriteMessageFragmented's) and the
	// recording of what its end reveals, so the read pump and recordCloseEcho can wait out a
	// write whose timeout closed the connection under them.
	writeMu sync.Mutex
	// pingMu is read-held by each PingPongContext ping across its write and pong wait, the
	// ping's counterpart of writeMu for recordCloseEcho and recordReadErr. It is separate so
	// that a pong wait does not hold up message writes.
	pingMu sync.RWMutex
	// pingErr is the timeout of the latest ping that timed out. A ping whose write times out
	// kills the connection, and the read pump reports it in place of the net.ErrClosed it then
	// reads. A pong wait that times out leaves the conn alive but its error stays stored: if a
	// later kill goes unrecorded (a write whose timeout fires just as its frame flushes returns
	// nil), that stale ping timeout is reported as the cause.
	pingErr atomic.Pointer[error]
	// readMu is held by the read pump across a read and the flagging of what its failure
	// reveals, the read side's counterpart of writeMu for recordCloseEcho.
	readMu sync.Mutex
	// readFailed is closed once the read pump has recorded the error that ended its reads.
	readFailed chan struct{}
}

// New creates and returns a new WSStat instance. To adjust channel buffer size or timeouts,
// use options. If not provided, package defaults are used for compatibility.
func New(opts ...Option) *WSStat {
	// Start with package defaults for back-compat
	cfg := options{
		bufferSize: defaultChanBufferSize,
		timeout:    defaultTimeout,
		closeGrace: defaultCloseGrace,
		tlsConfig:  nil,
		logger:     zerolog.Nop(),
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	// A non-positive timeout would fail every bounded read and write at once, and a negative
	// buffer size would panic in make.
	if cfg.timeout <= 0 {
		cfg.timeout = defaultTimeout
	}
	cfg.bufferSize = max(cfg.bufferSize, 0)
	// Resolve the read limit: 0 (unset) uses the default; negative disables the limit.
	if cfg.readLimit == 0 {
		cfg.readLimit = defaultReadLimit
	}

	result := &Result{}
	timings := &wsTimings{}

	ctx, cancel := context.WithCancel(context.Background())
	readCtx, readCancel := context.WithCancel(context.Background())
	ws := &WSStat{
		log:                       cfg.logger.With().Str("pkg", "wsstat").Logger(),
		timings:                   timings,
		result:                    result,
		ctx:                       ctx,
		cancel:                    cancel,
		readCtx:                   readCtx,
		readCancel:                readCancel,
		readChan:                  make(chan *wsRead, cfg.bufferSize),
		readFailed:                make(chan struct{}),
		writeChan:                 make(chan *wsWrite, cfg.bufferSize),
		timeout:                   cfg.timeout,
		closeGrace:                cfg.closeGrace,
		tlsConf:                   cfg.tlsConfig,
		resolves:                  cfg.resolves,
		readLimit:                 cfg.readLimit,
		subprotocols:              cfg.subprotocols,
		headers:                   cfg.headers,
		compress:                  cfg.compress,
		validateUTF8:              cfg.validateUTF8,
		unboundedReads:            cfg.unboundedReads,
		discardReads:              cfg.discardReads,
		matchRPCID:                cfg.matchRPCID,
		subscriptions:             make(map[string]*subscriptionState),
		subscriptionArchive:       make(map[string]SubscriptionStats),
		defaultSubscriptionBuffer: defaultSubscriptionBufferSize,
	}
	ws.recvCloseStatus.Store(-1)
	ws.httpClient = newHTTPClient(cfg.tlsConfig, cfg.timeout, cfg.resolves)

	return ws
}

// wsRead holds the data read from the WebSocket connection.
type wsRead struct {
	data        []byte
	err         error
	messageType int
	at          time.Time // frame arrival, stamped in the read pump
	// torn marks a read a teardown cut short; err is then the teardown's cause, if any.
	torn bool
}

// wsWrite holds the data to be written to the WebSocket connection.
type wsWrite struct {
	data        []byte
	messageType int
}

// wsTimings holds the timings of each event in the WebSocket connection timeline.
type wsTimings struct {
	dialStart        time.Time   // Time when the dialing process started
	dnsLookupDone    time.Time   // Time when the DNS lookup is done
	tcpStart         time.Time   // Time when the winning TCP connect attempt started
	tcpConnected     time.Time   // Time when the TCP connection is established
	tlsHandshakeDone time.Time   // Time when the TLS handshake is completed
	wsHandshakeDone  time.Time   // Time when the WS handshake is completed
	messageWrites    []time.Time // Times when messages are sent
	messageReads     []time.Time // Times when messages are received
	closeDone        time.Time   // Time when the connection was closed

	mu sync.Mutex // Protects messageWrites and messageReads
}

// dialAttempt is one DialContext call's handle for recording what its dial measures. net/http
// detaches the dial from the request, so a dial goroutine can outlive the call that started it;
// record then drops what it still reports, keeping it out of the result and of a later attempt.
type dialAttempt struct {
	ws    *WSStat
	start time.Time
	ended bool // guarded by ws.resultMu
}

// attemptKey is the context key that carries the *dialAttempt to the transport's dial functions.
type attemptKey struct{}

// attemptFrom returns the attempt beginDial stored in ctx.
func attemptFrom(ctx context.Context) *dialAttempt {
	//revive:disable-next-line:unchecked-type-assertion beginDial always sets it
	return ctx.Value(attemptKey{}).(*dialAttempt)
}

// record runs fn under resultMu, unless the attempt has ended.
func (a *dialAttempt) record(fn func(ws *WSStat)) {
	a.ws.resultMu.Lock()
	defer a.ws.resultMu.Unlock()
	if !a.ended {
		fn(a.ws)
	}
}

// dnsDone records the end of the DNS lookup.
func (a *dialAttempt) dnsDone() {
	now := time.Now()
	a.record(func(ws *WSStat) { ws.timings.dnsLookupDone = now })
}

// end stops the attempt from recording anything further.
func (a *dialAttempt) end() {
	a.ws.resultMu.Lock()
	defer a.ws.resultMu.Unlock()
	a.ended = true
}

// beginDial starts a dial attempt and returns it with the context to dial under. It clears
// what a previous, failed dial on this instance recorded, so a retry that fails earlier than the
// last attempt does not report that attempt's stamps.
// Sets times: dialStart
func (ws *WSStat) beginDial() (context.Context, *dialAttempt) {
	ws.resultMu.Lock()
	defer ws.resultMu.Unlock()
	ws.timings.dnsLookupDone = time.Time{}
	ws.timings.tcpStart = time.Time{}
	ws.timings.tcpConnected = time.Time{}
	ws.timings.tlsHandshakeDone = time.Time{}
	ws.timings.wsHandshakeDone = time.Time{}
	ws.result.IPs = nil
	ws.result.TLSState = nil
	ws.timings.dialStart = time.Now()
	attempt := &dialAttempt{ws: ws, start: ws.timings.dialStart}
	return context.WithValue(ws.ctx, attemptKey{}, attempt), attempt
}

// calculateResultLocked calculates the durations of each phase of the WebSocket connection
// based on the current state of the WSStat timings. The caller must hold ws.resultMu.
// Note: if there haven't been as many message reads as writes, MessageRTT will be 0.
// MessageCount then still reports min(writes, reads) completed round trips.
func (ws *WSStat) calculateResultLocked() {
	// Calculate durations per phase. span reports 0 for a phase that never started or
	// finished (before a dial, or after one that failed part-way).
	t := ws.timings
	ws.result.DNSLookup = span(t.dialStart, t.dnsLookupDone)
	ws.result.TCPConnection = span(t.tcpStart, t.tcpConnected)
	if t.tlsHandshakeDone.IsZero() {
		ws.result.TLSHandshake = 0
		ws.result.WSHandshake = span(t.tcpConnected, t.wsHandshakeDone)
	} else {
		ws.result.TLSHandshake = span(t.tcpConnected, t.tlsHandshakeDone)
		ws.result.WSHandshake = span(t.tlsHandshakeDone, t.wsHandshakeDone)
	}

	// Note on MessageRTT calculations:
	// Since there is no guarantee that the time of a read corresponds to the time of the write
	// with the same index, we calculate only the mean round-trip time for all messages. As the
	// mean is calculated over all of the measurements, the result will be the same even if the
	// reads and writes are not in the same order as addition is commutative and associative.
	t.mu.Lock()
	numReads := len(t.messageReads)
	numWrites := len(t.messageWrites)
	if numReads != numWrites {
		// Unequal ledgers (an unsolicited read, an unanswered write, or writes still in
		// flight) leave no safe way to pair them, so report no RTT but keep the count of
		// round trips that did complete.
		ws.result.MessageRTT = 0
		ws.result.MessageCount = min(numReads, numWrites)
	} else if numReads == 0 {
		ws.result.MessageRTT = 0
		ws.result.MessageCount = 0
	} else {
		var meanMessageRTT time.Duration
		for i, readTime := range t.messageReads {
			writeTime := t.messageWrites[i]
			meanMessageRTT += readTime.Sub(writeTime)
		}
		ws.result.MessageRTT = meanMessageRTT / time.Duration(numReads)
		ws.result.MessageCount = numReads
	}

	// Calculate cumulative durations
	ws.result.DNSLookupDone = span(t.dialStart, t.dnsLookupDone)
	ws.result.TCPConnected = span(t.dialStart, t.tcpConnected)
	ws.result.TLSHandshakeDone = span(t.dialStart, t.tlsHandshakeDone)
	ws.result.WSHandshakeDone = span(t.dialStart, t.wsHandshakeDone)
	if numReads < 1 {
		ws.result.FirstMessageResponse = 0
	} else {
		ws.result.FirstMessageResponse = span(t.dialStart, t.messageReads[0])
	}
	t.mu.Unlock()

	subscriptionStats, firstEvent, lastEvent := ws.snapshotSubscriptionStats()
	if subscriptionStats == nil {
		ws.result.Subscriptions = nil
		ws.result.SubscriptionFirstEvent = 0
		ws.result.SubscriptionLastEvent = 0
	} else {
		ws.result.Subscriptions = subscriptionStats
		ws.result.SubscriptionFirstEvent = ws.durationSinceDial(firstEvent)
		ws.result.SubscriptionLastEvent = ws.durationSinceDial(lastEvent)
		var subMessages int
		for _, stats := range subscriptionStats {
			subMessages += int(stats.MessageCount)
		}
		ws.result.MessageCount += subMessages
	}

	ws.result.InvalidUTF8Frames = int(ws.invalidUTF8.Load())

	// If the WSStat is not yet closed, set the total time to the current time
	switch {
	case t.dialStart.IsZero():
		ws.result.TotalTime = 0
	case t.closeDone.IsZero():
		ws.result.TotalTime = time.Since(t.dialStart)
	default:
		ws.result.TotalTime = t.closeDone.Sub(t.dialStart)
	}
}

// span returns end - start, or 0 when either stamp is unset.
func span(start, end time.Time) time.Duration {
	if start.IsZero() || end.IsZero() {
		return 0
	}
	return end.Sub(start)
}

// readPump reads messages from the WebSocket connection and sends them to the read channel.
func (ws *WSStat) readPump() {
	defer func() {
		ws.wgPumps.Done()
		ws.teardown()
	}()

	for {
		select {
		case <-ws.ctx.Done():
			return
		default:
		}

		conn := ws.conn.Load()
		if conn == nil {
			ws.log.Debug().Msg("Connection already closed, exiting read pump")
			return
		}

		ws.readMu.Lock()
		read := ws.readFrame(conn)
		ws.readMu.Unlock()
		if read.err != nil {
			ws.handleReadError(read)
			return
		}

		// coder/websocket performs no UTF-8 validation on text frames (RFC 6455 §5.6);
		// when opted in, flag invalid payloads via the logger and the Result counter rather
		// than failing the connection, since this is a measurement tool.
		if ws.validateUTF8 && read.messageType == TextMessage && !utf8.Valid(read.data) {
			ws.invalidUTF8.Add(1)
			ws.log.Warn().Int("bytes", len(read.data)).Msg("received text frame with invalid UTF-8")
		}

		if !ws.deliverRead(read) {
			return
		}
	}
}

// handleReadError records what a failed read reveals and delivers the error read. The pump
// always exits afterwards: a bounded read that timed out has already lost the connection
// (coder tears the conn down when the read context ends), so retrying would only replace the
// timeout with the net.ErrClosed the next read is guaranteed to return.
func (ws *WSStat) handleReadError(read *wsRead) {
	// Capture the peer's close status here, before the buffered error read can lose
	// its delivery race with teardown, so ReceivedCloseStatus stays reliable.
	ws.recordCloseStatus(read.err)
	if ws.recordReadErr(read) {
		ws.dispatchIncoming(read)
	} else {
		// The read was cut short by a teardown, not by the peer: the caller closed, the dial
		// context ended, or the write pump failed. The aborted read is not a subscription
		// error; report the teardown's cause, if any, in its place.
		read.torn, read.err = true, ws.terminalErr()
		ws.finalizeSubscriptions(read.err)
	}
	// Release a write pump waiting to tear down only once subscriptions have the error, and
	// before the hand-off below, which can block on a full readChan.
	close(ws.readFailed)
	select {
	case ws.readChan <- read:
	case <-ws.ctx.Done():
		ws.log.Debug().Msg("Context done, dropping error read")
	}
}

// deliverRead routes a successfully-read frame: subscription dispatch first; in discard mode
// unclaimed frames are dropped so the pump keeps reading (no consumer drains readChan, and a
// blocked pump would also starve pong control-frame handling — coder/websocket processes
// control frames only inside Read); otherwise the frame is queued for the read methods.
// Reports false when the pump should exit.
func (ws *WSStat) deliverRead(read *wsRead) bool {
	if ws.dispatchIncoming(read) {
		return true
	}
	if ws.discardReads {
		return true
	}
	select {
	case ws.readChan <- read:
		return true
	case <-ws.ctx.Done():
		ws.log.Debug().Msg("Context done, dropping read message")
		return false
	}
}

// recordCloseStatus stores the peer's close status from a read error, if the error carries
// one, so ReceivedCloseStatus can report it after teardown. First write wins, atomically:
// the read pump and the close goroutine (via recordCloseEcho) race to record, and only one
// close frame ever arrives, so the first observation is the truth.
func (ws *WSStat) recordCloseStatus(err error) {
	if s := websocket.CloseStatus(err); s != -1 {
		ws.recvCloseStatus.CompareAndSwap(-1, int64(s))
	}
}

// recordCloseEcho records the peer's close-handshake echo when coder's internal close
// handshake consumed it instead of the read pump: the two race for coder's read mutex,
// and the loser never sees the close frame. coder's Close returns nil when the peer
// echoed the status we sent and a close error carrying the status when it echoed a
// different one, so a nil error implies an observed echo — unless the connection was
// torn down under the handshake (closeEchoLost), where coder masks net.ErrClosed as nil
// and no echo was ever read. First write wins: a status the read pump already recorded
// is kept.
func (ws *WSStat) recordCloseEcho(sent websocket.StatusCode, err error) {
	if err != nil {
		ws.recordCloseStatus(err)
		return
	}
	// Wait out an in-flight write, ping, or read, whose context end may have killed the conn
	// under the handshake, so its closeEchoLost lands first. Close has returned, so the conn
	// is shut and any such write, ping, or read returns promptly.
	ws.writeMu.Lock()
	ws.pingMu.Lock()
	ws.readMu.Lock()
	lost := ws.closeEchoLost.Load()
	ws.readMu.Unlock()
	ws.pingMu.Unlock()
	ws.writeMu.Unlock()
	if lost {
		return
	}
	ws.recvCloseStatus.CompareAndSwap(-1, int64(sent))
}

// noteWriteEnd flags the close echo lost when a write's timeout had ended by the time the
// write returned: coder kills the connection when a write's context ends mid-frame, so the
// closing handshake then runs on a dead conn. It keys on the context, not the write's error:
// the kill can land while the write still returns nil, or surface as net.ErrClosed from the
// next frame. From outside coder a timeout without a kill (while waiting for coder's write
// lock, or just after a frame went out whole) looks the same, and is flagged too, erring
// toward reporting no echo. Call it under writeMu (pingMu for a ping),
// which recordCloseEcho waits out, and before canceling writeCtx.
func (ws *WSStat) noteWriteEnd(writeCtx context.Context) {
	if writeCtx.Err() != nil {
		ws.closeEchoLost.Store(true)
	}
}

// readFrame reads one frame, bounding the read with the dial/read timeout only when no
// subscription is active, WithUnboundedReads was not set, and no close is in progress.
// Subscriptions (and unbounded-read sessions such as a ping/pong monitor) are long-lived and
// idle by nature, so a per-read deadline would tear them down after a quiet interval; in those
// modes the read blocks until the peer closes or teardown ends it. Reads run under readCtx,
// never the dial context: when that context ends, the write pump starts teardown, whose closing
// handshake needs the read side alive to receive the echo. Call it under readMu.
//
// The bound is a manual timer rather than a context deadline: coder kills the whole connection
// when the read context ends, and once Close has begun, the closing handshake owns the
// connection — a bound firing then would tear the conn down mid-handshake and coder's Close
// would mask the resulting net.ErrClosed as nil, fabricating a close echo that never arrived.
// The timer re-checks both conditions when it fires rather than trusting the snapshot taken at
// read entry: the read pump reaches its first read before the dialer's caller can Subscribe, so
// a bound armed then would otherwise kill the connection out from under a subscription that
// registered while the read was already blocked. It stands down once ws.closed is set, leaving
// closeGrace as the close-phase bound.
func (ws *WSStat) readFrame(conn *websocket.Conn) *wsRead {
	readCtx := ws.readCtx
	var timedOut atomic.Bool
	if !ws.unboundedReads && !ws.hasActiveSubscriptions() && !ws.closed.Load() {
		var cancel context.CancelFunc
		readCtx, cancel = context.WithCancel(ws.readCtx)
		defer cancel()
		timer := time.AfterFunc(ws.timeout, func() {
			if ws.closed.Load() || ws.hasActiveSubscriptions() {
				return
			}
			timedOut.Store(true)
			cancel()
		})
		defer timer.Stop()
	}
	coderType, p, err := conn.Read(readCtx)
	// net.ErrClosed once Close has begun is the closing handshake shutting the conn itself,
	// after taking the echo if one came.
	handshakeClosed := errors.Is(err, net.ErrClosed) && ws.closed.Load() && !timedOut.Load()
	if !handshakeClosed && err != nil && websocket.CloseStatus(err) == -1 {
		// A read that failed on anything but the peer's close frame may have lost the
		// connection under any later closing handshake: the bound's cancel or coder's own
		// 5s timeout on a frame it writes inside Read (the pong it sends back to a ping,
		// or the protocol-error close it sends on a malformed frame, whose stall coder
		// masks) kills the conn, whether or not a close is in flight, and a conn closed
		// under a read before teardown began was killed locally (by a write's or control
		// frame's timeout, even one that fired just as its frame went out). Close then
		// gets net.ErrClosed masked as nil, which must not read as an echo. Other failures
		// (a message over the read limit) leave the conn alive, and are flagged too,
		// erring toward reporting no echo.
		ws.closeEchoLost.Store(true)
	}
	if timedOut.Load() && ws.ctx.Err() == nil && errors.Is(err, context.Canceled) {
		// Restore the deadline identity the manual timer's cancel replaced (coder surfaces
		// the read context's Err), so timeout errors keep their pre-timer shape for callers.
		err = context.DeadlineExceeded
	}
	return &wsRead{
		data: p, err: err, messageType: fromCoderType(coderType), at: time.Now(),
	}
}

// onPing lets coder answer a peer's ping with a pong only until Close begins. Once our close
// frame is out, coder refuses the pong with net.ErrClosed, which aborts its closing handshake's
// wait for the echo, and its Close then masks that as nil, fabricating an echo that never came.
// Skipping the pong keeps the handshake waiting for the real echo.
func (ws *WSStat) onPing(context.Context, []byte) bool {
	return !ws.closed.Load()
}

// awaitReadCause is the write pump's wait after a write lost its connection to something else:
// the read pump, failing on the same closed connection, records the real cause before teardown
// can mask it. Bounded, so a read pump stuck handing off its error cannot wedge the teardown.
func (ws *WSStat) awaitReadCause() {
	select {
	case <-ws.readFailed:
	case <-ws.ctx.Done():
	case <-time.After(ws.timeout):
	}
}

// writePump writes messages to the WebSocket connection.
func (ws *WSStat) writePump() {
	fallout := false
	defer func() {
		ws.wgPumps.Done()
		if fallout {
			ws.awaitReadCause()
		}
		ws.teardown()
	}()

	for {
		select {
		case <-ws.ctx.Done():
			return
		case write, ok := <-ws.writeChan:
			if !ok {
				// Channel closed, exit write pump
				return
			}

			// Check context again to avoid processing writes after cancellation
			select {
			case <-ws.ctx.Done():
				return
			default:
			}

			// Load conn once and check for nil to avoid race with Close()
			conn := ws.conn.Load()
			if conn == nil {
				ws.log.Debug().Msg("Connection already closed, skipping write")
				return
			}

			var err error
			if fallout, err = ws.pumpWrite(conn, write); err != nil {
				ws.log.Debug().Err(err).Msg("Failed to write message")
				return
			}
		}
	}
}

// pumpWrite writes one queued message for the write pump and records its failure as the
// connection's cause. fallout reports a write that lost its connection to something else.
func (ws *WSStat) pumpWrite(conn *websocket.Conn, write *wsWrite) (fallout bool, err error) {
	// Start the timeout once writeMu is held, so waiting out a WriteMessageFragmented
	// does not spend it and the write does not enter coder with an expired context. As for a
	// ping, the write runs under its timeout alone: coder drops the connection when a write's
	// context ends mid-frame, so a connection context end lets the write finish and the
	// closing handshake follow it, which Close bounds by the close grace.
	ws.writeMu.Lock()
	defer ws.writeMu.Unlock()
	writeCtx, cancel := context.WithTimeout(context.Background(), ws.timeout)
	defer cancel()
	err = conn.Write(writeCtx, toCoderType(write.messageType), write.data)
	ws.noteWriteEnd(writeCtx)
	// A write failing with net.ErrClosed lost its connection to something else (the read
	// bound's cancel, a teardown): that is fallout, not the cause. Unless the write's own
	// timeout had ended: coder can report a closed conn over the expired context when it
	// sees both at once, so keep the deadline in the recorded cause. Check before cancel,
	// which would end writeCtx regardless.
	fallout = errors.Is(err, net.ErrClosed) && writeCtx.Err() == nil
	if err == nil || fallout {
		return fallout, err
	}
	if errors.Is(err, net.ErrClosed) {
		err = fmt.Errorf("%w: %w", err, writeCtx.Err())
	}
	if ws.recordPumpErr(err) {
		// Report the failure while holding writeMu: the read pump may already be failing on
		// the connection the write's timeout closed, and waits for this.
		ws.dispatchIncoming(&wsRead{err: err, at: time.Now()})
	}
	return false, err
}

// DialContext establishes a new WebSocket connection bound to ctx. Canceling ctx aborts a dial
// in progress; once connected, canceling ctx (or calling Close) unblocks in-flight reads and
// closes the connection with the RFC 6455 closing handshake, bounded by WithCloseGrace. A
// write in flight when ctx ends is not cut off: the close frame follows it once it finishes
// (within the timeout), and Close waits for it at most the close grace before dropping the
// connection. If required, specify custom headers to merge with the default headers.
//
// A WSStat instance is single-use: after a successful dial (or a Close), DialContext returns
// an error; create a new instance to reconnect. A failed dial leaves the instance reusable.
// A redirect fails the dial: it is not followed, and the error names its status and target.
// Sets times: dialStart, wsHandshakeDone
func (ws *WSStat) DialContext(
	ctx context.Context, targetURL *url.URL, customHeaders http.Header,
) error {
	// A nil ctx would panic in context.WithCancel below; the Measure* contract promises a clean
	// abort instead, and direct callers get the same guarantee.
	if ctx == nil {
		return errors.New("wsstat: nil context")
	}
	// Close is permanent (closeOnce is consumed), so a redial would start pumps that
	// nothing can ever cancel; a second dial on a live instance would orphan the first
	// connection and its pumps. Guard both.
	if ws.closed.Load() {
		return ErrClosed
	}
	if !ws.dialed.CompareAndSwap(false, true) {
		return errors.New("wsstat: instance already dialed; create a new WSStat to reconnect")
	}
	// Install the connection context from the caller, replacing the placeholder created in New so
	// the pumps and read/write paths honor caller cancellation and deadlines.
	ws.cancel()
	ws.ctx, ws.cancel = context.WithCancel(ctx)

	ws.result.URL = targetURL
	ws.result.Proxy = proxyForTarget(targetURL)
	// Option headers form the base; headers passed to this call override them per key.
	headers := cloneHeaders(ws.headers)
	for name, values := range customHeaders {
		headers[name] = append([]string(nil), values...)
	}
	// net/http drops a Host key from the header map when writing the request; the override
	// must travel via DialOptions.Host to reach the wire.
	hostOverride := headers.Get("Host")
	headers.Del("Host")
	compression := websocket.CompressionDisabled
	if ws.compress {
		compression = websocket.CompressionContextTakeover
	}
	dialCtx, attempt := ws.beginDial()
	conn, resp, err := websocket.Dial(dialCtx, targetURL.String(), &websocket.DialOptions{
		HTTPClient:      ws.httpClient,
		HTTPHeader:      headers,
		Host:            hostOverride,
		Subprotocols:    ws.subprotocols,
		CompressionMode: compression,
		OnPingReceived:  ws.onPing,
	})
	attempt.end()
	if err != nil {
		// The pumps never started; release the caller's ctx and allow a retry on the same
		// instance, which installs a fresh connection context.
		ws.cancel()
		ws.dialed.Store(false)
		return dialError(targetURL, resp, err)
	}
	ws.timings.wsHandshakeDone = time.Now()
	conn.SetReadLimit(ws.readLimit) // bound a single message; negative disables the limit
	ws.conn.Store(conn)
	// Result.IPs was set to the connected address by the transport during the handshake.

	// Start the read and write pumps after successful setup
	ws.wgPumps.Add(2)
	go ws.readPump()
	go ws.writePump()

	// Capture request and response headers
	if hostOverride != "" {
		headers.Set("Host", hostOverride)
	}
	ws.result.RequestHeaders = applyDefaultHeaders(headers)
	ws.result.ResponseHeaders = resp.Header

	// Capture the negotiated subprotocol and compression extension.
	ws.result.Subprotocol = conn.Subprotocol()
	ws.result.Compression = resp.Header.Get("Sec-WebSocket-Extensions")

	return nil
}

// isRedirect reports whether status is one net/http would follow to the response's Location.
func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// dialError describes a failed dial to target; resp is nil if the server did not answer.
func dialError(target *url.URL, resp *http.Response, err error) error {
	if resp == nil {
		return fmt.Errorf("failed to establish WebSocket connection: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if isRedirect(resp.StatusCode) {
		return redirectError(target, resp, err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBodyBytes))
	return fmt.Errorf("failed dial response '%s': %w", string(body), err)
}

// redirectError describes a redirect that answered the handshake to target; err is the dial
// error it caused. The server controls Location: userinfo is dropped, %q keeps control
// characters from the terminal, and its precision bounds the length.
func redirectError(target *url.URL, resp *http.Response, err error) error {
	status := fmt.Sprintf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	// Resolved against target rather than with resp.Location, to keep the ws/wss scheme.
	location := resp.Header.Get("Location")
	u, parseErr := target.Parse(location)
	// An opaque URL (http:user:pass@host) can hold credentials that User does not expose.
	if location == "" || parseErr != nil || u.Opaque != "" {
		return fmt.Errorf("server answered with a redirect (%s) without a valid Location: %w",
			status, err)
	}
	u.User = nil
	return fmt.Errorf("server answered with a redirect (%s) to %.2048q, not followed: %w",
		status, u.String(), err)
}

// cloneHeaders preserves multi-value headers by copying each value individually.
func cloneHeaders(src http.Header) http.Header {
	if src == nil {
		return http.Header{}
	}
	dst := make(http.Header, len(src))
	for name, values := range src {
		copied := make([]string, len(values))
		copy(copied, values)
		dst[name] = copied
	}
	return dst
}

// applyDefaultHeaders merges documented defaults without overwriting user-provided values.
func applyDefaultHeaders(headers http.Header) http.Header {
	dst := headers
	if dst == nil {
		dst = http.Header{}
	}
	for k, vals := range documentedDefaultHeaders {
		if _, exists := dst[k]; exists {
			continue
		}
		copied := make([]string, len(vals))
		copy(copied, vals)
		dst[k] = copied
	}
	return dst
}

// enqueueWrite queues a frame for the write pump without recording a write timing.
// It reports whether the frame was queued; false means the connection is not yet
// established or is closing, and the frame was dropped.
func (ws *WSStat) enqueueWrite(messageType int, data []byte) bool {
	// Before DialContext there is no write pump: a queued frame would wait out the dial,
	// counting it in its round trip, or block for good on an unbuffered queue. Loading conn
	// first also orders the ws.ctx reads below after DialContext installed it.
	if ws.conn.Load() == nil {
		ws.log.Debug().Msg("Dropping write message, connection not established")
		return false
	}
	// Check if connection is closing before attempting to write
	select {
	case <-ws.ctx.Done():
		ws.log.Debug().Msg("Dropping write message, connection closing")
		return false
	default:
	}

	select {
	case ws.writeChan <- &wsWrite{data: data, messageType: messageType}:
		return true
	case <-ws.ctx.Done():
		// Connection is closing, drop the message
		ws.log.Debug().Msg("Dropping write message, connection closing")
		return false
	}
}

// WriteMessage sends a message through the WebSocket connection. A message written before
// DialContext succeeds, or once the connection is closing, is dropped and records no
// timing, keeping the write/read ledgers pairable.
// Sets time: MessageWrites
func (ws *WSStat) WriteMessage(messageType int, data []byte) {
	t := time.Now()
	if !ws.enqueueWrite(messageType, data) {
		return
	}
	ws.timings.mu.Lock()
	ws.timings.messageWrites = append(ws.timings.messageWrites, t)
	ws.timings.mu.Unlock()
}

// WriteMessageJSON sends a message through the WebSocket connection. Like WriteMessage, it
// drops a message written before DialContext succeeds or once the connection is closing;
// a dropped message (or one that fails to marshal) records no timing, keeping the
// write/read ledgers pairable.
// Sets time: MessageWrites
func (ws *WSStat) WriteMessageJSON(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		ws.log.Debug().Err(err).Msg("Failed to encode JSON")
		return
	}
	ws.WriteMessage(TextMessage, b)
}

// WriteMessageFragmented sends data as a single text or binary message split across
// len(fragments)+1 WebSocket frames: coder's streaming Writer emits one non-final frame per
// Write call for uncompressed messages, then a trailing empty continuation frame carrying the
// FIN bit from its Close. Each fragment is written synchronously, bypassing the write pump;
// run it on a connection dialed without compression, since permessage-deflate does not
// preserve fragment boundaries. fragments must be non-empty. Returns ErrClosed or
// ErrConnectionNotEstablished when the connection is unusable, and any transport error
// otherwise. Like a failed WriteMessage, a write that fails other than on an already-closed
// connection (its timeout, say) ends the connection and is reported to active subscriptions
// as its cause; it returns once teardown is done. Records no message timing.
func (ws *WSStat) WriteMessageFragmented(messageType int, fragments [][]byte) error {
	if len(fragments) == 0 {
		return errors.New("wsstat: no fragments to write")
	}
	if ws.closed.Load() {
		return ErrClosed
	}
	conn := ws.conn.Load()
	if conn == nil {
		return ErrConnectionNotEstablished
	}

	// Hold writeMu like the write pump, so a write whose timeout kills the connection flags
	// it before the read pump or the close goroutine acts on the dead conn. The timeout
	// starts once it is held, so waiting out a pump write does not spend it, and is the
	// write's only bound, as in the write pump, so a connection context end does not cut it off.
	ws.writeMu.Lock()
	// A teardown that began while this waited for writeMu has already waited out the writes
	// before its close frame; a message started now would be cut off by it.
	if ws.closed.Load() {
		ws.writeMu.Unlock()
		return ErrClosed
	}
	writeCtx, cancel := context.WithTimeout(context.Background(), ws.timeout)
	err := writeFragments(writeCtx, conn, messageType, fragments)
	ws.noteWriteEnd(writeCtx)
	// As in the write pump, record the write's failure as the cause under writeMu, before the
	// read pump's net.ErrClosed fallout can be. A net.ErrClosed is fallout from something else
	// closing the conn, unless the write's own timeout had ended: coder's kill can surface as
	// net.ErrClosed from the next fragment, so keep the deadline in the recorded cause.
	failed := false
	if err != nil && (!errors.Is(err, net.ErrClosed) || writeCtx.Err() != nil) {
		if errors.Is(err, net.ErrClosed) {
			err = fmt.Errorf("%w: %w", err, writeCtx.Err())
		}
		failed = ws.recordPumpErr(err)
	}
	if failed {
		ws.dispatchIncoming(&wsRead{err: err, at: time.Now()})
	}
	cancel()
	ws.writeMu.Unlock()
	// The write pump tears down after a failed write; so does this, so the recorded cause never
	// outlives the connection (a timeout spent waiting on coder's lock does not kill it). Never
	// under writeMu, which the closing handshake's recordCloseEcho takes.
	if failed {
		ws.teardown()
	}
	return err
}

// writeFragments writes fragments as one message on conn under ctx.
func writeFragments(
	ctx context.Context, conn *websocket.Conn, messageType int, fragments [][]byte,
) error {
	w, err := conn.Writer(ctx, toCoderType(messageType))
	if err != nil {
		return fmt.Errorf("open fragmented writer: %w", err)
	}
	for _, fragment := range fragments {
		if _, err := w.Write(fragment); err != nil {
			_ = w.Close()
			return fmt.Errorf("write fragment: %w", err)
		}
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("close fragmented writer: %w", err)
	}
	return nil
}

// PingPong sends a ping through the WebSocket connection and blocks until the matching pong
// is received. coder's Ping is a synchronous round-trip, so both the write and read timings
// are recorded around the single call.
// Sets result times: MessageReads, MessageWrites
func (ws *WSStat) PingPong() error {
	return ws.PingPongContext(context.Background())
}

// PingPongContext is PingPong with the pong wait additionally bounded by ctx: the round-trip
// ends at the earliest of ctx's cancellation, the connection's context, and the read timeout.
// It lets a caller-side deadline or interrupt cut short a ping blocked on an unresponsive peer.
func (ws *WSStat) PingPongContext(ctx context.Context) error {
	if ws.closed.Load() {
		return ErrClosed
	}
	conn := ws.conn.Load()
	if conn == nil {
		return ErrConnectionNotEstablished
	}

	// coder drops the connection when the context of an in-flight write ends, so the ping
	// runs under the read timeout alone and ctx and the connection's context only cut the
	// wait short: a cancel landing mid-write would otherwise cost the closing handshake. An
	// abandoned ping ends at its pong, the timeout, or teardown's close.
	pingCtx, cancel := context.WithTimeout(context.Background(), ws.timeout)
	done := make(chan error, 1)
	// Record both ends only once the round-trip completed. A ping whose pong never arrives
	// records no timing at all, keeping the write/read ledgers pairable — an unbalanced
	// ledger makes calculateResultLocked zero MessageRTT and MessageCount for the rest of
	// the connection's life. Popping the write on error is not an option: PingPong is not
	// serialized against WriteMessage, so it could remove another goroutine's entry.
	start := time.Now()
	go func() {
		defer cancel()
		ws.pingMu.RLock()
		defer ws.pingMu.RUnlock()
		err := conn.Ping(pingCtx)
		// A ping write cut off by its context end kills the conn like a message write.
		// coder also bounds the write with its own 5s timeout, seen only as the error's
		// deadline (the pong wait runs under pingCtx alone). Both are recorded under
		// pingMu, which the read pump waits out before reporting the kill's fallout.
		ws.noteWriteEnd(pingCtx)
		if errors.Is(err, net.ErrClosed) && pingCtx.Err() != nil {
			// As in the write pump: coder can report the conn its timeout closed over the
			// expired context when it sees both at once, so keep the deadline in the error.
			err = fmt.Errorf("%w: %w", err, pingCtx.Err())
		}
		if errors.Is(err, context.DeadlineExceeded) {
			ws.closeEchoLost.Store(true)
			ws.pingErr.Store(&err)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			return err
		}
	case <-ctx.Done():
		return fmt.Errorf("failed to wait for pong: %w", ctx.Err())
	case <-ws.ctx.Done():
		return fmt.Errorf("failed to wait for pong: %w", ws.ctx.Err())
	}

	ws.timings.mu.Lock()
	ws.timings.messageWrites = append(ws.timings.messageWrites, start)
	ws.timings.messageReads = append(ws.timings.messageReads, time.Now())
	ws.timings.mu.Unlock()
	return nil
}

// classifyReadErr applies the close-status contract shared by the read methods: a
// normal or going-away close passes through as-is, any other close status is wrapped
// as an unexpected close error, and non-close errors pass through unchanged.
func classifyReadErr(err error) error {
	status := websocket.CloseStatus(err)
	if status != -1 &&
		status != websocket.StatusNormalClosure &&
		status != websocket.StatusGoingAway {
		return fmt.Errorf("unexpected close error: %w", err)
	}
	return err
}

// CloseStatus returns the RFC 6455 close status code carried by an error returned from
// ReadMessage or ReadMessageJSON, or -1 if err is nil or carries no close status. It wraps
// coder/websocket's CloseStatus so callers need not import the transport package; because
// classifyReadErr preserves the error chain, a wrapped "unexpected close error" still yields
// its code.
func CloseStatus(err error) int {
	return int(websocket.CloseStatus(err))
}

// ReceivedCloseStatus returns the RFC 6455 close status the peer sent in its close frame,
// as observed by the read pump, or -1 if no close frame has been read. It is the reliable
// companion to CloseStatus for the closing handshake: when the connection is closed with
// CloseWith, the peer's echoed status is captured here even though the buffered read error
// carrying it can lose the delivery race with teardown. It errs toward -1: once a write's or
// ping's context has ended by the time it returned (even if the frame went out whole, or a
// ping only timed out waiting for its pong), a control frame coder handles inside a read (such
// as its pong reply) hit coder's own timeout, or a read failed on anything but the peer's close
// frame (a local kill before the close began, a malformed frame, a message over the read
// limit), an echo read only by the closing handshake is not reported. A kill
// that coder reports only as a closed connection while a close is already in progress (its own
// control-frame timeout firing just as the frame went out) cannot be told apart from the close
// and is not caught.
func (ws *WSStat) ReceivedCloseStatus() int {
	return int(ws.recvCloseStatus.Load())
}

// handleRead processes a value received from readChan, recording read timing on success.
// The timing is the frame's arrival in the read pump, not the moment the consumer drained
// the channel, so time spent buffered does not inflate MessageRTT.
func (ws *WSStat) handleRead(msg *wsRead) (int, []byte, error) {
	if msg.torn {
		return msg.messageType, nil, closedErr(msg.err)
	}
	if msg.err != nil {
		return msg.messageType, nil, classifyReadErr(msg.err)
	}
	ws.timings.mu.Lock()
	ws.timings.messageReads = append(ws.timings.messageReads, msg.at)
	ws.timings.mu.Unlock()
	return msg.messageType, msg.data, nil
}

// ReadMessage reads a message from the WebSocket connection and measures the round-trip time.
// If an error occurs, it will be returned. Buffered messages and errors are returned first.
// A read error (a peer close, a read timeout) is returned as-is, once. After that, or once
// Close, the dial context, or a failed write ends the connection, a call returns ErrClosed,
// wrapping what ended it, if anything did; a call already blocked then may instead wrap the
// connection context's error (context.Canceled after Close).
// Sets time: MessageReads
func (ws *WSStat) ReadMessage() (int, []byte, error) {
	msg, err := ws.nextRead(nil)
	if err != nil {
		return 0, nil, err
	}
	return ws.handleRead(msg)
}

// nextRead takes the next read off readChan without recording a timing. If expire fires while
// it waits, it returns a read that failed with context.DeadlineExceeded.
func (ws *WSStat) nextRead(expire <-chan time.Time) (*wsRead, error) {
	// Drain a buffered read/error first: readPump enqueues an inbound error and then closes,
	// so checking closed before draining could mask a real close/read-limit error as ErrClosed.
	select {
	case msg := <-ws.readChan:
		return msg, nil
	default:
	}
	if ws.closed.Load() {
		// After the caller's own Close nothing ended the connection: plain ErrClosed.
		return nil, closedErr(ws.terminalErr())
	}
	if ws.conn.Load() == nil {
		return nil, ErrConnectionNotEstablished
	}
	select {
	case <-ws.ctx.Done():
		// A write failure tears down without a read to carry it; report it over the cancel.
		cause := ws.terminalErr()
		if cause == nil {
			cause = ws.ctx.Err()
		}
		return nil, closedErr(cause)
	case msg := <-ws.readChan:
		return msg, nil
	case <-expire:
		return &wsRead{err: context.DeadlineExceeded}, nil
	}
}

// closedErr is the error for a read on an ended connection: ErrClosed, wrapping cause (what
// ended it, such as a pump failure or the peer's close) when there is one, so the cause stays
// visible while read-until-closed loops still end on ErrClosed.
func closedErr(cause error) error {
	if cause == nil {
		return ErrClosed
	}
	return fmt.Errorf("%w: %w", ErrClosed, classifyReadErr(cause))
}

// decodeRead unmarshals a successful read result as JSON, propagating any read error.
func decodeRead(data []byte, readErr error) (any, error) {
	if readErr != nil {
		return nil, readErr
	}
	var resp any
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ReadMessageJSON reads a message from the WebSocket connection and measures the round-trip time.
// Numbers decode as float64, which loses precision beyond 2^53. For exact numbers, use
// ReadMessage and decode the data yourself.
// Sets time: MessageReads
func (ws *WSStat) ReadMessageJSON() (any, error) {
	_, p, err := ws.ReadMessage()
	return decodeRead(p, err)
}

// ExtractResult calculate the current results and returns a copy of the Result object.
// Safe to call concurrently with the read/write/subscription methods and with Close.
func (ws *WSStat) ExtractResult() *Result {
	ws.resultMu.Lock()
	defer ws.resultMu.Unlock()
	ws.calculateResultLocked()

	resultCopy := *ws.result
	if ws.result.Subscriptions != nil {
		clone := make(map[string]SubscriptionStats, len(ws.result.Subscriptions))
		maps.Copy(clone, ws.result.Subscriptions)
		resultCopy.Subscriptions = clone
	}
	return &resultCopy
}

// gracefulClose performs coder's two-way RFC 6455 closing handshake (write Close frame,
// wait for the peer's echo), bounded by closeGrace. It first waits out a message write in
// flight, since coder hands the close frame the socket at the next frame boundary and would
// cut a fragmented message short; that wait spends the same grace, capped at maxCloseGrace
// so WithCloseGrace's documented ceiling holds. coder's Close blocks on a
// hard-coded 5s wait for the echo (waitCloseHandshake); a write-only / non-echoing peer never
// echoes, so on timeout the raw socket is forced shut, which unblocks coder's read and write
// and lets the close goroutine return instead of stalling the full 5s.
func (ws *WSStat) gracefulClose(conn *websocket.Conn) {
	status, reason := websocket.StatusNormalClosure, ""
	if f := ws.closeFrame.Load(); f != nil {
		status, reason = f.code, f.reason
	}
	timer := time.NewTimer(min(ws.closeGrace, maxCloseGrace))
	defer timer.Stop()
	expired := !ws.awaitWriteIdle(timer.C)
	if expired {
		ws.forceShut()
	}
	closed := make(chan struct{})
	var closeErr error
	go func() {
		defer close(closed)
		closeErr = conn.Close(status, reason)
		if closeErr != nil {
			ws.log.Debug().Err(closeErr).Msg("close handshake")
		}
	}()
	if expired {
		<-closed
		return
	}

	select {
	case <-closed:
		// The handshake completed within grace: surface the peer's echo in case coder's
		// internal close handshake consumed it before the read pump could observe it.
		ws.recordCloseEcho(status, closeErr)
	case <-timer.C:
		ws.forceShut()
		<-closed
	}
}

// awaitWriteIdle waits until no message write holds writeMu, or until expire fires, and
// reports whether the write finished in time. The wait runs in its own goroutine so teardown
// never holds writeMu; a write still in flight at expiry ends once forceShut closes the
// socket under it, releasing the goroutine.
func (ws *WSStat) awaitWriteIdle(expire <-chan time.Time) bool {
	idle := make(chan struct{})
	go func() {
		ws.writeMu.Lock()
		close(idle)
		ws.writeMu.Unlock()
	}()
	select {
	case <-idle:
		return true
	case <-expire:
		return false
	}
}

// forceShut closes the raw socket once the close grace is spent.
func (ws *WSStat) forceShut() {
	ws.log.Debug().Dur("grace", ws.closeGrace).
		Msg("close handshake timed out, forcing teardown")
	if nc := ws.netConn.Load(); nc != nil {
		_ = (*nc).Close()
	}
}

// Close-code bounds for CloseWith validation (RFC 6455 §7.4). closeCodeReserved (1004) is
// reserved; the 3000-4999 range is for registered/private application use. The 1005/1006/1015
// codes are local-only sentinels (via coder's StatusNoStatusRcvd/AbnormalClosure/TLSHandshake)
// that must never be sent on the wire.
const (
	closeCodeReserved websocket.StatusCode = 1004
	closeCodeAppMin   websocket.StatusCode = 3000
	closeCodeAppMax   websocket.StatusCode = 4999
)

// validCloseCode reports whether code is a close status that may be sent on the wire. Mirrors
// coder/websocket's internal validation, leaving 1000-1003, 1007-1014 and the 3000-4999
// application range.
func validCloseCode(code int) bool {
	c := websocket.StatusCode(code)
	switch c {
	case closeCodeReserved, websocket.StatusNoStatusRcvd,
		websocket.StatusAbnormalClosure, websocket.StatusTLSHandshake:
		return false
	}
	if c >= websocket.StatusNormalClosure && c <= websocket.StatusBadGateway {
		return true
	}
	return c >= closeCodeAppMin && c <= closeCodeAppMax
}

// closeFrame is the close-handshake code/reason pair CloseWith installs before teardown.
type closeFrame struct {
	code   websocket.StatusCode
	reason string
}

// CloseWith closes the connection sending a chosen close code and reason in the RFC 6455
// closing handshake, instead of Close's default StatusNormalClosure (1000) with an empty
// reason. code must be a sendable close status (1000-1003, 1007-1014, or 3000-4999) and
// reason valid UTF-8 (RFC 6455 §5.5.1) of at most 123 bytes (the control-frame payload limit
// minus the 2-byte code); an invalid code or reason returns an error without closing. Returns
// ErrClosed if the connection is already closing. Otherwise teardown proceeds exactly as
// Close, which it calls; like Close it is idempotent, but the code/reason only take effect
// for the first CloseWith to install them before a close is initiated.
func (ws *WSStat) CloseWith(code int, reason string) error {
	if ws.closed.Load() {
		return ErrClosed
	}
	if !validCloseCode(code) {
		return fmt.Errorf("wsstat: invalid close code %d", code)
	}
	if len(reason) > maxCloseReasonBytes {
		return fmt.Errorf("wsstat: close reason exceeds %d bytes", maxCloseReasonBytes)
	}
	if !utf8.ValidString(reason) {
		return errors.New("wsstat: close reason is not valid UTF-8")
	}
	ws.closeFrame.CompareAndSwap(nil, &closeFrame{code: websocket.StatusCode(code), reason: reason})
	ws.Close()
	return nil
}

// recordPumpErr records err as the failure that ends the connection and reports whether it did:
// not when a teardown is already under way (err is then its fallout, not its cause), or when
// another pump's failure was recorded first.
func (ws *WSStat) recordPumpErr(err error) bool {
	if ws.closed.Load() || ws.ctx.Err() != nil {
		return false
	}
	return ws.pumpErr.CompareAndSwap(nil, &err)
}

// recordReadErr is recordPumpErr for the read pump. A read failing with net.ErrClosed means our
// side closed the connection, which coder does when a write or ping times out, before the write
// or ping returns: wait out any in-flight write so its failure, the cause, is recorded first, and
// any in-flight ping so its timeout replaces read.err as the cause. Call it without readMu, which
// recordCloseEcho takes after writeMu and pingMu.
func (ws *WSStat) recordReadErr(read *wsRead) bool {
	if errors.Is(read.err, net.ErrClosed) {
		ws.writeMu.Lock()
		defer ws.writeMu.Unlock()
		ws.pingMu.Lock()
		defer ws.pingMu.Unlock()
		if p := ws.pingErr.Load(); p != nil && !ws.closed.Load() {
			read.err = *p
		}
	}
	return ws.recordPumpErr(read.err)
}

// terminalErr is the error subscriptions report when a teardown ends them: the pump failure that
// caused it, else the connection context's deadline error, else nil for a cancellation.
func (ws *WSStat) terminalErr() error {
	if p := ws.pumpErr.Load(); p != nil {
		return *p
	}
	if err := ws.ctx.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// finalizeSubscriptions ends every active subscription with finalErr.
func (ws *WSStat) finalizeSubscriptions(finalErr error) {
	for _, state := range ws.activeSubscriptions() {
		ws.finalizeSubscription(state, finalErr)
	}
}

// Close closes the WebSocket connection and cleans up the WSStat instance. Subscriptions it
// ends report a nil SubscriptionStats.Error. Once a close begins, pings from the peer are no
// longer answered with a pong.
// Sets result times: CloseDone
func (ws *WSStat) Close() {
	ws.callerClosed.Store(true)
	ws.teardown()
}

// teardown runs the shutdown sequence once. The pumps call it directly when the connection
// fails, so their subscriptions keep the error that ended them.
func (ws *WSStat) teardown() {
	ws.closeOnce.Do(func() {
		ws.closed.Store(true)
		// Graceful close FIRST, while the read pump is still alive so the server's Close
		// echo is read off the socket before TCP teardown. Ordering is load-bearing:
		// canceling the context first would kill the read pump before the echo arrives
		// and force an ungraceful 1006 teardown.
		if conn := ws.conn.Load(); conn != nil {
			ws.gracefulClose(conn)
		}

		// Record closeDone after the handshake completes for accurate timing.
		// Guarded by resultMu because calculateResultLocked reads it and a concurrent
		// ExtractResult may be calculating at the same time.
		ws.resultMu.Lock()
		ws.timings.closeDone = time.Now()
		ws.resultMu.Unlock()

		// Now stop the pumps and finalize subscriptions.
		ws.cancel()
		ws.readCancel()

		ws.finalizeSubscriptions(ws.terminalErr())

		ws.resultMu.Lock()
		ws.calculateResultLocked()
		ws.resultMu.Unlock()

		// Wait for pumps to finish
		pumpsTimeoutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		done := make(chan struct{})
		go func() {
			ws.wgPumps.Wait()
			close(done)
		}()

		pumpsFinished := false
		select {
		case <-done:
			pumpsFinished = true
			// All goroutines finished
		case <-pumpsTimeoutCtx.Done():
			ws.log.Warn().Msg("Timeout closing WSStat pumps")
		}

		if pumpsFinished {
			ws.conn.Store(nil)
		}

		// Note: Channels are intentionally NOT closed here.
		// The pumps have exited due to context cancellation, and the channels
		// will be garbage collected when the WSStat instance is no longer referenced.
		// This avoids race conditions with external goroutines calling WriteMessage()
		// or ReadMessage() after Close(). Those methods check ws.ctx.Done() and
		// return early if the connection is closed.
	})
}

// dialTarget represents a target address for dialing a WebSocket connection.
type dialTarget struct {
	host  string
	port  string
	addrs []string
}

// redirectTransport drops the body of a redirect, and a Location that does not parse. Dial
// would wait for the body, which no error reports. http.Client parses Location before
// consulting CheckRedirect, and would replace the response with an error that hides the status
// and looks like a transport failure.
type redirectTransport struct {
	*http.Transport
}

// RoundTrip implements http.RoundTripper.
func (t redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.Transport.RoundTrip(req)
	if err != nil || !isRedirect(resp.StatusCode) {
		return resp, err
	}
	_ = resp.Body.Close()
	resp.Body = http.NoBody
	if _, err := resp.Location(); err != nil {
		resp.Header.Del("Location")
	}
	return resp, nil
}

// newHTTPClient builds the instrumented *http.Client that coder's websocket.Dial uses to
// run the handshake. The transport's DialContext/DialTLSContext carry the per-phase timing
// instrumentation for the DNS, TCP, and TLS phases, recorded on the context's dialAttempt.
// Sets timings: dnsLookupDone, tcpConnected, tlsHandshakeDone.
func newHTTPClient(
	tlsConf *tls.Config,
	timeout time.Duration,
	resolves map[string]string,
) *http.Client {
	transport := &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DisableKeepAlives: true,  // one connection per WSStat dial
		ForceAttemptHTTP2: false, // WebSocket upgrade requires HTTP/1.1

		// Only consulted on the proxied path, where net/http owns the target handshake and
		// never calls DialTLSContext: connectMethod.scheme() reports the proxy's scheme, so
		// the hasCustomTLSDialer branch is skipped. Without this the proxied handshake would
		// run with a nil config, ignoring WithTLSConfig entirely — which fails the dial
		// outright against any certificate that does not chain to the system roots.
		TLSClientConfig: tlsConf,

		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			attempt := attemptFrom(ctx)
			target, err := resolveDialTargets(ctx, addr, attempt, resolves)
			if err != nil {
				return nil, err
			}

			return dialWithAddresses(ctx, network, target, timeout, attempt, nil)
		},

		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			attempt := attemptFrom(ctx)
			target, err := resolveDialTargets(ctx, addr, attempt, resolves)
			if err != nil {
				return nil, err
			}

			wrap := func(netConn net.Conn) (net.Conn, error) {
				tlsConfig := tlsConf
				if tlsConfig == nil {
					tlsConfig = &tls.Config{}
				}
				if tlsConfig.ServerName == "" {
					tlsConfig = tlsConfig.Clone()
					tlsConfig.ServerName = target.host
				}

				// Bound the handshake explicitly: net/http detaches the dial context
				// (context.WithoutCancel) and abandons the dial goroutine when the request
				// deadline passes, so a peer that completes the TCP connect but never speaks
				// TLS would otherwise park this goroutine and its socket forever.
				tlsConn := tls.Client(netConn, tlsConfig)
				hsCtx, hsCancel := context.WithTimeout(ctx, timeout)
				defer hsCancel()
				if err := tlsConn.HandshakeContext(hsCtx); err != nil {
					return nil, errors.Join(err, tlsConn.Close())
				}

				done := time.Now()
				state := tlsConn.ConnectionState()
				attempt.record(func(ws *WSStat) {
					ws.timings.tlsHandshakeDone = done
					ws.result.TLSState = &state
				})

				return tlsConn, nil
			}

			return dialWithAddresses(ctx, network, target, timeout, attempt, wrap)
		},
	}

	return &http.Client{
		Transport: redirectTransport{transport},
		Timeout:   timeout, // overall handshake timeout
		// Do not follow redirects: each hop would overwrite the phase timings and send the
		// caller's headers to a target the caller did not name, possibly in plaintext.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// proxyForTarget reports the proxy net/http will route the handshake through, with credentials
// redacted so the value is safe to print, or "" when the dial is direct. The scheme is mapped
// the way the transport sees it (ws→http, wss→https) so the HTTP_PROXY/HTTPS_PROXY split and
// NO_PROXY matching resolve exactly as they will for the real request — including the rule that
// loopback and localhost targets are never proxied.
//
// http.ProxyFromEnvironment reads the environment once per process, so a caller that mutates
// the proxy variables after the process's first HTTP request sees neither the new proxy nor a
// change here.
func proxyForTarget(targetURL *url.URL) string {
	return proxyForTargetVia(targetURL, http.ProxyFromEnvironment)
}

// proxyForTargetVia is proxyForTarget with the resolver injected, so the scheme mapping and
// redaction are testable without mutating the environment (which ProxyFromEnvironment's
// process-wide sync.Once would ignore anyway).
func proxyForTargetVia(
	targetURL *url.URL, resolve func(*http.Request) (*url.URL, error),
) string {
	if targetURL == nil {
		return ""
	}
	probe := *targetURL
	switch probe.Scheme {
	case "wss":
		probe.Scheme = "https"
	case "ws":
		probe.Scheme = "http"
	default:
		// Leave anything else alone; the resolver returns no proxy for it.
	}
	proxyURL, err := resolve(&http.Request{URL: &probe})
	if err != nil || proxyURL == nil {
		return ""
	}
	return proxyURL.Redacted()
}

// resolveDialTargets resolves the target address for dialing a WebSocket connection.
// If a DNS override exists for the host:port combination, it is used instead of DNS lookup.
func resolveDialTargets(
	ctx context.Context,
	addr string,
	attempt *dialAttempt,
	resolves map[string]string,
) (dialTarget, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return dialTarget{}, err
	}

	// Check for DNS override first
	key := net.JoinHostPort(strings.ToLower(host), port)
	if overrideIP, ok := resolves[key]; ok {
		attempt.dnsDone()
		return dialTarget{
			host:  host,
			port:  port,
			addrs: []string{overrideIP},
		}, nil
	}

	// Fall back to DNS lookup
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return dialTarget{}, err
	}

	attempt.dnsDone()
	if len(addrs) == 0 {
		return dialTarget{}, fmt.Errorf("no addresses found for %s", host)
	}

	return dialTarget{host: host, port: port, addrs: addrs}, nil
}

// dialWithAddresses dials a WebSocket connection using the specified network and target address.
func dialWithAddresses(
	ctx context.Context,
	network string,
	target dialTarget,
	timeout time.Duration,
	attempt *dialAttempt,
	wrap func(net.Conn) (net.Conn, error),
) (net.Conn, error) {
	// The addresses are tried in order, so one budget covers them all: each attempt gets an
	// even share of what remains, the way net.Dialer splits its own deadline. A blackholed
	// first address (say, unreachable IPv6 sorted first) then cannot starve the rest. The
	// budget runs from the start of the request, as the http.Client timeout that ends the
	// handshake does: net/http detaches the dial context from the request, so ctx carries
	// no deadline on that path. A direct caller's ctx deadline still clamps it.
	deadline := attempt.start.Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	var dialErr error
	for i, ip := range target.addrs {
		start := time.Now()
		attemptDeadline, ok := partialDeadline(start, deadline, len(target.addrs)-i)
		if !ok {
			// Budget spent: report the last attempt's failure, or a dial timeout (so
			// errors.Is(err, context.DeadlineExceeded) holds) if none ran.
			if dialErr == nil {
				dialErr = &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
			}
			break
		}
		attemptCtx, cancel := context.WithDeadline(ctx, attemptDeadline)
		netConn, err := dialContext(attemptCtx, network, net.JoinHostPort(ip, target.port))
		cancel()
		if err != nil {
			dialErr = err
			continue
		}

		connected := time.Now()
		attempt.record(func(ws *WSStat) {
			ws.timings.tcpStart = start
			ws.timings.tcpConnected = connected
			// Record the actually-connected address. Overwritten per attempt so the value
			// reflects the IP whose connection is ultimately returned.
			ws.result.IPs = []string{ip}
			// Capture the raw conn (not the TLS wrapper) so Close can force the underlying
			// socket shut if the peer never echoes the closing handshake; closing it unblocks
			// coder's read regardless of the TLS layer.
			ws.netConn.Store(&netConn)
		})

		if wrap == nil {
			return netConn, nil
		}

		wrappedConn, err := wrap(netConn)
		if err != nil {
			dialErr = err
			_ = netConn.Close()
			continue
		}

		return wrappedConn, nil
	}

	if dialErr != nil {
		return nil, dialErr
	}

	return nil, fmt.Errorf("no addresses found for %s", target.host)
}

// minDialAttempt is the shortest share of the dial budget an attempt is given while more
// addresses remain; below it, an attempt gets everything that is left.
const minDialAttempt = 2 * time.Second

// dialContext dials one address; a variable so tests can simulate an unreachable peer.
var dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// partialDeadline returns the deadline for one dial attempt, given the overall deadline
// and the number of addresses (including this one) still to try. It reports false once the
// overall deadline has passed.
func partialDeadline(now, deadline time.Time, addrsLeft int) (time.Time, bool) {
	remaining := deadline.Sub(now)
	if remaining <= 0 {
		return time.Time{}, false
	}
	share := remaining / time.Duration(addrsLeft)
	if share < minDialAttempt {
		share = min(minDialAttempt, remaining)
	}
	return now.Add(share), true
}

// durationSinceDial returns the duration since the dial started.
func (ws *WSStat) durationSinceDial(ts time.Time) time.Duration {
	if ws.timings == nil || ts.IsZero() {
		return 0
	}
	return ts.Sub(ws.timings.dialStart)
}

// Option configures a WSStat instance.
type Option func(*options)

// options stores the configuration for a WSStat instance.
type options struct {
	tlsConfig    *tls.Config
	timeout      time.Duration
	closeGrace   time.Duration
	bufferSize   int
	logger       zerolog.Logger
	resolves     map[string]string // DNS resolution overrides: "host:port" → "address"
	readLimit    int64             // max inbound message size; 0 uses the default, -1 disables
	subprotocols []string          // WebSocket subprotocols to negotiate
	headers      http.Header       // headers merged into every handshake
	compress     bool              // negotiate permessage-deflate
	validateUTF8 bool              // validate UTF-8 on inbound text frames
	// unboundedReads drops the per-read timeout on the read pump (like an active
	// subscription), for long-lived sessions where control-frame traffic (ping/pong)
	// carries the connection but never surfaces as a read.
	unboundedReads bool
	// discardReads drops inbound data frames not claimed by a subscription instead of
	// queueing them on the read channel, for sessions that never call ReadMessage.
	discardReads bool
	// matchRPCID makes MeasureText pair JSON-RPC requests with their replies by id.
	matchRPCID bool
}

// WithBufferSize sets the buffer size for the read and write channels. A negative value is
// treated as 0 (unbuffered).
func WithBufferSize(n int) Option { return func(o *options) { o.bufferSize = n } }

// WithLogger sets the logger for the WSStat instance.
func WithLogger(logger zerolog.Logger) Option { return func(o *options) { o.logger = logger } }

// WithTimeout sets the timeout used for dialing and read deadlines. Zero or negative keeps
// the default (5s).
func WithTimeout(d time.Duration) Option { return func(o *options) { o.timeout = d } }

// WithUnboundedReads drops the read pump's per-read timeout so an idle connection is not torn
// down after the read/dial timeout elapses with no inbound data frame. It matches how reads
// behave while a subscription is active. Use it for long-lived sessions driven by control
// frames the read pump never sees as reads: a ping/pong monitor sends ping frames and receives
// pongs (both handled below Read), so without this the connection would be closed one timeout
// after the last data frame. PingPong keeps its own per-ping timeout, so a lost pong is still
// detected; it just no longer kills the connection.
func WithUnboundedReads() Option { return func(o *options) { o.unboundedReads = true } }

// WithDiscardReads drops inbound data frames not claimed by a subscription instead of
// queueing them on the read channel. Without it, a session that never calls ReadMessage
// (such as a ping/pong monitor) fills the read channel after bufferSize unsolicited frames
// from a chatty peer; the blocked read pump then stops calling Read, which also starves
// pong control-frame processing. Error reads are still delivered to the read channel.
func WithDiscardReads() Option { return func(o *options) { o.discardReads = true } }

// WithMatchRPCID makes MeasureText treat a message that is a JSON-RPC request as MeasureJSON
// always does: its response is the reply with the same id, not the next message received. It
// has no effect on other messages or on the methods of WSStat.
func WithMatchRPCID() Option { return func(o *options) { o.matchRPCID = true } }

// WithCloseGrace bounds how long Close waits for the peer's closing-handshake echo
// before forcing the connection shut. Zero or negative fires the teardown immediately
// rather than granting a grace window; a peer that echoes in that instant may still
// complete the handshake cleanly. Defaults to 3s.
//
// Only values below 5s take effect: the underlying coder/websocket library caps its
// own close handshake at a hard-coded 5s, so Close returns by then regardless and a
// larger grace cannot extend the wait. The useful range is (0, 5s).
func WithCloseGrace(d time.Duration) Option { return func(o *options) { o.closeGrace = d } }

// WithTLSConfig sets the TLS configuration for the connection.
func WithTLSConfig(cfg *tls.Config) Option { return func(o *options) { o.tlsConfig = cfg } }

// WithResolves sets DNS resolution overrides for specific host:port combinations.
// Map key format: "host:port", value: "ip_address".
func WithResolves(resolves map[string]string) Option {
	return func(o *options) { o.resolves = resolves }
}

// WithReadLimit bounds the size in bytes of a single inbound message. A value of 0 keeps the
// default (16 MiB); a negative value disables the limit (use with care: an unbounded message
// can exhaust memory). Defaults to 16 MiB.
func WithReadLimit(n int64) Option { return func(o *options) { o.readLimit = n } }

// WithSubprotocols sets the WebSocket subprotocols to offer during the handshake, in preference
// order. The negotiated value is reported in Result.Subprotocol.
func WithSubprotocols(subprotocols []string) Option {
	return func(o *options) { o.subprotocols = subprotocols }
}

// WithHeaders sets HTTP headers merged into every handshake request. Headers passed directly to
// Dial/DialContext take precedence over these on a per-key basis.
func WithHeaders(headers http.Header) Option {
	return func(o *options) { o.headers = headers }
}

// WithCompression enables negotiation of the permessage-deflate extension. Disabled by default.
// The negotiated extension is reported in Result.Compression.
func WithCompression(enabled bool) Option {
	return func(o *options) { o.compress = enabled }
}

// WithValidateUTF8 enables UTF-8 validation of inbound text frames. coder/websocket performs
// none (RFC 6455 §5.6 requires text payloads to be valid UTF-8); when enabled, an invalid text
// frame is logged at warn level and counted in Result.InvalidUTF8Frames rather than failing the
// connection. Disabled by default.
func WithValidateUTF8(enabled bool) Option {
	return func(o *options) { o.validateUTF8 = enabled }
}
