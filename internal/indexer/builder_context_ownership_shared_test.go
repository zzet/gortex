package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// builderContextTreeA is a tree with one forward dependency (core.go calls
// helper.go's Helper) and one reverse dependency (caller.go calls core.go's
// Compute), so the closure of a change in core.go spans both directions.
func builderContextTreeA() map[string]string {
	return map[string]string{
		"core.go": `package fixture

type Options struct{}

func Compute(o Options) {
	Helper()
}
`,
		"caller.go": `package fixture

func Run() {
	Compute(Options{})
}
`,
		"helper.go": `package fixture

func Helper() {
}
`,
		"island.go": `package fixture

func Island() {
}
`,
	}
}

// builderContextTreeBodyEdit changes one function BODY and nothing else. No
// signature, no identity, no exported shape: every closure file re-derives to
// exactly what the layer below already holds.
func builderContextTreeBodyEdit() map[string]string {
	tree := builderContextTreeA()
	tree["core.go"] = `package fixture

type Options struct{}

func Compute(o Options) {
	Helper()
	Helper()
}
`
	return tree
}

// builderContextGeneration runs one commit-layer build from treeA to treeB
// through the production entrypoint and returns the generation and its report.
func builderContextGeneration(
	t *testing.T, store *store_sqlite.Store, treeA, treeB map[string]string,
) (string, int64, BuildReport) {
	t.Helper()
	builderIsolateGit(t)
	repoDir := builderTempDir(t, "repo")
	builderGit(t, repoDir, "init", "--initial-branch=main")

	builderWriteTree(t, repoDir, treeA)
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "A")
	baseTree := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")

	dirA := builderTempDir(t, "checkout-a")
	builderWriteTree(t, dirA, treeA)

	builderWriteTree(t, repoDir, treeB)
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-m", "B")
	targetTree := builderGit(t, repoDir, "rev-parse", "HEAD^{tree}")
	targetCommit := builderGit(t, repoDir, "rev-parse", "HEAD")

	builderIndex(t, store, dirA)

	generationID, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind:           "dedicated_graph",
			GraphID:             "graph-fixture",
			LayerID:             "layer-" + targetTree,
			CheckoutID:          "checkout-fixture",
			ProvenanceCommitOID: targetCommit,
		},
		Base:          store,
		RepoDir:       repoDir,
		BaseTreeOID:   baseTree,
		TargetTreeOID: targetTree,
		RootPath:      dirA,
		RepoPrefix:    builderRepoPrefix,
		WorkspaceID:   builderRepoPrefix,
		ProjectID:     builderRepoPrefix,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer: %v", err)
	}
	return repoDir, generationID, report
}

// builderContextPayloadPaths is the payload census: every path the generation
// physically carries a node or an edge at.
func builderContextPayloadPaths(t *testing.T, store *store_sqlite.Store, generationID int64) []string {
	t.Helper()
	handle := store.AtGeneration(generationID)
	seen := map[string]struct{}{}
	for _, node := range handle.AllNodes() {
		if node != nil {
			seen[node.FilePath] = struct{}{}
		}
	}
	for _, edge := range handle.AllEdges() {
		if edge != nil && edge.FilePath != "" {
			seen[edge.FilePath] = struct{}{}
		}
	}
	rows, err := handle.FileMetasForRepo(builderRepoPrefix)
	if err != nil {
		t.Fatalf("FileMetasForRepo: %v", err)
	}
	for _, row := range rows {
		seen[row.FilePath] = struct{}{}
	}
	paths := make([]string, 0, len(seen))
	for path := range seen {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths
}

func builderContextMaskModes(
	t *testing.T, store *store_sqlite.Store, generationID int64,
) map[string]store_sqlite.OwnershipMode {
	t.Helper()
	masks, err := store.AtGeneration(generationID).FileMasks()
	if err != nil {
		t.Fatalf("FileMasks: %v", err)
	}
	modes := make(map[string]store_sqlite.OwnershipMode, len(masks))
	for _, mask := range masks {
		modes[mask.FilePath] = mask.Mode
	}
	return modes
}

// builderContextScaleTree is the shape the measurement needs: a small change
// set whose closure is two orders of magnitude larger. leaf files are pure
// definitions, hub.go calls every one of them, and five more files each call
// one leaf — so editing the six bodies pulls every leaf into the closure as
// read-only context.
func builderContextScaleTree(leaves int, edited bool) map[string]string {
	tree := make(map[string]string, leaves+6)
	var hub strings.Builder
	hub.WriteString("package fixture\n\nfunc Hub() {\n")
	for i := range leaves {
		name := fmt.Sprintf("Leaf%03d", i)
		tree[fmt.Sprintf("leaf%03d.go", i)] = fmt.Sprintf("package fixture\n\nfunc %s() {\n}\n", name)
		hub.WriteString("\t" + name + "()\n")
	}
	if edited {
		hub.WriteString("\tLeaf000()\n")
	}
	hub.WriteString("}\n")
	tree["hub.go"] = hub.String()
	for i := range 5 {
		body := "\tLeaf000()\n"
		if edited {
			body += "\tLeaf000()\n"
		}
		tree[fmt.Sprintf("edge%d.go", i)] = fmt.Sprintf("package fixture\n\nfunc Edge%d() {\n%s}\n", i, body)
	}
	return tree
}

// builderContextDerivedHandle opens a bare derived generation over store: the
// cheapest fixture that can exercise separateContextPayload's comparison
// directly, without a git tree or a pass.
func builderContextDerivedHandle(t *testing.T, store *store_sqlite.Store) *store_sqlite.Store {
	t.Helper()
	_, handle, err := store.BeginPayloadGeneration(context.Background(), store_sqlite.PayloadGenerationRequest{
		OwnerKind: "dedicated_graph", GraphID: "graph-fixture", LayerID: "context-unit",
		GenerationKind: "dirty", TreeOID: "tree", CreatedAt: 1,
	})
	if err != nil {
		t.Fatalf("BeginPayloadGeneration: %v", err)
	}
	return handle
}

// builderGenerationSymbolFTSRows counts a generation's symbol FTS sidecar rows
// per file, read straight from the database because the sidecar is deliberately
// not part of the graph reader surface.
func builderGenerationSymbolFTSRows(
	t *testing.T, store *store_sqlite.Store, generationID int64,
) map[string]int {
	t.Helper()
	db, err := sql.Open("sqlite", store.Path())
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(
		`SELECT node_id FROM symbol_fts_rowid WHERE view_gen = ?`, generationID)
	if err != nil {
		t.Fatalf("query symbol_fts_rowid: %v", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var nodeID string
		if err := rows.Scan(&nodeID); err != nil {
			t.Fatalf("scan symbol_fts_rowid: %v", err)
		}
		file := nodeID
		if idx := strings.Index(nodeID, "::"); idx >= 0 {
			file = nodeID[:idx]
		}
		out[file]++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("symbol_fts_rowid rows: %v", err)
	}
	return out
}
