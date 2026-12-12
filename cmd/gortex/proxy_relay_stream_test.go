package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/testenv"
)

// A frame the daemon writes in the same socket write as the restore
// initialize response sits in the Client's read buffer once the response is
// read. The relay must read the rest of the stream through that buffer, or
// the frame is lost.
func TestRelayKeepsDaemonFrameBufferedBehindRestoreResponse(t *testing.T) {
	oldDial := dialDaemon
	t.Cleanup(func() { dialDaemon = oldDial })

	initialClient, initialDaemon := testDaemonPipe()
	recoveredClient, recoveredDaemon := testDaemonPipe()
	recoveredClient.Ack.DaemonInstance = "daemon-instance-b"
	var taken atomic.Bool
	dialDaemon = func(daemon.Handshake) (*daemon.Client, error) {
		if taken.Swap(true) {
			return nil, daemon.ErrDaemonUnavailable
		}
		return recoveredClient, nil
	}
	const marker = `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"gortex://test/behind-restore"}}`
	go serveTestRestoreWithTrailingFrame(recoveredDaemon, marker)

	ctx, cancel := context.WithCancel(context.Background())
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	hostOut := testFrameChannel(stdoutR)
	done := make(chan error, 1)
	go func() {
		done <- relayProxySession(ctx, testProxyHandshake(), initialClient, stdinR, stdoutW, io.Discard, nil, nil)
	}()
	t.Cleanup(func() {
		cancel()
		_ = stdinW.Close()
		waitTestRelayStopped(t, done)
		_ = stdoutW.Close()
		_ = initialDaemon.Close()
		_ = recoveredDaemon.Close()
	})

	initialize := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"stream-test","version":"1"}}}` + "\n")
	mustWriteTestFrame(t, stdinW, initialize)
	if got := mustReadTestFrame(t, initialDaemon); !bytes.Equal(got, initialize) {
		t.Fatalf("initialize was not forwarded: %s", got)
	}
	mustWriteTestFrame(t, initialDaemon, []byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`+"\n"))
	waitForTestFrame(t, hostOut, func(frame []byte) bool { return testFrameHasID(frame, "1") })

	if err := initialDaemon.Close(); err != nil {
		t.Fatal(err)
	}
	// A proxy that reconnects only on host traffic needs a request to start
	// the restore; one that reconnects in the background ignores the timing.
	mustWriteTestFrame(t, stdinW, []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read"}}`+"\n"))
	waitForTestFrame(t, hostOut, func(frame []byte) bool {
		return bytes.Contains(frame, []byte("gortex://test/behind-restore"))
	})
}

// The same loss on the first connection: a frame the daemon writes in the same
// socket write as the handshake ack is buffered in the Client by Dial.
func TestRelayKeepsDaemonFrameBufferedBehindHandshakeAck(t *testing.T) {
	oldDial := dialDaemon
	t.Cleanup(func() { dialDaemon = oldDial })
	dialDaemon = func(daemon.Handshake) (*daemon.Client, error) { return nil, daemon.ErrDaemonUnavailable }

	socket := filepath.Join(testenv.ShortTempDir(t), "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	const marker = `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"gortex://test/behind-ack"}}`
	accepted := make(chan net.Conn, 1)
	go func() {
		defer close(accepted)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		if _, err := bufio.NewReader(conn).ReadBytes('\n'); err != nil {
			_ = conn.Close()
			return
		}
		ack := `{"ok":true,"session_id":"` + testLogicalSessionID + `","daemon_instance":"` + testDaemonInstance + `"}`
		if _, err := conn.Write([]byte(ack + "\n" + marker + "\n")); err != nil {
			_ = conn.Close()
			return
		}
		accepted <- conn
	}()

	client, err := daemon.DialTo(socket, testProxyHandshake())
	if err != nil {
		t.Fatal(err)
	}
	serverConn, ok := <-accepted
	if !ok {
		_ = client.Close()
		t.Fatal("fake daemon did not complete the handshake")
	}
	t.Cleanup(func() {
		_ = serverConn.Close()
		_ = client.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	hostOut := testFrameChannel(stdoutR)
	done := make(chan error, 1)
	go func() {
		done <- relayProxySession(ctx, testProxyHandshake(), client, stdinR, stdoutW, io.Discard, nil, nil)
	}()
	t.Cleanup(func() {
		cancel()
		_ = stdinW.Close()
		waitTestRelayStopped(t, done)
		_ = stdoutW.Close()
	})

	waitForTestFrame(t, hostOut, func(frame []byte) bool {
		return bytes.Contains(frame, []byte("gortex://test/behind-ack"))
	})
}

// serveTestRestoreWithTrailingFrame plays a restarted daemon: it answers an
// initialize request and writes trailing in the same write, then answers every
// other request with an empty result until the connection closes.
func serveTestRestoreWithTrailingFrame(conn net.Conn, trailing string) {
	reader := bufio.NewReader(conn)
	for {
		frame, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(frame, &request) != nil || len(request.ID) == 0 {
			continue
		}
		reply := `{"jsonrpc":"2.0","id":` + string(request.ID) + `,"result":{"content":[]}}` + "\n"
		if request.Method == "initialize" {
			reply = `{"jsonrpc":"2.0","id":` + string(request.ID) + `,"result":{"protocolVersion":"2025-06-18"}}` + "\n" + trailing + "\n"
		}
		if _, err := conn.Write([]byte(reply)); err != nil {
			return
		}
	}
}

// testFrameChannel reads newline-delimited frames from r in the background so
// a relay writing to r never blocks on the test.
func testFrameChannel(r io.Reader) <-chan []byte {
	out := make(chan []byte, 256)
	go func() {
		defer close(out)
		reader := bufio.NewReader(r)
		for {
			frame, err := reader.ReadBytes('\n')
			if len(frame) > 0 && err == nil {
				out <- frame
			}
			if err != nil {
				return
			}
		}
	}()
	return out
}

// nextTestFrame returns the next frame from frames, failing after two seconds.
func nextTestFrame(t *testing.T, frames <-chan []byte) []byte {
	t.Helper()
	select {
	case frame, ok := <-frames:
		if !ok {
			t.Fatal("frame stream closed")
		}
		return frame
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a frame")
		return nil
	}
}

// waitForTestFrame skips frames until match accepts one, failing after two
// seconds. It returns the matching frame and the frames skipped before it.
func waitForTestFrame(t *testing.T, frames <-chan []byte, match func([]byte) bool) ([]byte, [][]byte) {
	t.Helper()
	var skipped [][]byte
	deadline := time.After(2 * time.Second)
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatalf("frame stream closed; frames seen: %q", skipped)
			}
			if match(frame) {
				return frame, skipped
			}
			skipped = append(skipped, frame)
		case <-deadline:
			t.Fatalf("timed out waiting for a frame; frames seen: %q", skipped)
			return nil, nil
		}
	}
}

// testFrameHasID reports whether frame's id is exactly the JSON text want.
func testFrameHasID(frame []byte, want string) bool {
	var envelope struct {
		ID json.RawMessage `json:"id"`
	}
	return json.Unmarshal(frame, &envelope) == nil && string(bytes.TrimSpace(envelope.ID)) == want
}

// waitTestRelayStopped joins a relay goroutine during cleanup. Its error is
// ignored: closing the test's pipes may race the cancellation.
func waitTestRelayStopped(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		_ = err
	case <-time.After(2 * time.Second):
		t.Error("relay did not stop after cancellation")
	}
}
