package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

func readTestProxyEvents(t *testing.T, path string) []proxyEvent {
	t.Helper()
	var events []proxyEvent
	for _, name := range []string{path + ".1", path} {
		body, err := os.ReadFile(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(bytes.NewReader(body))
		for scanner.Scan() {
			var event proxyEvent
			if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
				t.Fatalf("event log line %q: %v", scanner.Text(), err)
			}
			events = append(events, event)
		}
	}
	return events
}

// The event log never grows past its cap: a write that would cross it moves
// the file to .1, replacing an older .1, so at most two files ever exist.
func TestProxyEventsRotateAtOneMiB(t *testing.T) {
	path := filepath.Join(t.TempDir(), proxyEventLogName)
	if got := newProxyEventLog(path).maxBytes; got != 1<<20 {
		t.Fatalf("default cap = %d bytes, want 1 MiB", got)
	}
	const limit = 600
	log := &proxyEventLog{path: path, maxBytes: limit}
	event := proxyEvent{At: time.Unix(0, 0).UTC(), Event: proxyEventDisconnect, Cause: "eof", PID: 1}
	for i := range 40 {
		event.Generation = uint64(i)
		log.record(event)
		files, err := filepath.Glob(path + "*")
		if err != nil {
			t.Fatal(err)
		}
		if len(files) > proxyEventLogFiles {
			t.Fatalf("after %d writes the log spans %v", i+1, files)
		}
		if info, err := os.Stat(path); err != nil || info.Size() > limit {
			t.Fatalf("after %d writes the log is %v bytes (%v), want at most %d", i+1, info.Size(), err, limit)
		}
	}
	older, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("no rotated file: %v", err)
	}
	if bytes.Contains(older, []byte(`"generation":0,`)) || bytes.Contains(older, []byte(`"generation":0}`)) {
		t.Fatalf("the oldest rotated file was not replaced:\n%s", older)
	}
	last, _ := readProxyEvents(path)
	if last == nil || last.Generation != 39 {
		t.Fatalf("newest event = %+v, want generation 39", last)
	}
}

// A session that loses its daemon, then meets an incompatible one that it
// re-checks several times, then ends with stdin: one disconnect, one
// mismatch and one exit are recorded, with fixed causes. Nothing from the
// requests, the results, the error texts or the environment reaches the log.
func TestProxyRecordsEpisodesOnceWithoutArgumentsOrContents(t *testing.T) {
	const marker = "LEAKMARKER7"
	t.Setenv("GORTEX_TEST_EVENT_SECRET", marker)
	path := filepath.Join(t.TempDir(), proxyEventLogName)
	initial, daemonA := newTestProxyDaemon(t, "daemon-a")
	mismatch := &daemon.ProtocolMismatchError{
		DaemonVersion:       "v99.0.0",
		DaemonProtocol:      daemon.ProtocolVersion + 1,
		DaemonProtocolKnown: true,
		ClientProtocol:      daemon.ProtocolVersion,
		Message:             "protocol mismatch at /home/" + marker + "/gortex.sock",
	}
	var dials atomic.Int32
	dial := func(daemon.Handshake) (*daemon.Client, error) {
		if dials.Add(1) == 1 {
			return nil, fmt.Errorf("dial /tmp/%s/gortex.sock: %w", marker, daemon.ErrDaemonUnavailable)
		}
		return nil, mismatch
	}
	relay := startTestRelayWith(t, initial, dial, testProxyTimings(), func(cfg *proxyRelayConfig) {
		cfg.events = newProxyEventLog(path)
	})

	relay.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"event-test","version":"1.2"},"capabilities":{}}}`)
	daemonA.reply(t, daemonA.next(t), `{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"`+marker+`"}}`)
	requireTestResult(t, relay.next(t), "1")
	relay.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"edit","arguments":{"path":"/repo/`+marker+`/a.go","content":"`+marker+`"}}}`)
	daemonA.reply(t, daemonA.next(t), `{"content":[{"type":"text","text":"wrote `+marker+`"}]}`)
	requireTestResult(t, relay.next(t), "2")

	daemonA.stop()
	waitForLockedBuffer(t, relay.stderr, "is incompatible with this binary")
	waitForTestCount(t, &dials, 4)
	if err := relay.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	var events []proxyEvent
	for {
		events = readTestProxyEvents(t, path)
		if len(events) > 0 && events[len(events)-1].Event == proxyEventExit {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no exit event recorded; events %+v", events)
		}
		time.Sleep(5 * time.Millisecond)
	}

	counts := map[string]int{}
	for _, event := range events {
		counts[event.Event]++
		if event.PID != testProxyHandshake().PID || event.ClientName != "event-test" || event.ClientVersion != "1.2" {
			t.Errorf("event %+v does not carry the session's pid and client", event)
		}
	}
	if counts[proxyEventDisconnect] != 1 || counts[proxyEventMismatch] != 1 || counts[proxyEventExit] != 1 || len(events) != 3 {
		t.Fatalf("events = %+v, want one disconnect, one mismatch and one exit", events)
	}
	if events[0].Cause != "eof" || events[0].DaemonInstance != "daemon-a" {
		t.Errorf("disconnect = %+v, want cause eof from daemon-a", events[0])
	}
	if events[1].Cause != "version_mismatch" || events[1].DaemonVersion != "v99.0.0" {
		t.Errorf("mismatch = %+v, want version_mismatch from v99.0.0", events[1])
	}
	if events[2].Cause != "stdin_eof" {
		t.Errorf("exit = %+v, want cause stdin_eof", events[2])
	}
	for _, name := range []string{path, path + ".1"} {
		body, err := os.ReadFile(name)
		if err == nil && bytes.Contains(body, []byte(marker)) {
			t.Fatalf("%s records request, result, error or environment text:\n%s", name, body)
		}
	}
}
