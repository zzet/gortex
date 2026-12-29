package lsp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// Diagnostics can race the writer's commit. They must target the pending
// refresh, while fix-all must still see the last completely sent document.
func TestEnsureFileOpen_RefreshDiagnosticsBeforeFrameCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "main.go")
		c, serverIn, _, cleanup := newPipedClient(t)
		defer cleanup()
		p := NewProvider("fake", nil, []string{"go"}, false, 0, zap.NewNop())
		p.client = c
		done := make(chan error, 1)
		open := func(text string) {
			t.Helper()
			require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
			go func() { done <- p.EnsureFileOpen(root, "main.go") }()
			synctest.Wait()
			require.Empty(t, done, "open returned before sending the document")
		}
		open("package old\n")
		_, ok := readFramed(serverIn)
		require.True(t, ok)
		require.NoError(t, <-done)

		open("package new\n")
		// Buffer the header without consuming it. The pipe now blocks the
		// body write until readFramed below, not a scheduler-dependent delay.
		_, err := serverIn.Peek(1)
		require.NoError(t, err)
		synctest.Wait()
		require.True(t, p.docMu.TryLock(), "docMu held across didChange I/O")
		sent := p.docVersions[path]
		p.docMu.Unlock()
		require.Equal(t, 1, sent)
		require.Equal(t, "package old\n", string(p.Source(root, "main.go")))

		p.fanoutDiagnostics(path, &sent, []Diagnostic{{Message: "stale"}})
		_, ok = p.LastDiagnostics(path)
		require.False(t, ok, "accepted diagnostics for the previous text")
		next := sent + 1
		fresh := []Diagnostic{{Message: "fresh"}}
		p.fanoutDiagnostics(path, &next, fresh)
		require.Equal(t, fresh, p.DiagnosticsSnapshot()[path])

		body, ok := readFramed(serverIn)
		require.True(t, ok)
		require.NoError(t, <-done)
		var frame struct {
			Method string
			Params DidChangeTextDocumentParams
		}
		require.NoError(t, json.Unmarshal(body, &frame))
		require.Equal(t, "textDocument/didChange", frame.Method)
		require.Equal(t, next, frame.Params.TextDocument.Version)
		require.Equal(t, []TextDocumentContentChangeEvent{{Text: "package new\n"}}, frame.Params.ContentChanges)
		p.docMu.RLock()
		sent = p.docVersions[path]
		p.docMu.RUnlock()
		require.Equal(t, next, sent)
		require.Equal(t, "package new\n", string(p.Source(root, "main.go")))
		require.Equal(t, fresh, p.DiagnosticsSnapshot()[path], "commit lost the early publish")
	})
}

func TestEnsureFileOpen_SimulationPinsOnlyItsOwnPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "main.go")
		other := filepath.Join(root, "other.go")
		p, cleanup := providerWithFakeServer(t, newFakeLSPServer(), []string{"go"})
		defer cleanup()
		for _, file := range []string{path, other} {
			require.NoError(t, os.WriteFile(file, []byte("package old\n"), 0o600))
			require.NoError(t, p.EnsureFileOpen(root, filepath.Base(file)))
		}
		restore, err := p.PushSimulatedContent(path, "package preview\n")
		require.NoError(t, err)
		defer restore()

		require.NoError(t, os.WriteFile(other, []byte("package new\n"), 0o600))
		done := make(chan error, 1)
		go func() { done <- p.EnsureFileOpen(root, "other.go") }()
		synctest.Wait()
		require.Len(t, done, 1, "preview blocked an unrelated disk refresh")
		require.NoError(t, <-done)
		require.Equal(t, "package new\n", string(p.Source(root, "other.go")))

		time.Sleep(documentIdleTimeout)
		synctest.Wait()
		require.Nil(t, p.Source(root, "other.go"))
		require.Equal(t, "package preview\n", string(p.Source(root, "main.go")))
		restore()
		require.Equal(t, "package old\n", string(p.Source(root, "main.go")))
	})
}

func TestEnsureFileOpen_ReconnectReleasesPreview(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package old\n"), 0o600))
	server, addr := newFakeLSPSocketServer(t, "tcp")
	p := passiveProvider(t, "tcp", addr, false)
	defer p.Close()
	require.NoError(t, p.EnsureClient(root))
	require.NoError(t, p.EnsureFileOpen(root, "main.go"))
	restore, err := p.PushSimulatedContent(path, "package preview\n")
	require.NoError(t, err)
	defer restore()
	require.NoError(t, os.WriteFile(path, []byte("package saved\n"), 0o600))
	opened := make(chan error, 1)
	go func() { opened <- p.EnsureFileOpen(root, "main.go") }()
	waitForJoinedDocumentFlight(t, p, path)

	old := p.Client()
	server.CloseConn()
	go server.acceptLoop()
	select {
	case <-old.Done():
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("client did not observe EOF")
	}
	require.NoError(t, p.EnsureClient(root))
	select {
	case err := <-opened:
		require.NoError(t, err)
	case <-time.After(codeActionWaitTimeout):
		t.Fatal("disk refresh still waiting for a preview on the dead client")
	}
	restore()
	require.Equal(t, "package saved\n", string(p.Source(root, "main.go")))
	require.Equal(t, 1, p.sentVersions()[path], "a late restore wrote to the replacement client")
}
