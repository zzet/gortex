package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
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
			p.docMu.Lock()
			p.lastDiag[absParsed] = pd.Diagnostics
			p.docMu.Unlock()
			p.fanoutDiagnostics(absParsed, pd.Diagnostics)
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
			p.diagWaitersMu.Lock()
			defer p.diagWaitersMu.Unlock()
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
