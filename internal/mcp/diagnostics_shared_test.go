package mcp

import (
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// wantFileURI is the file:// URI the broadcasters must publish for the
// POSIX-shaped fixture path p.
//
// On POSIX p is already absolute and the URI is the literal "file://" + p.
// On Windows the very same string is drive-RELATIVE — filepath.IsAbs
// ("/work/main.go") is false there — so lspuri.PathToURI resolves it
// against the current drive before building the URI and the result carries
// that drive: "file:///D:/work/main.go". Deriving only the Windows
// expectation keeps the POSIX assertion an exact literal.
func wantFileURI(t *testing.T, p string) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return "file://" + p
	}
	abs, err := filepath.Abs(p)
	require.NoError(t, err)
	return "file:///" + filepath.ToSlash(abs)
}

// fakeSpecificSender records every SendNotificationToSpecificClient
// call so tests can assert delivery target + payload.
type fakeSpecificSender struct {
	mu    sync.Mutex
	calls []fakeSpecificCall
}

type fakeSpecificCall struct {
	sessionID string
	method    string
	params    map[string]any
}

func (f *fakeSpecificSender) SendNotificationToSpecificClient(sessionID, method string, params map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeSpecificCall{sessionID: sessionID, method: method, params: params})
	return nil
}

func (f *fakeSpecificSender) snapshot() []fakeSpecificCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeSpecificCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeSpecificSender) sessionsTargeted() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int)
	for _, c := range f.calls {
		out[c.sessionID]++
	}
	return out
}
