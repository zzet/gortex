package daemon

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// assertSessionIDRedacted fails if any captured entry at Info or above
// carries the raw session id in its message or in any field, and checks that
// the entry's session_id field holds the StatusSessionID digest.
func assertSessionIDRedacted(t *testing.T, logs *observer.ObservedLogs, raw string) {
	t.Helper()
	for _, e := range logs.All() {
		if e.Level < zapcore.InfoLevel {
			continue
		}
		if strings.Contains(e.Message, raw) {
			t.Errorf("%s %q: message carries the raw session id", e.Level, e.Message)
		}
		for k, v := range e.ContextMap() {
			if s, ok := v.(string); ok && strings.Contains(s, raw) {
				t.Errorf("%s %q: field %q carries the raw session id %q", e.Level, e.Message, k, s)
			}
		}
		if v, ok := e.ContextMap()["session_id"]; ok && v != StatusSessionID(raw) {
			t.Errorf("%s %q: session_id = %v, want digest %q", e.Level, e.Message, v, StatusSessionID(raw))
		}
	}
}

// sessionLogKeys are the field names that carry a session id in this tree.
var sessionLogKeys = map[string]bool{
	"session_id":         true,
	"session":            true,
	"sid":                true,
	"logical_session_id": true,
}

// TestNoRawSessionIDInInfoOrWarnLogs scans the module's non-test sources for
// a logger call at Info, Warn or Error that passes zap.String with a session
// key and a value other than StatusSessionID(...). A session id works as a
// bearer token (it owns the session's MCP state and overlay cohorts), so above
// Debug only its digest may be logged. Debug lines are left alone.
//
// The scan sees fields written inline in the call. Fields collected into a
// []zap.Field first are not followed; keep those at Debug or digest them.
func TestNoRawSessionIDInInfoOrWarnLogs(t *testing.T) {
	root := moduleRoot(t)
	fset := token.NewFileSet()
	var bad []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "testdata" || name == "vendor" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil // not this test's concern; the build reports it
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isInfoOrAboveLogCall(call) {
				return true
			}
			for _, arg := range call.Args {
				if key, ok := rawSessionField(arg); ok {
					rel, _ := filepath.Rel(root, path)
					bad = append(bad, rel+":"+strconv.Itoa(fset.Position(arg.Pos()).Line)+": "+key)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bad {
		t.Errorf("raw session id logged above Debug (wrap the value in StatusSessionID): %s", b)
	}
}

// isInfoOrAboveLogCall reports whether call is x.Info / x.Warn / x.Error /
// x.DPanic / x.Panic / x.Fatal on something other than the zap package itself
// (zap.Error(err) is a field constructor, not a log call).
func isInfoOrAboveLogCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "Info", "Warn", "Error", "DPanic", "Panic", "Fatal":
	default:
		return false
	}
	if id, ok := sel.X.(*ast.Ident); ok && id.Name == "zap" {
		return false
	}
	return true
}

// rawSessionField reports whether arg is zap.String("<session key>", v) where
// v is not a StatusSessionID(...) call.
func rawSessionField(arg ast.Expr) (string, bool) {
	call, ok := arg.(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return "", false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "String" {
		return "", false
	}
	if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "zap" {
		return "", false
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	key, err := strconv.Unquote(lit.Value)
	if err != nil || !sessionLogKeys[key] {
		return "", false
	}
	if inner, ok := call.Args[1].(*ast.CallExpr); ok {
		switch fn := inner.Fun.(type) {
		case *ast.Ident:
			if fn.Name == "StatusSessionID" {
				return "", false
			}
		case *ast.SelectorExpr:
			if fn.Sel.Name == "StatusSessionID" {
				return "", false
			}
		}
	}
	return key, true
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}
