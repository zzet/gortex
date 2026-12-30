package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const codeActionWaitTimeout = 2 * time.Second

// TestProvider_GetCodeActions_RoundTrip confirms that a code-action
// request flows through the provider and the action list is parsed
// correctly when the server returns a CodeAction literal.
func TestProvider_GetCodeActions_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(src, []byte("package main\nvar x = 1\n"), 0o644))

	server := newFakeLSPServer()
	server.handle("textDocument/codeAction", func(params json.RawMessage) (any, *jsonRPCError) {
		return []CodeActionOrCommand{{
			Title: "Organize imports",
			Kind:  CodeActionKindSourceOrganizeImports,
			Edit: &WorkspaceEdit{
				DocumentChanges: []TextDocumentEdit{{
					TextDocument: VersionedTextDocumentIdentifier{URI: pathToURI(src), Version: 1},
					Edits: []TextEdit{{
						Range:   Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 0}},
						NewText: "// added\n",
					}},
				}},
			},
		}}, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()

	require.NoError(t, p.openDocument(dir, "main.go"))

	actions, err := p.GetCodeActions(CodeActionsRequest{
		AbsPath: src,
		Range:   Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 0}},
		Only:    []string{CodeActionKindSourceOrganizeImports},
	})
	require.NoError(t, err)
	require.Len(t, actions, 1)
	require.Equal(t, "Organize imports", actions[0].Title)
	require.NotNil(t, actions[0].Edit)
}

// TestProvider_GetCodeActions_DiagnosticsWireFormat confirms the
// context.diagnostics field goes on the wire as [] when no diagnostics
// are available (nil, as LastDiagnostics returns before the first
// publication), and is preserved verbatim when non-empty — along with
// only and triggerKind.
func TestProvider_GetCodeActions_DiagnosticsWireFormat(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(src, []byte("package main\nvar x = 1\n"), 0o644))

	captured := make(chan json.RawMessage, 2)
	server := newFakeLSPServer()
	server.handle("textDocument/codeAction", func(params json.RawMessage) (any, *jsonRPCError) {
		captured <- append(json.RawMessage(nil), params...)
		return []CodeActionOrCommand{}, nil
	})

	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()
	require.NoError(t, p.openDocument(dir, "main.go"))

	type contextWire struct {
		Context struct {
			Diagnostics json.RawMessage `json:"diagnostics"`
			Only        []string        `json:"only"`
			TriggerKind int             `json:"triggerKind"`
		} `json:"context"`
	}
	nextWire := func() contextWire {
		t.Helper()
		select {
		case raw := <-captured:
			var wire contextWire
			require.NoError(t, json.Unmarshal(raw, &wire))
			return wire
		case <-time.After(codeActionWaitTimeout):
			t.Fatal("server did not receive a codeAction request")
			return contextWire{}
		}
	}

	// Nil diagnostics (no publication yet): must serialize as [],
	// not null, preserving only and triggerKind.
	_, err := p.GetCodeActions(CodeActionsRequest{
		AbsPath: src,
		Range:   Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 0}},
		Only:    []string{CodeActionKindQuickFix},
	})
	require.NoError(t, err)
	wire := nextWire()
	require.Equal(t, "[]", string(wire.Context.Diagnostics))
	require.Equal(t, []string{CodeActionKindQuickFix}, wire.Context.Only)
	require.Equal(t, 1, wire.Context.TriggerKind)

	// Non-empty diagnostics: preserved as sent.
	want := Diagnostic{
		Severity: DiagSeverityError,
		Message:  "boom",
		Range:    Range{Start: Position{Line: 1, Character: 2}, End: Position{Line: 1, Character: 6}},
	}
	_, err = p.GetCodeActions(CodeActionsRequest{
		AbsPath:     src,
		Range:       Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 0}},
		Diagnostics: []Diagnostic{want},
		Only:        []string{CodeActionKindQuickFix},
	})
	require.NoError(t, err)
	wire = nextWire()
	require.NotEqual(t, "null", string(wire.Context.Diagnostics))
	require.NotEqual(t, "[]", string(wire.Context.Diagnostics))
	var got []Diagnostic
	require.NoError(t, json.Unmarshal(wire.Context.Diagnostics, &got))
	require.Len(t, got, 1)
	require.Equal(t, "boom", got[0].Message)
	require.Equal(t, DiagSeverityError, got[0].Severity)
	require.Equal(t, want.Range, got[0].Range)
	require.Equal(t, []string{CodeActionKindQuickFix}, wire.Context.Only)
	require.Equal(t, 1, wire.Context.TriggerKind)
}

// TestProvider_PublishDiagnostics_NotificationFanout confirms the
// publishDiagnostics notification handler updates LastDiagnostics and
// wakes a WaitForDiagnostics caller.
func TestProvider_PublishDiagnostics_NotificationFanout(t *testing.T) {
	dir := t.TempDir()
	abs := filepath.Join(dir, "x.go")
	c, serverIn, serverOut, cleanup := newPipedClient(t)
	defer cleanup()

	go func() {
		// Drain so the client write doesn't block; we don't need to
		// reply to anything.
		for {
			if _, ok := readFramed(serverIn); !ok {
				return
			}
		}
	}()

	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = c
	// Wire the diagnostic handler manually since ensureClient never ran.
	p.client.OnNotification("textDocument/publishDiagnostics",
		func(_ string, params json.RawMessage) {
			var pd PublishDiagnosticsParams
			if err := json.Unmarshal(params, &pd); err != nil {
				return
			}
			absParsed := uriToAbsPath(pd.URI)
			if absParsed == "" {
				return
			}
			p.fanoutDiagnostics(c, absParsed, pd.Version, pd.Diagnostics)
		})

	// Push a notification framed like an LSP message — the client
	// should route it to the registered handler.
	pd := PublishDiagnosticsParams{
		URI: pathToURI(abs),
		Diagnostics: []Diagnostic{{
			Severity: DiagSeverityError,
			Message:  "boom",
			Range:    Range{Start: Position{Line: 1}, End: Position{Line: 1, Character: 5}},
		}},
	}
	body := map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/publishDiagnostics",
		"params":  pd,
	}
	data, err := json.Marshal(body)
	require.NoError(t, err)
	header := []byte(fmt.Sprintf("Content-Length: %d\r\n\r\n", len(data)))
	_, _ = serverOut.Write(header)
	_, _ = serverOut.Write(data)

	got := p.WaitForDiagnostics(t.Context(), abs, codeActionWaitTimeout)
	require.Len(t, got, 1)
	require.Equal(t, "boom", got[0].Message)
	cached, ok := p.LastDiagnostics(abs)
	require.True(t, ok)
	require.Equal(t, "boom", cached[0].Message)
}

// A diagnostics wait ends when its request is cancelled or its provider
// closes, not only at the caller-chosen timeout: the caller usually holds a
// router pin for as long as it waits.
func TestWaitForDiagnosticsEndsOnCancelAndClose(t *testing.T) {
	for _, end := range []string{"cancel", "close"} {
		t.Run(end, func(t *testing.T) {
			p := NewProvider("noop-cmd", nil, []string{"go"}, false, 1, zap.NewNop())
			ctx, cancel := context.WithCancel(t.Context())
			if end == "cancel" {
				cancel()
			} else {
				defer cancel()
				require.NoError(t, p.Close())
			}
			// The timeout is far beyond the test's own deadline, so only
			// the cancellation or the close can end this wait.
			require.Nil(t, p.WaitForDiagnostics(ctx, "/nowhere.go", 24*time.Hour))
			p.docMu.RLock()
			defer p.docMu.RUnlock()
			require.Empty(t, p.diagWaiters["/nowhere.go"], "an ended wait left its waiter registered")
		})
	}
}

// The server has accepted the header but not the didChange body. A fix-all
// observing the new version in this interval could associate a code action
// with text the server has never received.
func TestChangeDocumentPublishesVersionAfterFrame(t *testing.T) {
	c, serverIn, serverOut, cleanup := newPipedClient(t)
	defer cleanup()
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = c
	path := filepath.Join(t.TempDir(), "x.go")
	p.docVersions[path] = 2
	p.openDocs[path] = true
	p.sourceCache = map[string][]byte{path: []byte("simulated")}
	changed := make(chan error, 1)
	go func() { changed <- p.changeDocument(path, "saved") }()

	header, err := serverIn.ReadString('\n')
	require.NoError(t, err)
	var length int
	_, err = fmt.Sscanf(header, "Content-Length: %d", &length)
	require.NoError(t, err)
	blank, err := serverIn.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "\r\n", blank)

	// A diagnostics notification must also be able to take docMu while
	// the outgoing body is blocked. Holding docMu across transport I/O
	// would deadlock a server that writes diagnostics before reading it.
	diagnosed := make(chan struct{})
	c.OnNotification("textDocument/publishDiagnostics", func(_ string, _ json.RawMessage) {
		p.docMu.Lock()
		p.lastDiag[path] = []Diagnostic{{Message: "previous text"}}
		p.docMu.Unlock()
		close(diagnosed)
	})
	writeFramed(t, serverOut, map[string]any{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": map[string]any{}})
	select {
	case <-diagnosed:
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("diagnostic handler blocked while didChange was in flight")
	}
	p.docMu.RLock()
	beforeVersion := p.docVersions[path]
	beforeText := string(p.sourceCache[path])
	p.docMu.RUnlock()

	body := make([]byte, length)
	_, err = io.ReadFull(serverIn, body)
	require.NoError(t, err)
	var frame struct {
		Method string
		Params DidChangeTextDocumentParams
	}
	require.NoError(t, json.Unmarshal(body, &frame))
	require.Equal(t, "textDocument/didChange", frame.Method)
	require.Equal(t, 3, frame.Params.TextDocument.Version)
	require.Equal(t, "saved", frame.Params.ContentChanges[0].Text)
	require.NoError(t, <-changed)
	require.Equal(t, 2, beforeVersion, "version advertised before the change was sent")
	require.Equal(t, "simulated", beforeText)
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.Equal(t, 3, p.docVersions[path])
	require.Equal(t, "saved", string(p.sourceCache[path]))
}

func TestChangeDocumentDoesNotPublishFailedNotification(t *testing.T) {
	for _, disconnected := range []bool{true, false} {
		t.Run(fmt.Sprintf("disconnected=%v", disconnected), func(t *testing.T) {
			p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
			if !disconnected {
				c, _, _, cleanup := newPipedClient(t)
				t.Cleanup(cleanup)
				p.client = c
				require.NoError(t, c.stdin.Close())
			}
			path := filepath.Join(t.TempDir(), "x.go")
			p.docVersions[path] = 2
			p.sourceCache = map[string][]byte{path: []byte("simulated")}
			require.Error(t, p.changeDocument(path, "saved"))
			require.Equal(t, 2, p.docVersions[path])
			require.Equal(t, "simulated", string(p.sourceCache[path]))
		})
	}
}

// Competing full-text changes must allocate their versions in the order
// the client sends them, and the cached text must match the last frame.
func TestConcurrentDocumentChangesFollowWireOrder(t *testing.T) {
	c, serverIn, _, cleanup := newPipedClient(t)
	defer cleanup()
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = c
	path := filepath.Join(t.TempDir(), "x.go")
	p.docVersions[path] = 1
	const count = 12
	changed := make(chan error, count)
	for i := range count {
		go func() { changed <- p.changeDocument(path, fmt.Sprintf("text %d", i)) }()
	}

	var last string
	seen := make(map[string]bool)
	for i := range count {
		body, ok := readFramed(serverIn)
		require.True(t, ok)
		var frame struct {
			Method string
			Params DidChangeTextDocumentParams
		}
		require.NoError(t, json.Unmarshal(body, &frame))
		require.Equal(t, "textDocument/didChange", frame.Method)
		require.Equal(t, i+2, frame.Params.TextDocument.Version)
		last = frame.Params.ContentChanges[0].Text
		seen[last] = true
	}
	for range count {
		require.NoError(t, <-changed)
	}
	require.Len(t, seen, count)
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.Equal(t, count+1, p.docVersions[path])
	require.Equal(t, last, string(p.sourceCache[path]))
}

// A replacement client may reuse the same numeric version. An old writer
// must not commit its sent text into the replacement's bookkeeping.
func TestChangeDocumentDoesNotPublishToReplacementClient(t *testing.T) {
	c, serverIn, _, cleanup := newPipedClient(t)
	defer cleanup()
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = c
	path := filepath.Join(t.TempDir(), "x.go")
	p.docVersions[path] = 2
	p.sourceCache = map[string][]byte{path: []byte("previous")}
	changed := make(chan error, 1)
	go func() { changed <- p.changeDocument(path, "old transport") }()

	header, err := serverIn.ReadString('\n')
	require.NoError(t, err)
	var length int
	_, err = fmt.Sscanf(header, "Content-Length: %d", &length)
	require.NoError(t, err)
	_, err = serverIn.ReadString('\n')
	require.NoError(t, err)

	replacement, _, _, closeReplacement := newPipedClient(t)
	defer closeReplacement()
	p.lifetimeMu.Lock()
	p.docMu.Lock()
	p.client = replacement
	p.docVersions[path] = 2
	p.sourceCache[path] = []byte("replacement")
	p.docMu.Unlock()
	p.lifetimeMu.Unlock()

	body := make([]byte, length)
	_, err = io.ReadFull(serverIn, body)
	require.NoError(t, err)
	require.ErrorIs(t, <-changed, errDocumentChangedWhileSending)
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.Equal(t, 2, p.docVersions[path])
	require.Equal(t, "replacement", string(p.sourceCache[path]))
}

// The first change queued behind didOpen must use the next version, and
// no sent text may escape before the opening frame is complete.
func TestOpenDocumentPublishesBeforeNextChange(t *testing.T) {
	c, serverIn, _, cleanup := newPipedClient(t)
	defer cleanup()
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = c
	root := t.TempDir()
	path := filepath.Join(root, "x.go")
	require.NoError(t, os.WriteFile(path, []byte("disk text"), 0o600))
	opened := make(chan error, 1)
	go func() { opened <- p.openDocument(root, "x.go") }()
	header, err := serverIn.ReadString('\n')
	require.NoError(t, err)
	var length int
	_, err = fmt.Sscanf(header, "Content-Length: %d", &length)
	require.NoError(t, err)
	_, err = serverIn.ReadString('\n')
	require.NoError(t, err)
	p.docMu.RLock()
	beforeVersion := p.docVersions[path]
	_, beforeText := p.sourceCache[path]
	p.docMu.RUnlock()

	changed := make(chan error, 1)
	go func() { changed <- p.changeDocument(path, "simulated") }()
	body := make([]byte, length)
	_, err = io.ReadFull(serverIn, body)
	require.NoError(t, err)
	var openFrame struct {
		Method string
		Params DidOpenTextDocumentParams
	}
	require.NoError(t, json.Unmarshal(body, &openFrame))
	require.Equal(t, "textDocument/didOpen", openFrame.Method)
	require.Equal(t, 1, openFrame.Params.TextDocument.Version)
	require.Equal(t, "disk text", openFrame.Params.TextDocument.Text)
	body, ok := readFramed(serverIn)
	require.True(t, ok)
	var changeFrame struct {
		Method string
		Params DidChangeTextDocumentParams
	}
	require.NoError(t, json.Unmarshal(body, &changeFrame))
	require.Equal(t, "textDocument/didChange", changeFrame.Method)
	require.NoError(t, <-opened)
	require.NoError(t, <-changed)
	require.Equal(t, 0, beforeVersion)
	require.False(t, beforeText, "didOpen text advertised before writing the frame")
	require.Equal(t, 2, changeFrame.Params.TextDocument.Version)
	require.Equal(t, "simulated", changeFrame.Params.ContentChanges[0].Text)
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.Equal(t, 2, p.docVersions[path])
	require.Equal(t, "simulated", string(p.sourceCache[path]))
}

// An optimistic open claim is not an open document. A change that reaches
// the writer before didOpen must not emit version 1 on the wire.
func TestChangeDocumentRejectsUnsentOpenClaim(t *testing.T) {
	c, _, _, cleanup := newPipedClient(t)
	defer cleanup()
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = c
	path := filepath.Join(t.TempDir(), "x.go")
	p.openDocs[path] = true
	changed := make(chan error, 1)
	go func() { changed <- p.changeDocument(path, "simulated") }()
	select {
	case err := <-changed:
		require.ErrorContains(t, err, "document not open")
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("change tried to send before didOpen")
	}
	require.Zero(t, p.docVersions[path])
	require.Nil(t, p.sourceCache[path])
}

// Wait for a caller to actually join the blocked flight, rather than
// guessing when it was scheduled.
func waitForJoinedDocumentFlight(t *testing.T, p *Provider, path string) {
	t.Helper()
	require.Eventually(t, func() bool {
		p.docMu.RLock()
		defer p.docMu.RUnlock()
		flight := p.docFlights[path]
		return flight != nil && flight.joined > 0
	}, codeActionWaitTimeout, time.Millisecond, "caller did not join the document flight")
}

// A second caller must not observe success until the first didOpen has
// actually reached the wire; otherwise its ensuing edit can be lost.
func TestEnsureFileOpenWaitsForInFlightOpen(t *testing.T) {
	c, serverIn, _, cleanup := newPipedClient(t)
	defer cleanup()
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = c
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "x.go"), []byte("disk text"), 0o600))
	first := make(chan error, 1)
	go func() { first <- p.EnsureFileOpen(root, "x.go") }()
	header, err := serverIn.ReadString('\n')
	require.NoError(t, err)
	var length int
	_, err = fmt.Sscanf(header, "Content-Length: %d", &length)
	require.NoError(t, err)
	_, err = serverIn.ReadString('\n')
	require.NoError(t, err)
	second := make(chan error, 1)
	go func() { second <- p.EnsureFileOpen(root, "x.go") }()
	waitForJoinedDocumentFlight(t, p, filepath.Join(root, "x.go"))
	select {
	case err := <-second:
		t.Fatalf("second open returned before first frame finished: %v", err)
	default:
	}
	body := make([]byte, length)
	_, err = io.ReadFull(serverIn, body)
	require.NoError(t, err)
	for _, result := range []chan error{first, second} {
		select {
		case err := <-result:
			require.NoError(t, err)
		case <-time.After(codeActionWaitTimeout):
			t.Fatal("in-flight open did not finish")
		}
	}
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.Equal(t, 1, p.docVersions[filepath.Join(root, "x.go")])
}

// Reconnect may replace the published client after didOpen has written its
// header. The old frame must not update the new client's state; the caller
// retries exactly once against the newly published client.
func TestOpenDocumentRetriesAfterClientReplacement(t *testing.T) {
	old, oldIn, _, cleanup := newPipedClient(t)
	defer cleanup()
	replacement, newIn, _, cleanupReplacement := newPipedClient(t)
	defer cleanupReplacement()
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = old
	root := t.TempDir()
	path := filepath.Join(root, "x.go")
	require.NoError(t, os.WriteFile(path, []byte("disk text"), 0o600))
	result := make(chan error, 1)
	go func() { result <- p.EnsureFileOpen(root, "x.go") }()
	header, err := oldIn.ReadString('\n')
	require.NoError(t, err)
	var length int
	_, err = fmt.Sscanf(header, "Content-Length: %d", &length)
	require.NoError(t, err)
	_, err = oldIn.ReadString('\n')
	require.NoError(t, err)
	p.lifetimeMu.Lock()
	p.docMu.Lock()
	p.client = replacement
	p.docVersions = map[string]int{}
	p.openDocs = map[string]bool{}
	p.docFlights = nil
	p.sourceCache = nil
	p.docMu.Unlock()
	p.lifetimeMu.Unlock()
	body := make([]byte, length)
	_, err = io.ReadFull(oldIn, body)
	require.NoError(t, err)
	frame, ok := readFramed(newIn)
	require.True(t, ok)
	var opened struct {
		Method string
		Params DidOpenTextDocumentParams
	}
	require.NoError(t, json.Unmarshal(frame, &opened))
	require.Equal(t, "textDocument/didOpen", opened.Method)
	require.Equal(t, 1, opened.Params.TextDocument.Version)
	require.Equal(t, "disk text", opened.Params.TextDocument.Text)
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("replacement open did not finish")
	}
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.Equal(t, 1, p.docVersions[path])
	require.Empty(t, p.docFlights)
	require.Equal(t, "disk text", string(p.sourceCache[path]))
}

func TestDocumentFlightReplacementReleasesWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "x.go"
		var p Provider
		start := func(client *Client) *documentFlight {
			p.docMu.Lock()
			defer p.docMu.Unlock()
			return p.startDocumentFlightLocked(path, client, documentOpen)
		}
		old := start(&Client{})
		waited := make(chan error, 1)
		go func() { waited <- waitDocumentFlight(t.Context(), old) }()
		synctest.Wait()

		next := start(&Client{})
		require.ErrorIs(t, receiveWithin(t, waited), errDocumentChangedWhileSending)
		p.finishDocumentFlight(path, old, io.ErrClosedPipe)
		select {
		case <-next.done:
			t.Fatal("late completion released the replacement flight")
		default:
		}
		p.finishDocumentFlight(path, next, nil)
		receiveWithin(t, next.done)
		require.NoError(t, next.err)
	})
}

func TestResetForReconnectClearsDocumentsBeforeShutdown(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "x.go")
	require.NoError(t, os.WriteFile(path, []byte("disk text"), 0o600))
	p, cleanup := providerWithFakeServer(t, newFakeLSPServer(), []string{"go"})
	defer cleanup()
	defer p.clearDocuments()
	require.NoError(t, p.openDocument(root, "x.go"))
	restore, err := p.PushSimulatedContent(path, "preview")
	require.NoError(t, err)
	defer restore()
	p.docMu.RLock()
	preview := p.docFlights[path]
	p.docMu.RUnlock()

	// Shutdown signals Done before joining the old transport's writer.
	old := p.Client()
	old.writeMu.Lock()
	release := sync.OnceFunc(old.writeMu.Unlock)
	defer release()
	reset := make(chan struct{})
	go func() { p.resetForReconnect(); close(reset) }()
	receiveWithin(t, old.Done())
	select {
	case <-preview.done:
		require.ErrorIs(t, preview.err, errDocumentChangedWhileSending)
	default:
		t.Fatal("preview waiters still blocked during shutdown")
	}

	replacement, in, out, closeReplacement := newPipedClient(t)
	defer closeReplacement()
	server := newFakeLSPServer()
	go server.run(in, out)
	require.NoError(t, p.publishInitializedClient(replacement))
	require.NoError(t, p.openDocument(root, "x.go"))
	require.NoError(t, callMethod(t, p, "textDocument/hover")) // flush notifications
	require.Equal(t, []string{"textDocument/didOpen"}, server.notifications())

	// The old reader is still alive. Even a matching version belongs to
	// the retired session and must not replace the new diagnostics.
	version := 1
	fresh := []Diagnostic{{Message: "current"}}
	p.fanoutDiagnostics(replacement, path, &version, fresh)
	p.fanoutDiagnostics(old, path, &version, []Diagnostic{{Message: "retired"}})
	require.Equal(t, fresh, p.DiagnosticsSnapshot()[path])

	release()
	receiveWithin(t, reset)
	require.Equal(t, 1, p.sentVersions()[path])
	require.Equal(t, "disk text", string(p.Source(root, "x.go")))
}

// A close waits for an admitted open, and a new open cannot overtake the
// close frame. The server sees didOpen/didClose/didOpen in that order.
func TestOpenCloseOpenWireOrder(t *testing.T) {
	c, serverIn, _, cleanup := newPipedClient(t)
	defer cleanup()
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = c
	root := t.TempDir()
	path := filepath.Join(root, "x.go")
	require.NoError(t, os.WriteFile(path, []byte("disk text"), 0o600))
	readHeader := func() int {
		header, err := serverIn.ReadString('\n')
		require.NoError(t, err)
		var n int
		_, err = fmt.Sscanf(header, "Content-Length: %d", &n)
		require.NoError(t, err)
		_, err = serverIn.ReadString('\n')
		require.NoError(t, err)
		return n
	}
	readMethod := func(n int) string {
		body := make([]byte, n)
		_, err := io.ReadFull(serverIn, body)
		require.NoError(t, err)
		var frame jsonRPCNotification
		require.NoError(t, json.Unmarshal(body, &frame))
		return frame.Method
	}
	wait := func(ch chan error) {
		t.Helper()
		select {
		case err := <-ch:
			require.NoError(t, err)
		case <-time.After(codeActionWaitTimeout):
			t.Fatal("document flight did not finish")
		}
	}
	first := make(chan error, 1)
	go func() { first <- p.EnsureFileOpen(root, "x.go") }()
	n := readHeader()
	closed := make(chan error, 1)
	go func() { closed <- p.closeDocument(path) }()
	waitForJoinedDocumentFlight(t, p, path)
	select {
	case err := <-closed:
		t.Fatalf("close finished before didOpen: %v", err)
	default:
	}
	require.Equal(t, "textDocument/didOpen", readMethod(n))
	wait(first)
	n = readHeader()
	reopened := make(chan error, 1)
	go func() { reopened <- p.EnsureFileOpen(root, "x.go") }()
	waitForJoinedDocumentFlight(t, p, path)
	select {
	case err := <-reopened:
		t.Fatalf("open finished before didClose: %v", err)
	default:
	}
	require.Equal(t, "textDocument/didClose", readMethod(n))
	wait(closed)
	require.Equal(t, "textDocument/didOpen", readMethod(readHeader()))
	wait(reopened)
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.Equal(t, 1, p.docVersions[path])
	require.Empty(t, p.docFlights)
}

func TestDeadClientCannotSatisfyCachedOpen(t *testing.T) {
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	c := &Client{done: make(chan struct{})}
	c.markClosed()
	p.client = c
	path := filepath.Join(t.TempDir(), "x.go")
	p.openDocs[path] = true
	p.docVersions[path] = 1
	require.ErrorIs(t, p.openDocumentOnce(path, true), errDocumentChangedWhileSending)
}

// The on-demand MCP calls pass the file's containing directory, not the
// workspace root. A restart after a dead connection must retain the latter.
func TestEnsureFileOpenRestartsAtBoundWorkspace(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	path := filepath.Join(sub, "x.go")
	require.NoError(t, os.WriteFile(path, []byte("package x"), 0o600))

	server, addr := newFakeLSPSocketServer(t, "tcp")
	initialized := make(chan InitializeParams, 1)
	server.mu.Lock()
	server.handler = func(method string, params json.RawMessage) (any, bool) {
		if method == "initialize" {
			var init InitializeParams
			if err := json.Unmarshal(params, &init); err != nil {
				return nil, false
			}
			initialized <- init
		}
		return server.defaultHandler(method, params)
	}
	server.mu.Unlock()
	p := passiveProvider(t, "tcp", addr, false)
	defer func() { require.NoError(t, p.Close()) }()
	p.setBoundRoot(root)
	dead := &Client{done: make(chan struct{})}
	dead.markClosed()
	p.client = dead
	p.openDocs[path] = true
	p.docVersions[path] = 1

	require.NoError(t, p.EnsureFileOpen(sub, "x.go"))
	select {
	case init := <-initialized:
		require.Equal(t, pathToURI(root), init.RootURI)
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("replacement server did not initialize")
	}
	require.Equal(t, root, *p.boundRoot.Load())
	require.NotSame(t, dead, p.Client())
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.Equal(t, 1, p.docVersions[path])
}

// The first owner's actual I/O error is shared with its concurrent waiter;
// a failed open must not be mistaken for a successful or retryable claim.
type blockedOpenWriter struct {
	entered chan struct{}
	release chan struct{}
	err     error
	writes  int
}

func (w *blockedOpenWriter) Write(data []byte) (int, error) {
	w.writes++
	if w.writes == 2 {
		close(w.entered)
		<-w.release
		return len(data) / 2, w.err
	}
	return len(data), nil
}
func (*blockedOpenWriter) Close() error { return nil }

// A write interrupted by a connection replacement is safe to retry on the
// new stream; a write error on the current client still reaches its callers.
func TestOpenDocumentRetriesWriteFailureAfterReplacement(t *testing.T) {
	w := &blockedOpenWriter{entered: make(chan struct{}), release: make(chan struct{}), err: fmt.Errorf("old stream closed")}
	old := &Client{stdin: w, done: make(chan struct{})}
	replacement, newIn, _, cleanup := newPipedClient(t)
	defer cleanup()
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = old
	root := t.TempDir()
	path := filepath.Join(root, "x.go")
	require.NoError(t, os.WriteFile(path, []byte("disk text"), 0o600))
	result := make(chan error, 1)
	go func() { result <- p.EnsureFileOpen(root, "x.go") }()
	defer func() {
		select {
		case <-w.release:
		default:
			close(w.release)
		}
	}()
	select {
	case <-w.entered:
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("old write did not start")
	}
	p.lifetimeMu.Lock()
	p.docMu.Lock()
	p.client = replacement
	p.docVersions = map[string]int{}
	p.openDocs = map[string]bool{}
	p.docFlights = nil
	p.sourceCache = nil
	p.docMu.Unlock()
	p.lifetimeMu.Unlock()
	close(w.release)
	// Read the retry concurrently so a missing retry produces a bounded
	// assertion failure rather than waiting on the replacement pipe forever.
	frames := make(chan []byte, 1)
	go func() {
		frame, _ := readFramed(newIn)
		frames <- frame
	}()
	select {
	case err := <-result:
		require.NoError(t, err)
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("replacement open did not finish")
	}
	select {
	case frame := <-frames:
		var notification struct {
			Method string
			Params DidOpenTextDocumentParams
		}
		require.NoError(t, json.Unmarshal(frame, &notification))
		require.Equal(t, "textDocument/didOpen", notification.Method)
		require.Equal(t, pathToURI(path), notification.Params.TextDocument.URI)
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("replacement did not receive didOpen")
	}
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.Equal(t, 1, p.docVersions[path])
	require.Empty(t, p.docFlights)
}

func TestConcurrentEnsureFileOpenSharesWriteFailure(t *testing.T) {
	broken := fmt.Errorf("failed didOpen body")
	w := &blockedOpenWriter{entered: make(chan struct{}), release: make(chan struct{}), err: broken}
	c := &Client{stdin: w, done: make(chan struct{})}
	p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
	p.client = c
	root := t.TempDir()
	path := filepath.Join(root, "x.go")
	require.NoError(t, os.WriteFile(path, []byte("disk text"), 0o600))
	first := make(chan error, 1)
	go func() { first <- p.EnsureFileOpen(root, "x.go") }()
	defer func() {
		select {
		case <-w.release:
		default:
			close(w.release)
		}
	}()
	select {
	case <-w.entered:
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("didOpen body did not start")
	}
	second := make(chan error, 1)
	go func() { second <- p.EnsureFileOpen(root, "x.go") }()
	waitForJoinedDocumentFlight(t, p, path)
	select {
	case err := <-second:
		t.Fatalf("open waiter returned prematurely: %v", err)
	default:
	}
	close(w.release)
	for _, result := range []chan error{first, second} {
		select {
		case err := <-result:
			require.ErrorIs(t, err, broken)
		case <-time.After(codeActionWaitTimeout):
			t.Fatal("failed open did not wake waiter")
		}
	}
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	require.False(t, p.openDocs[path])
	require.Zero(t, p.docVersions[path])
	require.Empty(t, p.docFlights)
	require.Equal(t, 2, w.writes)
}
