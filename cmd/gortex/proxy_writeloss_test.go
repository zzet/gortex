package main

import (
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

// stallingWriteConn passes the first write through, then stalls the next
// one until resume closes and fails it as a write deadline would.
type stallingWriteConn struct {
	net.Conn
	writes  atomic.Int32
	stalled chan struct{}
	resume  chan struct{}
}

func (c *stallingWriteConn) Write(p []byte) (int, error) {
	switch c.writes.Add(1) {
	case 1:
		return c.Conn.Write(p)
	case 2:
		close(c.stalled)
	}
	<-c.resume
	return 0, os.ErrDeadlineExceeded
}

// A loss found on the write side must not discard replies the reader already
// took off the connection. Here the daemon answers an edit while the relay is
// stuck writing the next request; when that write fails, the edit's real
// result reaches the host, and only the request that never left is answered
// with -32098.
func TestRelayWriteSideLossDeliversBufferedReplies(t *testing.T) {
	proxyConn, daemonConn := net.Pipe()
	t.Cleanup(func() {
		_ = daemonConn.Close()
		_ = proxyConn.Close()
	})
	conn := &stallingWriteConn{Conn: proxyConn, stalled: make(chan struct{}), resume: make(chan struct{})}
	var resumeOnce atomic.Bool
	resume := func() {
		if resumeOnce.CompareAndSwap(false, true) {
			close(conn.resume)
		}
	}
	t.Cleanup(resume)
	initial := &daemon.Client{Conn: conn, Ack: daemon.HandshakeAck{SessionID: testLogicalSessionID, DaemonInstance: "daemon-a"}}
	daemonFrames := testFrameChannel(daemonConn)
	relay := startTestRelay(t, initial, (&testDialQueue{}).dial, testProxyTimings())

	relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"edit","arguments":{"operation":"file"}}}`)
	if got := nextTestFrame(t, daemonFrames); !testFrameHasID(got, "1") {
		t.Fatalf("the edit was not forwarded: %s", got)
	}
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"edit","arguments":{"operation":"file"}}}`)
	select {
	case <-conn.stalled:
	case <-time.After(2 * time.Second):
		t.Fatal("the relay never started writing the second request")
	}

	// The relay is stuck in the write. The reader takes the edit's result
	// off the connection; once it has read the frame after it, the result is
	// buffered for the relay.
	mustWriteTestFrame(t, daemonConn, []byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`+"\n"))
	mustWriteTestFrame(t, daemonConn, []byte(`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"x"}}`+"\n"))
	resume()

	var frames [][]byte
	for len(frames) < 2 {
		frame := relay.next(t)
		if jsonFrameMethod(frame, "notifications/message") {
			continue
		}
		frames = append(frames, frame)
	}
	requireTestResult(t, frames[0], "1")
	data := requireTestError(t, frames[1], "2", proxyDaemonUnavailableCode)
	if data["retryable"] != true || data["delivery_unknown"] != false {
		t.Fatalf("second request data = %v, want retryable: none of its bytes left", data)
	}
}
