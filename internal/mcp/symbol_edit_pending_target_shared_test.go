package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// pendingTargetLanguage is one language's fixture for a symbol edit that
// names a declaration only the pending bytes of its file hold.
type pendingTargetLanguage struct {
	name      string
	file      string
	extractor func() parser.Extractor
	// source renders the file with the first declaration named first and
	// returning value.
	source func(first string, value int) string
	// decl renders the first declaration alone, as old_source / new_source.
	decl func(name string, value int) string
}

var pendingTargetLanguages = []pendingTargetLanguage{
	{
		name: "go", file: "main.go",
		extractor: func() parser.Extractor { return languages.NewGoExtractor() },
		source: func(first string, value int) string {
			return "package p\n\nfunc " + first + "() int { return " + itoa(value) + " }\n\nfunc Sibling() int { return 0 }\n"
		},
		decl: func(name string, value int) string { return "func " + name + "() int { return " + itoa(value) + " }" },
	},
	{
		name: "typescript", file: "main.ts",
		extractor: func() parser.Extractor { return languages.NewTypeScriptExtractor() },
		source: func(first string, value int) string {
			return "export function " + first + "(): number {\n  return " + itoa(value) + ";\n}\n\nexport function Sibling(): number {\n  return 0;\n}\n"
		},
		decl: func(name string, value int) string {
			return "export function " + name + "(): number {\n  return " + itoa(value) + ";\n}"
		},
	},
	{
		name: "python", file: "main.py",
		extractor: func() parser.Extractor { return languages.NewPythonExtractor() },
		source: func(first string, value int) string {
			return "def " + first + "():\n    return " + itoa(value) + "\n\n\ndef Sibling():\n    return 0\n"
		},
		decl: func(name string, value int) string { return "def " + name + "():\n    return " + itoa(value) },
	},
}

// pendingTargetServer indexes one committed fixture file and returns a
// session whose edits acknowledge at disk commit, before the graph publishes.
func pendingTargetServer(t *testing.T, lang pendingTargetLanguage, files map[string]string) (*Server, *store_sqlite.Store, string, context.Context) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	require.NoError(t, os.Mkdir(root, 0700))
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0600))
	}
	checkoutMutationGit(t, root, "init", "-q")
	checkoutMutationGit(t, root, "add", ".")
	checkoutMutationGit(t, root, "commit", "-q", "-m", "pending target baseline")
	store, err := store_sqlite.Open(filepath.Join(base, "edit.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	s, _ := freshnessLifecycleTrackedServer(t, store, root, 5, lang.extractor())
	s.editAckMode = config.EditAckLocal
	ctx, cancel := context.WithTimeout(freshnessLifecycleSession(t, s), 20*time.Second)
	t.Cleanup(cancel)
	return s, store, root, ctx
}
