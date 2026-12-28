package wsstat

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closeNotifyConn closes done when it is first closed.
type closeNotifyConn struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

func (c *closeNotifyConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

// abandonDial dials target on ws and cancels the dial while its TCP connect is held up, so
// DialContext returns with the dial goroutine still running. Calling release lets the connect
// go through; finished is closed once net/http has dropped the late connection. Later dials
// connect at once.
func abandonDial(
	t *testing.T, ws *WSStat, target *url.URL,
) (release func(), finished <-chan struct{}) {
	t.Helper()
	orig := dialContext
	t.Cleanup(func() { dialContext = orig })

	dialing, released := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(released) })
	t.Cleanup(release) // a failed assertion must not strand the dial goroutine
	late := &closeNotifyConn{done: make(chan struct{})}
	var once sync.Once
	dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		first := false
		once.Do(func() { first = true })
		conn, err := orig(ctx, network, addr)
		if err != nil || !first {
			return conn, err
		}
		late.Conn = conn
		close(dialing)
		<-released
		return late, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-dialing
		cancel()
	}()
	require.ErrorIs(t, ws.DialContext(ctx, target, http.Header{}), context.Canceled)
	return release, late.done
}

// TestAbandonedDialDoesNotTouchResult ends a dial during its TCP connect and lets the connect
// (and TLS handshake) complete while the result is being read. The late phases must neither
// race with the reader nor show up in the result. Must pass under -race.
func TestAbandonedDialDoesNotTouchResult(t *testing.T) {
	wss := &url.URL{
		Scheme: "wss", Host: strings.TrimPrefix(newTLSEchoServer(t).URL, "https://"), Path: "/echo",
	}
	for scheme, target := range map[string]*url.URL{"ws": echoServerAddrWs, "wss": wss} {
		for name, read := range map[string]func(*WSStat){
			"ExtractResult": func(ws *WSStat) { ws.ExtractResult() },
			"Close":         (*WSStat).Close,
		} {
			t.Run(scheme+"/"+name, func(t *testing.T) {
				ws := New(WithTLSConfig(&tls.Config{InsecureSkipVerify: true}))
				defer ws.Close()
				release, finished := abandonDial(t, ws, target)

				release()
				read(ws)
				<-finished

				r := ws.ExtractResult()
				assert.NotZero(t, r.DNSLookupDone, "phase completed before the dial ended")
				assert.Zero(t, r.TCPConnected)
				assert.Zero(t, r.TLSHandshakeDone)
				assert.Empty(t, r.IPs)
				assert.Nil(t, r.TLSState)
				assert.Nil(t, ws.netConn.Load())
			})
		}
	}
}

// TestAbandonedDialDoesNotTouchRetry lets an abandoned wss:// dial complete after a ws:// retry
// on the same instance connected. The retry's stamps and its captured connection must stay.
func TestAbandonedDialDoesNotTouchRetry(t *testing.T) {
	wss := &url.URL{
		Scheme: "wss", Host: strings.TrimPrefix(newTLSEchoServer(t).URL, "https://"), Path: "/echo",
	}
	ws := New(WithTLSConfig(&tls.Config{InsecureSkipVerify: true}))
	defer ws.Close()
	release, finished := abandonDial(t, ws, wss)

	require.NoError(t, ws.DialContext(t.Context(), echoServerAddrWs, http.Header{}))
	before, conn := ws.ExtractResult(), ws.netConn.Load()

	release()
	<-finished

	after := ws.ExtractResult()
	assert.Equal(t, before.TCPConnected, after.TCPConnected)
	assert.Equal(t, before.WSHandshake, after.WSHandshake)
	assert.Zero(t, after.TLSHandshakeDone)
	assert.Nil(t, after.TLSState)
	assert.Same(t, conn, ws.netConn.Load(), "raw connection that Close force-shuts")
}
