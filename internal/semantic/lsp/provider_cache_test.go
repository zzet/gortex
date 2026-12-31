package lsp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// discardWriteCloser is a no-op transport write-end so closeDocument's
// didClose notification can be "sent" without a live LSP server.
type discardWriteCloser struct{}

func (discardWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (discardWriteCloser) Close() error                { return nil }

func TestEnsureFileOpen_RefreshesDiagnosticsAfterDiskEdit(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package old\n"), 0o600))
	server, addr := newFakeLSPSocketServer(t, "tcp")
	p := passiveProvider(t, "tcp", addr, false)
	defer p.Close()
	require.NoError(t, p.EnsureClient(root))
	require.NoError(t, p.EnsureFileOpen(root, "main.go"))

	changes := make(chan json.RawMessage, 2)
	server.mu.Lock()
	conn := server.conn
	server.onNotification = func(method string, params json.RawMessage) {
		if method == "textDocument/didChange" {
			changes <- params
		}
	}
	server.mu.Unlock()
	publish := func(version int, message string) {
		t.Helper()
		writeFramed(t, conn, jsonRPCNotification{
			JSONRPC: "2.0", Method: "textDocument/publishDiagnostics",
			Params: PublishDiagnosticsParams{
				URI: pathToURI(path), Version: &version, Diagnostics: []Diagnostic{{Message: message}},
			},
		})
		// The response follows the publish on the same stream.
		require.NoError(t, callMethod(t, p, "textDocument/codeAction"))
	}
	publish(1, "old")
	require.NoError(t, p.EnsureFileOpen(root, "main.go"))
	before, ok := p.LastDiagnostics(path)
	require.True(t, ok)
	require.Len(t, before, 1)
	require.Equal(t, "old", before[0].Message)
	require.NoError(t, callMethod(t, p, "textDocument/codeAction"))
	require.Empty(t, changes)

	// A same-size edit must invalidate the old result even before the
	// language server has finished analysing the new text.
	require.NoError(t, os.WriteFile(path, []byte("package new\n"), 0o600))
	require.NoError(t, p.EnsureFileOpen(root, "main.go"))
	_, ok = p.LastDiagnostics(path)
	require.False(t, ok, "returned diagnostics for the previous file contents")
	publish(1, "late")
	_, ok = p.LastDiagnostics(path)
	require.False(t, ok, "a late version 1 publish replaced the current diagnostics")
	require.Len(t, changes, 1)
	var change DidChangeTextDocumentParams
	require.NoError(t, json.Unmarshal(<-changes, &change))
	require.Equal(t, VersionedTextDocumentIdentifier{URI: pathToURI(path), Version: 2}, change.TextDocument)
	require.Equal(t, []TextDocumentContentChangeEvent{{Text: "package new\n"}}, change.ContentChanges)
	publish(2, "new")
	after, ok := p.LastDiagnostics(path)
	require.True(t, ok)
	require.Len(t, after, 1)
	require.Equal(t, "new", after[0].Message)
	require.Equal(t, "package new\n", string(p.Source(root, "main.go")))
}

func TestEnsureFileOpen_RetriesFailedDidChange(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	require.NoError(t, os.WriteFile(path, []byte("package old\n"), 0o600))
	server, addr := newFakeLSPSocketServer(t, "tcp")
	p := passiveProvider(t, "tcp", addr, false)
	defer p.Close()
	require.NoError(t, p.EnsureClient(root))
	require.NoError(t, p.EnsureFileOpen(root, "main.go"))
	require.NoError(t, os.WriteFile(path, []byte("package new\n"), 0o600))

	// Refuse the send before any bytes reach the peer. Keep the live
	// connection so the retry cannot rely on reconnect resetting state.
	p.lifetimeMu.Lock()
	live := p.client
	p.client = &Client{closed: true}
	p.lifetimeMu.Unlock()
	err := p.EnsureFileOpen(root, "main.go")
	p.lifetimeMu.Lock()
	p.client = live
	p.lifetimeMu.Unlock()
	require.Error(t, err)
	require.Equal(t, "package old\n", string(p.Source(root, "main.go")))
	p.docMu.RLock()
	version := p.docVersions[path]
	p.docMu.RUnlock()
	require.Equal(t, 1, version)

	changes := make(chan json.RawMessage, 2)
	server.mu.Lock()
	server.onNotification = func(method string, params json.RawMessage) {
		if method == "textDocument/didChange" {
			changes <- params
		}
	}
	server.mu.Unlock()
	require.NoError(t, p.EnsureFileOpen(root, "main.go"))
	require.NoError(t, callMethod(t, p, "textDocument/codeAction"))
	require.Len(t, changes, 1)
	var change DidChangeTextDocumentParams
	require.NoError(t, json.Unmarshal(<-changes, &change))
	require.Equal(t, VersionedTextDocumentIdentifier{URI: pathToURI(path), Version: 2}, change.TextDocument)
	require.Equal(t, []TextDocumentContentChangeEvent{{Text: "package new\n"}}, change.ContentChanges)
	require.Equal(t, "package new\n", string(p.Source(root, "main.go")))
}

func TestOpenDocument_ClosesIdleFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600))
		server := newFakeLSPServer()
		p, cleanup := providerWithFakeServer(t, server, []string{"go"})
		defer cleanup()
		require.NoError(t, p.EnsureFileOpen(root, "main.go"))
		time.Sleep(documentIdleTimeout / 2)
		require.NoError(t, p.EnsureFileOpen(root, "main.go"))
		time.Sleep(documentIdleTimeout / 2)
		synctest.Wait()
		require.Equal(t, []string{"textDocument/didOpen"}, server.notifications(), "an unchanged open renews the idle timeout")
		time.Sleep(documentIdleTimeout / 2)
		synctest.Wait()
		require.Nil(t, p.Source(root, "main.go"), "idle document still holds the file contents")
		require.NoError(t, p.EnsureFileOpen(root, "main.go"))
		synctest.Wait()
		require.Equal(t, []string{"textDocument/didOpen", "textDocument/didClose", "textDocument/didOpen"}, server.notifications())
	})
}

func TestOpenDocument_KeepsDiagnosticWaiterUntilPublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "main.go")
		require.NoError(t, os.WriteFile(path, []byte("package main\n"), 0o600))
		p, cleanup := providerWithFakeServer(t, newFakeLSPServer(), []string{"go"})
		defer cleanup()
		require.NoError(t, p.EnsureFileOpen(root, "main.go"))
		require.NoError(t, p.changeDocument(path, "package changed\n"))
		result := make(chan []Diagnostic, 1)
		go func() { result <- p.WaitForDiagnostics(t.Context(), path, 2*documentIdleTimeout) }()
		synctest.Wait()
		time.Sleep(documentIdleTimeout)
		synctest.Wait()
		require.Equal(t, "package changed\n", string(p.Source(root, "main.go")))
		oldVersion := 1
		p.fanoutDiagnostics(p.Client(), path, &oldVersion, []Diagnostic{{Message: "stale"}})
		p.fanoutDiagnostics(p.Client(), path, nil, []Diagnostic{{Message: "fresh"}})
		require.Equal(t, []Diagnostic{{Message: "fresh"}}, <-result)
		time.Sleep(documentIdleTimeout)
		synctest.Wait()
		require.Nil(t, p.Source(root, "main.go"))
		_, ok := p.LastDiagnostics(path)
		require.False(t, ok)

		// Workspace diagnostics still reach new subscribers after a
		// close, but a subsequent clear must not resurrect a cache key.
		p.fanoutDiagnostics(p.Client(), path, nil, []Diagnostic{{Message: "workspace"}})
		require.Equal(t, []Diagnostic{{Message: "workspace"}}, p.DiagnosticsSnapshot()[path])
		p.fanoutDiagnostics(p.Client(), path, nil, nil)
		require.NotContains(t, p.DiagnosticsSnapshot(), path)
	})
}

func TestEnsureFileOpen_WaitsForSimulationBeforeSyncingDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "main.go")
		require.NoError(t, os.WriteFile(path, []byte("package original\n"), 0o600))
		p, cleanup := providerWithFakeServer(t, newFakeLSPServer(), []string{"go"})
		defer cleanup()
		require.NoError(t, p.EnsureFileOpen(root, "main.go"))
		restore, err := p.PushSimulatedContent(path, "package preview\n")
		require.NoError(t, err)
		defer restore()

		opened := make(chan error, 1)
		go func() { opened <- p.EnsureFileOpen(root, "main.go") }()
		synctest.Wait()
		require.Equal(t, "package preview\n", string(p.Source(root, "main.go")))
		require.Empty(t, opened, "a disk request must not use the preview buffer")

		require.NoError(t, os.WriteFile(path, []byte("package saved\n"), 0o600))
		restore()
		require.NoError(t, <-opened)
		require.Equal(t, "package saved\n", string(p.Source(root, "main.go")))
	})
}

// TestOpenDocument_ConcurrentIsRaceFree reproduces the #714 crash shape:
// concurrent tool requests (e.g. relations.callers → ConfirmSymbolRefs →
// EnsureFileOpen) open overlapping file sets on one provider. On the
// unfixed code the unguarded sourceCache writes are a fatal concurrent
// map writes error under -race; with serialized opens, every file is
// didOpen'd exactly once and the cache holds one entry per file.
func TestOpenDocument_ConcurrentIsRaceFree(t *testing.T) {
	const files = 12
	repoRoot := t.TempDir()
	for i := 0; i < files; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(repoRoot, fmt.Sprintf("f%d.go", i)), []byte(fmt.Sprintf("package main\n\nfunc F%d() {}\n", i)), 0o644))
	}

	server := newInstrumentedServer()
	p, cleanup := providerWithInstrumentedServer(t, server, []string{"go"}, 4)
	defer cleanup()

	// 8 goroutines each sweep every file — same-file opens race the
	// check-then-act, cross-file opens race the map writes.
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers*files)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < files; i++ {
				if err := p.EnsureFileOpen(repoRoot, fmt.Sprintf("f%d.go", i)); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("EnsureFileOpen: %v", err)
	}

	require.Eventually(t, func() bool {
		_, opens, _ := server.stats()
		return opens == files
	}, 3*time.Second, 5*time.Millisecond, "each of the %d files must be didOpen'd exactly once across %d concurrent sweepers", files, workers)

	p.docMu.RLock()
	cacheLen := len(p.sourceCache)
	p.docMu.RUnlock()
	assert.Equal(t, files, cacheLen, "one sourceCache entry per opened file")

	// The cached bytes must be what concurrent readers see through the
	// public getter.
	for i := 0; i < files; i++ {
		assert.Contains(t, string(p.getSource(repoRoot, fmt.Sprintf("f%d.go", i))), fmt.Sprintf("func F%d()", i))
	}
}

// TestOpenDocument_FailedOpenLeavesNoClaim pins the failure half of the
// claim: a read or didOpen error must un-claim the path, or a retry
// after the file appears silently skips its didOpen (#714's suggested
// fix closes the check-then-act both ways).
func TestOpenDocument_FailedOpenLeavesNoClaim(t *testing.T) {
	repoRoot := t.TempDir()

	server := newInstrumentedServer()
	p, cleanup := providerWithInstrumentedServer(t, server, []string{"go"}, 4)
	defer cleanup()

	missing := filepath.Join(repoRoot, "gone.go")
	require.Error(t, p.EnsureFileOpen(repoRoot, "gone.go"))

	p.docMu.RLock()
	_, openClaimed := p.openDocs[missing]
	cacheLen := len(p.sourceCache)
	p.docMu.RUnlock()
	assert.False(t, openClaimed, "a failed open must not leave the path claimed open")
	assert.Zero(t, cacheLen, "a failed open must not leave cached bytes")

	// The retry, once the file exists, must send its didOpen.
	require.NoError(t, os.WriteFile(missing, []byte("package main\n"), 0o644))
	require.NoError(t, p.EnsureFileOpen(repoRoot, "gone.go"))
	require.Eventually(t, func() bool {
		_, opens, _ := server.stats()
		return opens == 1
	}, 3*time.Second, 5*time.Millisecond, "retry after a failed open performs the didOpen")
}

// TestCloseDocument_DropsSourceCache asserts closeDocument frees the
// file's cached bytes. Without this an interactive session that keeps
// the provider warm (hover / definition traffic) retains every
// navigated file's contents for the daemon's lifetime.
func TestCloseDocument_DropsSourceCache(t *testing.T) {
	const abs = "/work/main.go"
	p := &Provider{
		openDocs:    map[string]bool{abs: true},
		docVersions: map[string]int{abs: 1},
		lastDiag:    map[string][]Diagnostic{},
		sourceCache: map[string][]byte{abs: []byte("package main")},
		client:      &Client{stdin: discardWriteCloser{}},
	}

	if err := p.closeDocument(abs); err != nil {
		t.Fatalf("closeDocument: %v", err)
	}
	if _, ok := p.sourceCache[abs]; ok {
		t.Fatalf("sourceCache still holds %q after closeDocument", abs)
	}
	if _, open := p.openDocs[abs]; open {
		t.Fatalf("openDocs still marks %q open after closeDocument", abs)
	}
}

// TestResetForReconnect_ClearsSourceCache asserts a reconnect frees
// every cached file's bytes, not just the doc-version / open-doc
// bookkeeping. A nil client makes resetForReconnect skip the LSP
// shutdown handshake.
func TestResetForReconnect_ClearsSourceCache(t *testing.T) {
	p := &Provider{
		openDocs:    map[string]bool{"/a": true},
		docVersions: map[string]int{"/a": 1},
		lastDiag:    map[string][]Diagnostic{"/a": nil},
		sourceCache: map[string][]byte{"/a": []byte("x"), "/b": []byte("y")},
	}

	p.resetForReconnect()

	if len(p.sourceCache) != 0 {
		t.Fatalf("sourceCache = %d entries after resetForReconnect, want 0", len(p.sourceCache))
	}
	if len(p.openDocs) != 0 {
		t.Fatalf("openDocs = %d entries after resetForReconnect, want 0", len(p.openDocs))
	}
}
