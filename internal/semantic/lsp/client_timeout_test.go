package lsp

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLSP_Client_CallTimesOut verifies that a bounded callTimeout unblocks a
// Call against a server that received the request but never replies — the
// csharp-ls-stuck-in-MSBuild failure mode. Without the bound this Call would
// block forever and stall the enrichment WaitGroup.
func TestLSP_Client_CallTimesOut(t *testing.T) {
	c, serverIn, _, cleanup := newPipedClient(t)
	defer cleanup()

	c.SetCallTimeout(50 * time.Millisecond)

	// Fake server: consume the request so the client's framed send
	// completes, then go silent — never write a response.
	go func() {
		_, _ = readFramed(serverIn)
	}()

	done := make(chan error, 1)
	go func() { done <- c.Call("test/never", nil, nil) }()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timeout")
		assert.Contains(t, err.Error(), "test/never")
	case <-time.After(2 * time.Second):
		t.Fatal("Call did not return after its call timeout — the timeout case never fired")
	}
}

// TestLSP_Client_CallHonorsTimeoutHappyPath verifies the timer case does not
// disturb the normal round-trip: a server that replies well within the bound
// still resolves successfully.
func TestLSP_Client_CallHonorsTimeoutHappyPath(t *testing.T) {
	c, serverIn, serverOut, cleanup := newPipedClient(t)
	defer cleanup()

	c.SetCallTimeout(5 * time.Second)

	go func() {
		body, ok := readFramed(serverIn)
		if !ok {
			return
		}
		var req jsonRPCRequest
		_ = json.Unmarshal(body, &req)
		writeFramed(t, serverOut, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  json.RawMessage(`"ok"`),
		})
	}()

	var result string
	require.NoError(t, c.Call("test/echo", nil, &result))
	assert.Equal(t, "ok", result)
}

// TestLSP_Client_ReadLoopDropsOnMalformedFrames verifies the read loop does
// not spin forever on a server that emits a run of Content-Length-less header
// blocks: past the bounded tolerance it drops the connection (closing done so
// pending Call()s unblock) instead of burning a core on `continue`.
func TestLSP_Client_ReadLoopDropsOnMalformedFrames(t *testing.T) {
	c, _, serverOut, cleanup := newPipedClient(t)
	defer cleanup()

	// Each blank line is one header block that terminates immediately with
	// no Content-Length — a malformed frame. Emit comfortably more than the
	// drop threshold in one write; bufio buffers them, so readResponses
	// processes them without the pipe write blocking past the drop point.
	go func() {
		_, _ = serverOut.Write([]byte(strings.Repeat("\r\n", 128)))
	}()

	select {
	case <-c.Done():
		// readResponses returned and closed done — the spin guard fired.
	case <-time.After(2 * time.Second):
		t.Fatal("read loop did not drop the connection on a flood of malformed frames")
	}
}

// A partial header or body leaves the stream out of sync even when the
// read side is still alive. No further frame may be admitted on it.
type failFrameWriter struct {
	failAt     int
	calls      int
	err        error
	firstFrame chan struct{}
}

func (w *failFrameWriter) Write(data []byte) (int, error) {
	w.calls++
	if w.calls == 2 && w.firstFrame != nil {
		close(w.firstFrame)
	}
	if w.calls == w.failAt {
		return len(data) / 2, w.err
	}
	return len(data), nil
}

func (*failFrameWriter) Close() error { return nil }

func TestClientIncompleteFrameClosesAdmission(t *testing.T) {
	broken := errors.New("write failed mid-frame")
	for _, tc := range []struct {
		name   string
		failAt int
		err    error
		want   error
	}{
		{"header error", 1, broken, broken},
		{"body error", 2, broken, broken},
		{"short header", 1, nil, io.ErrShortWrite},
		{"short body", 2, nil, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &failFrameWriter{failAt: tc.failAt, err: tc.err}
			c := &Client{stdin: w, done: make(chan struct{})}
			require.ErrorIs(t, c.Notify("test/first", nil), tc.want)
			select {
			case <-c.Done():
			default:
				t.Fatal("failed frame did not close the client admission")
			}
			require.Error(t, c.Notify("test/next", nil))
			require.Equal(t, tc.failAt, w.calls, "second frame must not touch the damaged stream")
		})
	}
}

func TestClientFailedFrameWakesPendingCall(t *testing.T) {
	broken := errors.New("body write failed")
	w := &failFrameWriter{failAt: 4, err: broken, firstFrame: make(chan struct{})}
	c := &Client{stdin: w, done: make(chan struct{})}
	defer c.markClosed()
	pending := make(chan error, 1)
	go func() { pending <- c.Call("test/wait", nil, nil) }()
	select {
	case <-w.firstFrame:
	case <-time.After(2 * time.Second):
		t.Fatal("first request did not send")
	}
	require.ErrorIs(t, c.Notify("test/failed", nil), broken)
	select {
	case err := <-pending:
		require.ErrorContains(t, err, "LSP server exited")
	case <-time.After(2 * time.Second):
		t.Fatal("pending call did not wake after a failed frame")
	}
}

func TestClientMarshalErrorKeepsAdmissionOpen(t *testing.T) {
	w := &failFrameWriter{}
	c := &Client{stdin: w, done: make(chan struct{})}
	require.Error(t, c.Notify("test/invalid", make(chan int)))
	require.Zero(t, w.calls)
	require.NoError(t, c.Notify("test/valid", nil))
	require.Equal(t, 2, w.calls)
}
