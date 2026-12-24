//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// sourceWriteChokePoint is the one function allowed to write or remove source
// files in this package: it refuses dead requests and records the commit, so
// every source write is ordered against the other writers of the same file.
const sourceWriteChokePoint = "Server.commitFileMutation"

// sourceWriteCensusEnforced turns the census from a report into a gate once
// every source writer routes through the choke point.
const sourceWriteCensusEnforced = true

// nonSourceWriters may reference a file writer without the choke point: they
// write tool outputs, transaction journals and spill files, or they are a
// write primitive themselves (references to those still count).
var nonSourceWriters = map[string]string{
	"durableAtomicWriteFile":      "the durable write primitive",
	"Server.persistBatchJournal":  "writes the manifest in the batch transaction directory",
	"Server.writeBatchBackups":    "writes before-images in the batch transaction directory",
	"Server.preparePhysicalBatch": "creates the physical batch transaction directory",
	"Server.batchDurability":      "selects the durable source primitive",
	"Server.forgetBatchJournal":   "removes the journal of a batch transaction that wrote nothing",
	"Server.cleanupBatchBackups":  "removes transaction backups only",
	"symbolPageStorage.close":     "symbol page spill directory",
	"symbolPageStorage.spill":     "symbol page spill directory",
	"Server.writeOutputFile":      "tool output files; callers check each target with guardAgentOutputFile, and the writer re-checks it",
	"stagedSkillDelivery.prepare": "clears a previously staged skill inside .gortex/generated-skills after checking every directory on the way is a real one; its git-ignore file goes through writeOutputFile",
	"queryLogger.append":          "daemon query log",
	"queryLogger.rotateLocked":    "daemon query log rotation",
	"openQueryLogFile":            "daemon query log open",
	"Server.writeMoveFile":        "parent directory of an admitted move target",
}

// sourceWriteSink names the file writer n refers to, called or passed as a
// value, or returns "".
func sourceWriteSink(n ast.Node) string {
	sel, ok := n.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	switch x := sel.X.(type) {
	case *ast.Ident:
		switch {
		case x.Name == "os" && (sel.Sel.Name == "WriteFile" || sel.Sel.Name == "Remove" ||
			sel.Sel.Name == "RemoveAll" || sel.Sel.Name == "Create" || sel.Sel.Name == "Rename" || sel.Sel.Name == "MkdirAll"):
			return "os." + sel.Sel.Name
		case x.Name == "agents" && sel.Sel.Name == "AtomicWriteFile":
			return "agents.AtomicWriteFile"
		case x.Name == "platform" && sel.Sel.Name == "RemoveFile":
			return "platform.RemoveFile"
		case sel.Sel.Name == "writeFile" || sel.Sel.Name == "removeFile":
			return "durable." + sel.Sel.Name
		}
	case *ast.CallExpr:
		if inner, ok := x.Fun.(*ast.SelectorExpr); ok && inner.Sel.Name == "batchDurability" && (sel.Sel.Name == "writeFile" || sel.Sel.Name == "removeFile") {
			return "batchDurability()." + sel.Sel.Name
		}
	}
	return ""
}

// openFileWriteSink reports an os.OpenFile call that can write: any flag
// argument naming O_WRONLY, O_RDWR, O_CREATE, O_APPEND or O_TRUNC.
func openFileWriteSink(n ast.Node) string {
	call, ok := n.(*ast.CallExpr)
	if !ok || len(call.Args) < 2 {
		return ""
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "OpenFile" {
		return ""
	}
	if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "os" {
		return ""
	}
	writes := false
	ast.Inspect(call.Args[1], func(f ast.Node) bool {
		if fs, ok := f.(*ast.SelectorExpr); ok {
			switch fs.Sel.Name {
			case "O_WRONLY", "O_RDWR", "O_CREATE", "O_APPEND", "O_TRUNC":
				writes = true
			}
		}
		return true
	})
	if writes {
		return "os.OpenFile(write)"
	}
	return ""
}

// funcKey names a declaration as Type.method or func.
func funcKey(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := fn.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	if ident, ok := recv.(*ast.Ident); ok {
		return ident.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// sourceWriteBypasses lists every file-writer reference made outside the
// choke point and the non-source writers, as "file: func -> sink".
func sourceWriteBypasses(files map[string]*ast.File) []string {
	var out []string
	for name, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			key := funcKey(fn)
			if _, allowed := nonSourceWriters[key]; allowed || key == sourceWriteChokePoint {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if sink := sourceWriteSink(n); sink != "" {
					out = append(out, fmt.Sprintf("%s: %s -> %s", name, key, sink))
				}
				if sink := openFileWriteSink(n); sink != "" {
					out = append(out, fmt.Sprintf("%s: %s -> %s", name, key, sink))
				}
				return true
			})
		}
	}
	sort.Strings(out)
	return out
}

// TestSourceWriteChokePointCensus lists the source writers that bypass the
// choke point. It reports until every writer is routed, then gates.
func TestSourceWriteChokePointCensus(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	files := make(map[string]*ast.File)
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		files[path] = file
	}
	bypasses := sourceWriteBypasses(files)
	for _, bypass := range bypasses {
		t.Log("source write outside the choke point: " + bypass)
	}
	if sourceWriteCensusEnforced {
		require.Empty(t, bypasses, "route these writers through %s", sourceWriteChokePoint)
	}

	// The census must see a writer passed as a value as well as a call, and
	// must not count the choke point or its callers.
	fixture, err := parser.ParseFile(fset, "fixture.go", `package mcp
func (s *Server) commitFileMutation() { agents.AtomicWriteFile() }
func (s *Server) handleRouted() { s.commitFileMutation() }
func (s *Server) handleFixture() {
	write := s.batchDurability().writeFile
	_ = write
	os.Remove("x")
	ops := s.batchDurability()
	_ = ops.removeFile
	platform.RemoveFile("x")
	os.MkdirAll("d", 0o755)
	os.Create("x")
	os.Rename("x", "y")
	os.OpenFile("x", os.O_RDONLY, 0)
	os.OpenFile("x", os.O_CREATE|os.O_WRONLY, 0o644)
}
`, parser.SkipObjectResolution)
	require.NoError(t, err)
	require.Equal(t, []string{
		"fixture.go: Server.handleFixture -> batchDurability().writeFile",
		"fixture.go: Server.handleFixture -> durable.removeFile",
		"fixture.go: Server.handleFixture -> os.Create",
		"fixture.go: Server.handleFixture -> os.MkdirAll",
		"fixture.go: Server.handleFixture -> os.OpenFile(write)",
		"fixture.go: Server.handleFixture -> os.Remove",
		"fixture.go: Server.handleFixture -> os.Rename",
		"fixture.go: Server.handleFixture -> platform.RemoveFile",
	}, sourceWriteBypasses(map[string]*ast.File{"fixture.go": fixture}))
}
