//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/search"
)

func TestSynthesizeCapabilityEdges(t *testing.T) {
	g := graph.New()

	// reads_env: a function reads $AWS_SECRET via reads_config -> cfg::env.
	g.AddNode(&graph.Node{ID: "svc.go::Load", Kind: graph.KindFunction, Name: "Load", FilePath: "svc.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "cfg::env::AWS_SECRET", Kind: graph.KindConfigKey, Name: "AWS_SECRET", Meta: map[string]any{"source": "env"}})
	g.AddEdge(&graph.Edge{From: "svc.go::Load", To: "cfg::env::AWS_SECRET", Kind: graph.EdgeReadsConfig, FilePath: "svc.go", Line: 3})
	// A non-env config read must NOT produce a reads_env edge.
	g.AddNode(&graph.Node{ID: "cfg::viper::db.host", Kind: graph.KindConfigKey, Name: "db.host", Meta: map[string]any{"source": "viper"}})
	g.AddEdge(&graph.Edge{From: "svc.go::Load", To: "cfg::viper::db.host", Kind: graph.EdgeReadsConfig, FilePath: "svc.go", Line: 4})

	// accesses_field: a function writes a struct field.
	g.AddNode(&graph.Node{ID: "svc.go::Server.cache", Kind: graph.KindField, Name: "cache", FilePath: "svc.go"})
	g.AddEdge(&graph.Edge{From: "svc.go::Load", To: "svc.go::Server.cache", Kind: graph.EdgeWrites, FilePath: "svc.go", Line: 5})
	// A write to a non-field target must NOT produce accesses_field.
	g.AddEdge(&graph.Edge{From: "svc.go::Load", To: "unresolved::someGlobal", Kind: graph.EdgeWrites, FilePath: "svc.go", Line: 6})

	// executes_process: a function shells out via exec.Command.
	g.AddEdge(&graph.Edge{From: "svc.go::Load", To: "unresolved::exec.Command", Kind: graph.EdgeCalls, FilePath: "svc.go", Line: 7})
	// A normal call must NOT produce executes_process.
	g.AddEdge(&graph.Edge{From: "svc.go::Load", To: "unresolved::fmt.Println", Kind: graph.EdgeCalls, FilePath: "svc.go", Line: 8})

	re, ep, fa := synthesizeCapabilityEdges(g)
	if re != 1 {
		t.Errorf("reads_env count = %d, want 1", re)
	}
	if ep != 1 {
		t.Errorf("executes_process count = %d, want 1", ep)
	}
	if fa != 1 {
		t.Errorf("accesses_field count = %d, want 1", fa)
	}

	want := map[graph.EdgeKind]string{
		graph.EdgeReadsEnv:        "cfg::env::AWS_SECRET",
		graph.EdgeAccessesField:   "svc.go::Server.cache",
		graph.EdgeExecutesProcess: "string::process::exec.Command",
	}
	got := map[graph.EdgeKind]string{}
	for _, e := range g.AllEdges() {
		switch e.Kind {
		case graph.EdgeReadsEnv, graph.EdgeAccessesField, graph.EdgeExecutesProcess:
			if e.From != "svc.go::Load" {
				t.Errorf("%s edge from %q, want svc.go::Load", e.Kind, e.From)
			}
			got[e.Kind] = e.To
		}
	}
	for k, to := range want {
		if got[k] != to {
			t.Errorf("%s edge -> %q, want %q", k, got[k], to)
		}
	}

	// The synthetic process node exists and is typed.
	pn := g.GetNode("string::process::exec.Command")
	if pn == nil {
		t.Fatal("process node string::process::exec.Command not created")
	}
	if pn.Kind != graph.KindString || pn.Meta["context"] != "process" {
		t.Errorf("process node kind/context = %v/%v, want string/process", pn.Kind, pn.Meta["context"])
	}

	// Idempotent at the graph level: a second pass produces no duplicate
	// edges (AddEdge dedupes by edge key), even though the per-pass
	// telemetry counters re-count from the current base edges.
	countCap := func() int {
		n := 0
		for _, e := range g.AllEdges() {
			switch e.Kind {
			case graph.EdgeReadsEnv, graph.EdgeAccessesField, graph.EdgeExecutesProcess:
				n++
			}
		}
		return n
	}
	before := countCap()
	synthesizeCapabilityEdges(g)
	if after := countCap(); after != before {
		t.Errorf("second pass created duplicate capability edges: before=%d after=%d", before, after)
	}
}

// TestSynthesizeCapabilityEdges_ResolvedExecForms guards executes_process
// recognition of call targets the resolver has bound to fully-qualified
// external node IDs (the common case for Go os/exec) — not just the
// unresolved::exec.Command spelling.
func TestSynthesizeCapabilityEdges_ResolvedExecForms(t *testing.T) {
	cases := map[string]string{
		"unresolved::exec.Command":           "string::process::exec.Command",
		"stdlib::os/exec::Command":           "string::process::exec.Command",
		"gortex::stdlib::os/exec::Command":   "string::process::exec.Command",
		"stdlib::os/exec::CommandContext":    "string::process::exec.CommandContext",
		"stdlib::os::StartProcess":           "string::process::os.StartProcess",
		"stdlib::syscall::Exec":              "string::process::syscall.Exec",
		"stdlib::syscall::ForkExec":          "string::process::syscall.ForkExec",
		"ext::go:os/exec::Command":           "string::process::exec.Command",
		"ext::go:os/exec::CommandContext":    "string::process::exec.CommandContext",
		"ext::go:os::StartProcess":           "string::process::os.StartProcess",
		"ext::go:syscall::Exec":              "string::process::syscall.Exec",
		"ext::go:syscall::ForkExec":          "string::process::syscall.ForkExec",
		"ext::go:os/exec::Cmd.Run":           "",
		"ext::go:os::Open":                   "",
		"ext::go:github.com/x/exec::Command": "", // another module's exec package
		"dep::github.com/x/sh::Command::new": "", // not an exec API
	}
	for to, wantTarget := range cases {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "a.go::F", Kind: graph.KindFunction, Name: "F", FilePath: "a.go"})
		g.AddEdge(&graph.Edge{From: "a.go::F", To: to, Kind: graph.EdgeCalls, FilePath: "a.go", Line: 1})
		_, ep, _ := synthesizeCapabilityEdges(g)
		var got string
		for _, e := range g.AllEdges() {
			if e.Kind == graph.EdgeExecutesProcess {
				got = e.To
			}
		}
		if wantTarget == "" {
			if ep != 0 || got != "" {
				t.Errorf("callee %q: expected no executes_process edge, got %q (ep=%d)", to, got, ep)
			}
			continue
		}
		if ep != 1 || got != wantTarget {
			t.Errorf("callee %q: executes_process -> %q (ep=%d), want %q", to, got, ep, wantTarget)
		}
	}
}

// Given Go functions that start a process, when the repository is indexed and
// the file is saved, then each function is linked to the API it calls, with and
// without the compiler check. An index an older binary wrote without the links
// gets them on the next start.
func TestGoProcessCallsAreLinkedInBothForms(t *testing.T) {
	// The fixture is below the enrichment admission floor.
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	src := `package main

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

func command() error { return exec.Command("ls").Run() }

func commandContext(ctx context.Context) error { return exec.CommandContext(ctx, "ls").Run() }

func startProcess() (*os.Process, error) { return os.StartProcess("/bin/ls", nil, &os.ProcAttr{}) }

func replace() error { return syscall.Exec("/bin/ls", nil, nil) }
`
	want := map[string]string{
		"repo/start.go::command":        "string::process::exec.Command",
		"repo/start.go::commandContext": "string::process::exec.CommandContext",
		"repo/start.go::startProcess":   "string::process::os.StartProcess",
		"repo/start.go::replace":        "string::process::syscall.Exec",
	}
	if runtime.GOOS != "windows" { // syscall has no ForkExec there
		src += "\nfunc forkExec() (int, error) { return syscall.ForkExec(\"/bin/ls\", nil, nil) }\n"
		want["repo/start.go::forkExec"] = "string::process::syscall.ForkExec"
	}
	for _, tc := range []struct {
		name, form string
		checked    bool
	}{
		{name: "compiler check", form: "ext::go:", checked: true},
		{name: "no compiler check", form: "stdlib::"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := commitGitRepo(t)
			writeFile(t, filepath.Join(root, "go.mod"), "module example.com/sample\n\ngo 1.22\n")
			writeFile(t, filepath.Join(root, "main.go"), "package main\n\nfunc main() { _ = command() }\n")
			writeFile(t, filepath.Join(root, "start.go"), src)
			runGit(t, root, "add", ".")
			runGit(t, root, "commit", "-q", "-m", "sample")
			entry := config.RepoEntry{Path: root, Name: "repo"}
			cm := newTestConfigManager(t)
			cm.Global().ReplaceRepos([]config.RepoEntry{entry})
			store := openTestSqlite(t)

			start := func(prior map[string]int64) *MultiIndexer {
				t.Helper()
				mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
				if tc.checked {
					mi.SetSemanticManager(goTypesManager(t))
				}
				mi.BeginParallelBatch()
				if prior == nil {
					_, err := mi.TrackRepoCtx(t.Context(), entry)
					require.NoError(t, err)
				} else {
					res, err := mi.ReconcileRepoCtx(t.Context(), entry, prior)
					require.NoError(t, err)
					// The daemon runs the graph-wide passes only then.
					require.Positive(t, res.StaleFileCount, "the Go files are read again")
				}
				mi.SeedPendingEnrichAll()
				require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
				require.NoError(t, mi.RunDeferredPassesAllResult(t.Context()).EnrichErr)
				require.NoError(t, mi.EndBatchContext(t.Context()))
				return mi
			}
			requireLinks := func(when string) {
				t.Helper()
				got := map[string]string{}
				for e := range store.EdgesByKind(graph.EdgeExecutesProcess) {
					got[e.From] = e.To
				}
				require.Equal(t, want, got, when)
				for from := range want {
					found := false
					for _, e := range store.GetOutEdges(from) {
						found = found || e.Kind == graph.EdgeCalls && strings.Contains(e.To, tc.form)
					}
					require.True(t, found, "%s: %s has no %s call", when, from, tc.form)
				}
			}

			mi := start(nil)
			requireLinks("first index")

			writeFile(t, filepath.Join(root, "start.go"), strings.Replace(src, `Command("ls")`, `Command("ls", "-l")`, 1))
			_, err := mi.IncrementalReindexRepo("repo", []string{filepath.Join(root, "start.go")})
			require.NoError(t, err)
			requireLinks("save")

			for from, to := range want {
				require.True(t, store.RemoveEdge(from, to, graph.EdgeExecutesProcess))
			}
			setStoredGoVersion(t, store, 17) // the last version that left them out
			start(mi.GetIndexer("repo").FileMtimes())
			requireLinks("older index")
		})
	}
}

// A function that both reads and writes the same field must keep both kinds
// of access on its single accesses_field edge (same-line read-modify-write
// like s.n = s.n + 1), regardless of input order.
func TestSynthesizeCapabilityEdges_FieldReadAndWrite(t *testing.T) {
	for _, writeFirst := range []bool{false, true} {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "svc.go::F", Kind: graph.KindFunction, Name: "F", FilePath: "svc.go"})
		g.AddNode(&graph.Node{ID: "svc.go::F.n", Kind: graph.KindField, Name: "n", FilePath: "svc.go"})
		read := &graph.Edge{From: "svc.go::F", To: "svc.go::F.n", Kind: graph.EdgeReads, FilePath: "svc.go", Line: 5}
		write := &graph.Edge{From: "svc.go::F", To: "svc.go::F.n", Kind: graph.EdgeWrites, FilePath: "svc.go", Line: 5}
		if writeFirst {
			g.AddEdge(write)
			g.AddEdge(read)
		} else {
			g.AddEdge(read)
			g.AddEdge(write)
		}

		_, _, fa := synthesizeCapabilityEdges(g)
		require.Equal(t, 1, fa)
		var access *graph.Edge
		for _, e := range g.AllEdges() {
			if e.Kind == graph.EdgeAccessesField {
				require.Nil(t, access, "only one accesses_field edge per function and field")
				access = e
			}
		}
		require.NotNil(t, access)
		accessValue, _ := access.Meta["access"].(string)
		require.Contains(t, accessValue, "read", "access=%v, want read recorded", access.Meta["access"])
		require.Contains(t, accessValue, "write", "access=%v, want write recorded", access.Meta["access"])
	}
}

// Per-save scoped derivation must merge read+write identically to the full pass
// (preserving the read representative's file/line) and return to "read" when a
// subsequent save removes the write.
func TestSynthesizeCapabilityEdgesScoped_FieldReadWriteAndDropWrite(t *testing.T) {
	g := graph.New()
	fn := &graph.Node{ID: "svc.go::F", Kind: graph.KindFunction, Name: "F", FilePath: "svc.go"}
	field := &graph.Node{ID: "svc.go::F.n", Kind: graph.KindField, Name: "n", FilePath: "svc.go"}
	g.AddNode(fn)
	g.AddNode(field)
	g.AddEdge(&graph.Edge{From: fn.ID, To: field.ID, Kind: graph.EdgeWrites, FilePath: "svc.go", Line: 9})
	g.AddEdge(&graph.Edge{From: fn.ID, To: field.ID, Kind: graph.EdgeReads, FilePath: "svc.go", Line: 5})

	synthesizeCapabilityEdgesScoped(g, nil, "svc.go")
	var access *graph.Edge
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeAccessesField {
			require.Nil(t, access, "only one accesses_field edge per function and field")
			access = e
		}
	}
	require.NotNil(t, access)
	require.Equal(t, "svc.go", access.FilePath)
	require.Equal(t, 5, access.Line)
	require.Equal(t, "read,write", access.Meta["access"])

	// Subsequent save drops the write edge; scoped re-derivation must downgrade back to "read".
	require.True(t, g.RemoveEdge(fn.ID, field.ID, graph.EdgeWrites))
	synthesizeCapabilityEdgesScoped(g, nil, "svc.go")
	access = nil
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeAccessesField {
			require.Nil(t, access, "only one accesses_field edge per function and field")
			access = e
		}
	}
	require.NotNil(t, access)
	require.Equal(t, "read", access.Meta["access"])
}
