//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// changeFixture is an indexed repository whose files change only when a test
// says so. Editing a file and publishing it to the graph are separate steps.
type changeFixture struct {
	t      *testing.T
	s      *Server
	dir    string
	ctx    context.Context
	sqlite bool // keep the graph in a database file, as the daemon does
}

const (
	changeTargetSrc = "package p\n\nfunc Target(a int) int { return a }\n"
	changeUserSrc   = "package p\n\nfunc User() int { return Target(1) }\n"
	changeLoneSrc   = "package p\n\nfunc Lone(a int) int { return a }\n\nfunc Other() int { return 2 }\n"
)

func newChangeFixture(t *testing.T) *changeFixture { return newChangeFixtureOn(t, false) }

func newChangeFixtureOn(t *testing.T, sqlite bool) *changeFixture {
	t.Helper()
	dir := t.TempDir()
	f := &changeFixture{t: t, dir: dir, ctx: WithSessionID(context.Background(), "owner"), sqlite: sqlite}
	f.write("go.mod", "module example.test/p\n\ngo 1.24\n")
	f.write("target.go", changeTargetSrc)
	f.write("user.go", changeUserSrc)
	f.write("lone.go", changeLoneSrc)
	f.write("notes.md", "# Notes\n")
	mustGit(t, dir, "init", "-b", "main")
	mustGit(t, dir, "config", "core.autocrlf", "false")
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "commit", "-m", "base")
	f.index()
	return f
}

// index builds a new server over the files as they are.
func (f *changeFixture) index() {
	f.t.Helper()
	var g graph.Store = graph.New()
	if f.sqlite {
		store, err := store_sqlite.Open(filepath.Join(f.t.TempDir(), "graph.sqlite"))
		require.NoError(f.t, err)
		f.t.Cleanup(func() { _ = store.Close() })
		g = store
	}
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(f.dir)
	require.NoError(f.t, err)
	f.s = NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	f.s.RunAnalysis()
	f.t.Cleanup(f.s.DrainBackground)
}

func (f *changeFixture) write(rel, body string) {
	f.t.Helper()
	path := filepath.Join(f.dir, filepath.FromSlash(rel))
	require.NoError(f.t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(f.t, os.WriteFile(path, []byte(body), 0o600))
}

func (f *changeFixture) remove(rel string) {
	f.t.Helper()
	require.NoError(f.t, os.Remove(filepath.Join(f.dir, filepath.FromSlash(rel))))
}

func (f *changeFixture) publish(rels ...string) {
	f.t.Helper()
	paths := make([]string, len(rels))
	for i, rel := range rels {
		paths[i] = filepath.Join(f.dir, filepath.FromSlash(rel))
	}
	_, err := f.s.indexer.IncrementalReindexPaths(f.dir, paths)
	require.NoError(f.t, err)
}

func (f *changeFixture) begin(anchors changeAnchors) *changeReport {
	f.t.Helper()
	r, err := f.s.changeBegin(f.ctx, "test change", "", anchors)
	require.NoError(f.t, err)
	return r
}

func (f *changeFixture) finish(id string) *changeReport {
	f.t.Helper()
	r, err := f.s.changeFinish(f.ctx, id)
	require.NoError(f.t, err)
	return r
}

func (f *changeFixture) refresh(id string) *changeReport {
	f.t.Helper()
	r, err := f.s.changeRefresh(f.ctx, id, changeAnchors{})
	require.NoError(f.t, err)
	return r
}

func changeDump(r *changeReport) string {
	raw, _ := json.MarshalIndent(r, "", " ")
	return string(raw)
}

func changeCoverageOf(t *testing.T, r *changeReport, check string) changeCoverage {
	t.Helper()
	for _, c := range r.Coverage {
		if c.Check == check {
			return c
		}
	}
	require.Failf(t, "no coverage entry", "%s in %s", check, changeDump(r))
	return changeCoverage{}
}

func changeFileOf(t *testing.T, r *changeReport, path string) changeFile {
	t.Helper()
	for _, f := range r.Files {
		if f.Path == path {
			return f
		}
	}
	require.Failf(t, "file not reported", "%s in %s", path, changeDump(r))
	return changeFile{}
}

func requireChangeReason(t *testing.T, err error, reason changeErrorReason) {
	t.Helper()
	var refused *changeError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, reason, refused.Reason, "%v", err)
	require.NotEmpty(t, refused.Recovery)
}

// The first gate: "no callers" is an answer about the whole graph, so a caller
// added anywhere has to end it, and until the graph has read the file that adds
// it, the answer is partial.
func TestChangeSessionNewCallerInvalidatesCachedNegative(t *testing.T) {
	t.Run("memory", func(t *testing.T) { testChangeNewCaller(t, newChangeFixtureOn(t, false)) })
	t.Run("sqlite", func(t *testing.T) { testChangeNewCaller(t, newChangeFixtureOn(t, true)) })
}

func testChangeNewCaller(t *testing.T, f *changeFixture) {
	proposal := changeAnchors{Proposals: []changeProposalInput{{Symbol: "Lone", Signature: "func Lone(a int, b string) int"}}}
	r := f.begin(proposal)
	require.True(t, r.Complete, changeDump(r))
	require.False(t, r.Closed)
	require.Empty(t, r.Planned.Direct)
	require.Equal(t, changeCompatible, r.Proposals[0].Check.State)
	require.Equal(t, 0, r.Proposals[0].Check.Callers)

	r = f.refresh(r.ID)
	require.True(t, r.Complete, changeDump(r))
	require.Equal(t, 0, r.Work.Walks, "nothing changed, so the negative is reused")
	require.Equal(t, 0, r.Work.Verified)
	require.Equal(t, 1, r.Work.VerifiedReused)

	// The new caller is on disk only.
	f.write("newcaller.go", "package p\n\nfunc NewCaller() int { return Lone(1) }\n")
	for range 2 {
		r = f.refresh(r.ID)
		require.False(t, r.Complete, changeDump(r))
		require.NotEqual(t, verdictAllow, r.Verdict)
		require.NotEqual(t, changeCompatible, r.Proposals[0].Check.State)
		require.False(t, r.Proposals[0].Check.Complete)
		relations := changeCoverageOf(t, r, "relations")
		require.Equal(t, changePending, relations.State)
		require.True(t, relations.WaitingHelps)
		require.Contains(t, relations.Items, "newcaller.go")
		require.Zero(t, r.Work.WalksReused, "a stale negative must not be reused")
		require.Zero(t, r.Work.VerifiedReused)
	}
	r = f.finish(r.ID)
	require.False(t, r.Closed, "pending relations never close a record")

	f.publish("newcaller.go")
	r = f.refresh(r.ID)
	require.Len(t, r.Planned.Direct, 1, changeDump(r))
	require.Equal(t, "NewCaller", r.Planned.Direct[0].Name)
	require.Equal(t, changeIncompatible, r.Proposals[0].Check.State)
	require.Equal(t, 1, r.Proposals[0].Check.Callers)
	require.Positive(t, r.Work.Walks)
}

// The same gate for an edit of a tracked file that was clean at begin.
func TestChangeSessionNewCallerInTrackedFile(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{Symbols: []string{"Lone"}})
	require.True(t, r.Complete, changeDump(r))
	f.write("user.go", "package p\n\nfunc User() int { return Target(1) + Lone(2) }\n")
	r = f.finish(r.ID)
	require.False(t, r.Complete)
	require.Contains(t, changeCoverageOf(t, r, "relations").Items, "user.go")
	f.publish("user.go")
	r = f.finish(r.ID)
	require.True(t, r.Complete, changeDump(r))
	require.True(t, r.Closed)
	require.Len(t, r.Planned.Direct, 1)
	require.Equal(t, "unexpected", changeFileOf(t, r, "user.go").Plan)
	require.Equal(t, "untouched", r.Targets[0].Status)
}

func TestChangeSessionProposalOutcome(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{Proposals: []changeProposalInput{{Symbol: "Target", Signature: "func Target(a int, b string) int"}}})
	require.Equal(t, changeIncompatible, r.Proposals[0].Check.State, changeDump(r))
	require.Equal(t, verdictWarn, r.Verdict)
	require.Empty(t, r.Proposals[0].Outcome)

	f.write("target.go", "package p\n\nfunc Target(a int, b string) int { return a }\n")
	f.publish("target.go")
	r = f.refresh(r.ID)
	p := r.Proposals[0]
	require.Equal(t, "matches", p.Outcome, changeDump(r))
	require.Len(t, p.Untouched, 1, "the caller predicted to break has not been edited")
	require.Equal(t, "edited", r.Targets[0].Status)
	require.Equal(t, "in_plan", changeFileOf(t, r, "target.go").Plan)

	// The graph knows that User still calls Target, not with what arguments.
	f.write("user.go", "package p\n\nfunc User() int { return Target(1, \"x\") }\n")
	f.publish("user.go")
	r = f.finish(r.ID)
	require.Empty(t, r.Proposals[0].Untouched, changeDump(r))
	require.Len(t, r.Proposals[0].Unconfirmed, 1)
	require.Equal(t, "affected", changeFileOf(t, r, "user.go").Plan)
	require.False(t, r.Complete)
	require.True(t, r.Closed, changeDump(r))

	again := f.finish(r.ID)
	require.True(t, again.Saved)
	require.Equal(t, r.Revision, again.Revision)
	require.Equal(t, r.ObservedAt.UnixNano(), again.ObservedAt.UnixNano())
}

// A conflict predicted in a file that changes for another reason stays open
// until the graph shows that it is gone.
func TestChangeSessionConflictInEditedFile(t *testing.T) {
	proposal := changeAnchors{Proposals: []changeProposalInput{{Symbol: "Target", Signature: "func Target(a int, b string) int"}}}
	for name, tc := range map[string]struct {
		edit func(*changeFixture) []string
		open int
	}{
		"unrelated edit": {func(f *changeFixture) []string {
			f.write("user.go", changeUserSrc+"\nfunc Unrelated() {}\n")
			return []string{"user.go"}
		}, 1},
		"caller moved": {func(f *changeFixture) []string {
			f.remove("user.go")
			f.write("moved.go", changeUserSrc)
			return []string{"user.go", "moved.go"}
		}, 1},
		"call removed": {func(f *changeFixture) []string {
			f.write("user.go", "package p\n\nfunc User() int { return 1 }\n")
			return []string{"user.go"}
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newChangeFixture(t)
			r := f.begin(proposal)
			f.write("target.go", "package p\n\nfunc Target(a int, b string) int { return a }\n")
			f.publish(append(tc.edit(f), "target.go")...)
			r = f.finish(r.ID)
			require.Empty(t, r.Proposals[0].Untouched, changeDump(r))
			require.Len(t, r.Proposals[0].Unconfirmed, tc.open, changeDump(r))
			require.True(t, r.Closed, changeDump(r))
			proposals := changeCoverageOf(t, r, "proposals")
			if tc.open == 0 {
				require.Equal(t, changeCovered, proposals.State)
				require.True(t, r.Complete, changeDump(r))
				return
			}
			require.Equal(t, changeUnsure, proposals.State)
			require.True(t, proposals.Final)
			require.False(t, r.Complete)
			require.Equal(t, verdictWarn, r.Verdict)
		})
	}
}

func TestChangeSiteFixed(t *testing.T) {
	method := func(id, signature string) *graph.Node {
		return &graph.Node{ID: id, Name: "Do", Kind: graph.KindMethod, FilePath: "a.go", Language: "go",
			Meta: map[string]any{"signature": signature}}
	}
	g := graph.New()
	declaration := method("a.go::A.Do", "func (a *A) Do(x int)")
	g.AddNode(declaration)
	g.AddNode(method("a.go::Same.Do", "func (s Same) Do(y int)"))
	g.AddNode(method("a.go::Old.Do", "func (o *Old) Do()"))
	g.AddNode(method("a.go::Unread.Do", ""))
	for _, caller := range []string{"Linked", "Unlinked", "Dropped"} {
		g.AddNode(&graph.Node{ID: "a.go::" + caller, Name: caller, Kind: graph.KindFunction, FilePath: "a.go", Language: "go"})
	}
	g.AddEdge(&graph.Edge{From: "a.go::Linked", To: declaration.ID, Kind: graph.EdgeCalls})
	g.AddEdge(&graph.Edge{From: "a.go::Unlinked", To: graph.UnresolvedMarker + "*.Do", Kind: graph.EdgeCalls})
	for _, tc := range []struct {
		kind, id string
		want     bool
	}{
		{"interface_violation", "a.go::Same.Do", true},
		{"interface_violation", "a.go::Old.Do", false},
		{"interface_violation", "a.go::Unread.Do", false},
		{"receiver_change", declaration.ID, false},
		{"caller_mismatch", "a.go::Linked", false},
		{"caller_mismatch", "a.go::Unlinked", false},
		{"removed_param", "a.go::Dropped", true},
		{"removed_param", "a.go::Deleted", true},
		// These moved here from b.go.
		{"interface_violation", "b.go::Same.Do", true},
		{"interface_violation", "b.go::Old.Do", false},
		{"interface_violation", "b.go::Deleted.Do", true},
		{"caller_mismatch", "b.go::Linked", false},
		{"caller_mismatch", "b.go::Unlinked_L7", false},
		{"caller_mismatch", "b.go::Dropped", true},
	} {
		name := changeIDLine.ReplaceAllString(tc.id[strings.LastIndexAny(tc.id, ":.")+1:], "")
		site := analysis.ContractViolation{Kind: tc.kind, SymbolID: tc.id, Name: name}
		require.Equal(t, tc.want, changeSiteFixed(g, declaration, site), "%s %s", tc.kind, tc.id)
	}
}

// A missing signature is not one without parameters, with callers or without.
func TestChangeSessionUnknownSignatureIsUnverified(t *testing.T) {
	f := newChangeFixture(t)
	for _, name := range []string{"Target", "Lone"} {
		work := changeWork{}
		check := f.s.changeCheckFor(f.ctx, f.s.readerFor(f.ctx), f.s.resolveNameToIDs(f.ctx, name)[0], "func "+name+"(a int, b int) int",
			analysis.SignatureUnknown, changeWitness{Known: true}, true, nil, &work)
		require.Equal(t, changeUnverified, check.State, name)
		require.Empty(t, check.Sites)
		require.False(t, check.Complete)
	}
}

func TestChangeSessionFieldIsUnsupported(t *testing.T) {
	f := newChangeFixture(t)
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a.go::T.Size", Kind: graph.KindField, Name: "Size", Language: "go"})
	work := changeWork{}
	check := f.s.changeCheckFor(f.ctx, g, "a.go::T.Size", "Size int64", analysis.SignatureUnknown, changeWitness{Known: true}, true, nil, &work)
	require.Equal(t, changeUnverified, check.State)
	require.Contains(t, check.Detail, "does not support field symbols")
	require.False(t, check.Complete)
	require.Zero(t, work.Verified)
}

// A file over the read limit is told apart by size and time, and does not keep
// a record from starting.
func TestChangeSessionLargeFile(t *testing.T) {
	f := newChangeFixture(t)
	f.write("big.dat", "x")
	big := filepath.Join(f.dir, "big.dat")
	require.NoError(t, os.Truncate(big, changeMaxFileBytes+1))
	r := f.begin(changeAnchors{})
	r = f.refresh(r.ID)
	require.Equal(t, changeClassPreExisting, changeFileOf(t, r, "big.dat").Class, changeDump(r))
	when := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(big, when, when))
	r = f.refresh(r.ID)
	require.Equal(t, changeClassMixed, changeFileOf(t, r, "big.dat").Class, changeDump(r))
}

// Only the embedded stdio server has a session without an id.
func TestChangeSessionNeedsSession(t *testing.T) {
	f := newChangeFixture(t)
	unnamed := context.Background()
	for name, call := range map[string]func() error{
		"begin":    func() error { _, err := f.s.changeBegin(unnamed, "x", "", changeAnchors{}); return err },
		"validate": func() error { _, err := f.s.changeValidate(unnamed, "", "all", ""); return err },
		"finish":   func() error { _, err := f.s.changeFinish(unnamed, "cs_1"); return err },
		"status":   func() error { _, err := f.s.changeStatus(unnamed, "cs_1"); return err },
		"list":     func() error { _, err := f.s.changeList(unnamed); return err },
		"discard":  func() error { return f.s.changeDiscard(unnamed, "cs_1") },
	} {
		t.Run(name, func(t *testing.T) { requireChangeReason(t, call(), changeNoSession) })
	}
	stdio := withEmbeddedStdio(unnamed)
	r, err := f.s.changeBegin(stdio, "x", "", changeAnchors{})
	require.NoError(t, err)
	require.NoError(t, f.s.changeDiscard(stdio, r.ID))
}

// Signature evidence belongs to one declaration and survives an unrelated edit;
// relation evidence does not.
func TestChangeSessionReusesLocalEvidence(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{Proposals: []changeProposalInput{{Symbol: "Lone", Signature: "func Lone(a int, b int) int"}}})
	require.Equal(t, 1, r.Work.Signatures)
	f.write("user.go", changeUserSrc+"\nfunc Unrelated() {}\n")
	f.publish("user.go")
	r = f.refresh(r.ID)
	require.Equal(t, 1, r.Work.SignaturesReused, changeDump(r))
	require.Zero(t, r.Work.Signatures)
	require.Positive(t, r.Work.Walks)
	require.Zero(t, r.Work.VerifiedReused)
}

func TestChangeSessionDirtyBeforeBegin(t *testing.T) {
	f := newChangeFixture(t)
	f.write("target.go", changeTargetSrc+"\nfunc Before() {}\n")
	f.write("lone.go", changeLoneSrc+"\nfunc Before2() {}\n")
	f.write("old.txt", "untracked before\n")
	f.publish("target.go", "lone.go", "old.txt")
	r := f.begin(changeAnchors{Symbols: []string{"Target"}})
	require.Equal(t, changeClassPreExisting, changeFileOf(t, r, "target.go").Class)
	require.Empty(t, r.Symbols)

	r = f.finish(r.ID)
	require.True(t, r.Closed, changeDump(r))
	require.Empty(t, r.Symbols, "nothing changed since begin")
	require.Equal(t, changeClassPreExisting, changeFileOf(t, r, "old.txt").Class)

	r = f.begin(changeAnchors{Symbols: []string{"Target"}})
	f.write("target.go", changeTargetSrc+"\nfunc Before() {}\n\nfunc After() {}\n")
	f.write("user.go", changeUserSrc+"\nfunc Fresh() {}\n")
	f.publish("target.go", "user.go")
	r = f.finish(r.ID)
	require.Equal(t, changeClassMixed, changeFileOf(t, r, "target.go").Class, changeDump(r))
	require.Equal(t, changeClassNew, changeFileOf(t, r, "user.go").Class)
	require.Equal(t, changeClassPreExisting, changeFileOf(t, r, "lone.go").Class)
	names := changeSymbolNames(r)
	require.Contains(t, names, "Target", "a mixed file is covered whole")
	require.Contains(t, names, "Fresh")
	require.NotContains(t, names, "Before2")
	old := changeCoverageOf(t, r, "removed_declarations")
	require.Equal(t, changeUnsure, old.State, "the version of begin was not kept")
	require.Equal(t, []string{"target.go"}, old.Items)
	require.False(t, r.Complete)
	require.True(t, r.Closed, "no later call can close this gap: %s", changeDump(r))
}

// tryChangeGit is mustGit for a command that is expected to fail.
func tryChangeGit(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t.test"}, args...)...)
	return cmd.Run()
}

func changeSymbolNames(r *changeReport) []string {
	var names []string
	for _, symbol := range r.Symbols {
		names = append(names, symbol.Name)
	}
	return names
}

func TestChangeSessionRevertAndRemove(t *testing.T) {
	f := newChangeFixture(t)
	f.write("target.go", changeTargetSrc+"\nfunc Before() {}\n")
	f.write("scratch.txt", "x\n")
	f.publish("target.go")
	r := f.begin(changeAnchors{})

	f.write("target.go", changeTargetSrc)
	f.publish("target.go")
	f.remove("scratch.txt")
	r = f.refresh(r.ID)
	require.Equal(t, changeClassRestored, changeFileOf(t, r, "target.go").Class, changeDump(r))
	require.Equal(t, changeClassRemoved, changeFileOf(t, r, "scratch.txt").Class)

	// Undoing the undo leaves nothing changed since begin.
	f.write("target.go", changeTargetSrc+"\nfunc Before() {}\n")
	f.write("scratch.txt", "x\n")
	f.publish("target.go", "scratch.txt")
	r = f.finish(r.ID)
	require.Equal(t, changeClassPreExisting, changeFileOf(t, r, "target.go").Class)
	require.Equal(t, changeClassPreExisting, changeFileOf(t, r, "scratch.txt").Class)
	require.True(t, r.Closed, changeDump(r))

	// An edit undone before finish is no change at all.
	r = f.begin(changeAnchors{Symbols: []string{"Lone"}})
	f.write("lone.go", changeLoneSrc+"\nfunc Gone() {}\n")
	f.write("lone.go", changeLoneSrc)
	r = f.finish(r.ID)
	require.True(t, r.Closed, changeDump(r))
	require.Empty(t, r.Symbols)
}

func TestChangeSessionIgnoredFileIsNotRestored(t *testing.T) {
	f := newChangeFixture(t)
	f.write("scratch.txt", "x\n")
	r := f.begin(changeAnchors{})
	f.write(".git/info/exclude", "scratch.txt\n")
	r = f.finish(r.ID)
	require.Equal(t, changeClassPreExisting, changeFileOf(t, r, "scratch.txt").Class)
}

func TestChangeSessionStaging(t *testing.T) {
	f := newChangeFixture(t)
	f.write("target.go", changeTargetSrc+"\nfunc Before() {}\n")
	f.write("fresh.go", "package p\n\nfunc InFresh() {}\n")
	f.publish("target.go", "fresh.go")
	r := f.begin(changeAnchors{})
	was := r.Observation
	mustGit(t, f.dir, "add", ".")
	r = f.refresh(r.ID)
	require.Equal(t, was, r.Observation, "staging moves no content")
	require.Equal(t, changeClassPreExisting, changeFileOf(t, r, "fresh.go").Class)
	mustGit(t, f.dir, "reset")
	r = f.finish(r.ID)
	require.Equal(t, was, r.Observation)
	require.True(t, r.Closed, changeDump(r))
}

func TestChangeSessionRenameAndDelete(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{Symbols: []string{"Target"}})
	f.remove("target.go")
	f.write("moved.go", changeTargetSrc)
	mustGit(t, f.dir, "add", "-A")
	f.remove("lone.go")

	pending := f.finish(r.ID)
	require.False(t, pending.Complete)
	require.Contains(t, changeCoverageOf(t, pending, "relations").Items, "lone.go", changeDump(pending))

	f.publish("target.go", "moved.go", "lone.go")
	r = f.finish(r.ID)
	require.Equal(t, "missing", r.Targets[0].Status, changeDump(r))
	require.Equal(t, changeClassNew, changeFileOf(t, r, "moved.go").Class)
	require.Equal(t, "deleted", changeFileOf(t, r, "lone.go").Kind)
	var removed []string
	for _, symbol := range r.Removed {
		removed = append(removed, symbol.Name)
	}
	require.ElementsMatch(t, []string{"Lone", "Other"}, removed, "the moved declaration still exists")
	require.False(t, r.Complete, "who used a removed declaration cannot be looked up")
	require.True(t, changeCoverageOf(t, r, "removed_declarations").Final)
	require.Equal(t, verdictWarn, r.Verdict)
	require.True(t, r.Closed, changeDump(r))
}

// Deleting one function from a file leaves nothing of it in the new graph.
func TestChangeSessionReportsRemovedDeclaration(t *testing.T) {
	f := newChangeFixture(t)
	f.write("lone.go", "package p\n\nfunc Other() int { return 2 }\n")
	f.publish("lone.go")
	r, err := f.s.changeValidate(f.ctx, "", "unstaged", "")
	require.NoError(t, err)
	require.Len(t, r.Removed, 1, changeDump(r))
	require.Equal(t, "Lone", r.Removed[0].Name)
	require.False(t, r.Complete)
	require.True(t, r.Closed)
}

// Methods are told apart by their type, and a declaration that only moved to
// another line, which can be part of its id, is still the same one.
func TestChangeSessionRemovedMethodOfAnotherType(t *testing.T) {
	f := newChangeFixture(t)
	const types = "type A struct{}\n\ntype B struct{}\n\nfunc init() {}\n\nfunc init() {}\n\n"
	f.write("types.go", "package p\n\n"+types+"func (A) String() string { return \"a\" }\n")
	mustGit(t, f.dir, "add", "types.go")
	mustGit(t, f.dir, "commit", "-m", "types")
	f.write("types.go", "package p\n\n// Moves every line.\n\n"+types+"func (B) String() string { return \"b\" }\n")
	f.publish("types.go")
	r, err := f.s.changeValidate(f.ctx, "", "all", "")
	require.NoError(t, err)
	require.Len(t, r.Removed, 1, changeDump(r))
	require.True(t, strings.HasSuffix(r.Removed[0].ID, "A.String"), r.Removed[0].ID)
}

func TestChangeSessionNoSymbols(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{})
	f.write("notes.md", "# Notes\n\nMore.\n")
	f.write("data.bin", "\x00\x01\x02")
	f.publish("notes.md")
	r = f.finish(r.ID)
	require.Equal(t, changeClassNew, changeFileOf(t, r, "notes.md").Class)
	require.Equal(t, changeClassNew, changeFileOf(t, r, "data.bin").Class)
	require.True(t, r.Closed, changeDump(r))
}

func TestChangeSessionHeadChanged(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{Symbols: []string{"Target"}})
	mustGit(t, f.dir, "commit", "--allow-empty", "-m", "next")
	_, err := f.s.changeFinish(f.ctx, r.ID)
	requireChangeReason(t, err, changeHeadMoved)
	saved, err := f.s.changeStatus(f.ctx, r.ID)
	require.NoError(t, err)
	require.True(t, saved.Saved)
	require.Equal(t, r.Revision, saved.Revision, "a refused call leaves the last report")
}

func TestChangeSessionMovedRefs(t *testing.T) {
	f := newChangeFixture(t)
	mustGit(t, f.dir, "branch", "base")
	mustGit(t, f.dir, "switch", "-c", "work")
	f.write("lone.go", changeLoneSrc+"\nfunc Added() {}\n")
	mustGit(t, f.dir, "commit", "-am", "work")
	r, err := f.s.changeValidate(f.ctx, "", "compare", "base")
	require.NoError(t, err)
	require.False(t, r.Complete, "the graph has not read the commit")

	// The base branch advances; its merge base with HEAD stays.
	mustGit(t, f.dir, "switch", "base")
	mustGit(t, f.dir, "commit", "--allow-empty", "-m", "elsewhere")
	mustGit(t, f.dir, "switch", "work")
	f.publish("lone.go")
	done := f.finish(r.ID)
	require.Equal(t, r.Observation, done.Observation)
	require.True(t, done.Closed, changeDump(done))
	require.Contains(t, changeSymbolNames(done), "Added")

	r, err = f.s.changeValidate(f.ctx, "", "compare", "base")
	require.NoError(t, err)
	require.True(t, r.Closed)

	// A base ref that takes HEAD's commits selects another diff.
	f.write("user.go", changeUserSrc+"\nfunc Late() {}\n")
	open, err := f.s.changeValidate(f.ctx, "", "compare", "base")
	require.NoError(t, err)
	require.False(t, open.Complete, "a dirty file may hold a caller")
	mustGit(t, f.dir, "branch", "-f", "base", "work")
	_, err = f.s.changeFinish(f.ctx, open.ID)
	requireChangeReason(t, err, changeInputsMoved)
}

func TestChangeSessionValidateScopes(t *testing.T) {
	f := newChangeFixture(t)
	f.write("lone.go", changeLoneSrc+"\nfunc Staged() {}\n")
	mustGit(t, f.dir, "add", "lone.go")
	f.write("fresh.go", "package p\n\nfunc InFresh() int { return Lone(1) }\n")
	f.publish("lone.go", "fresh.go")
	staged, err := f.s.changeValidate(f.ctx, "", "staged", "")
	require.NoError(t, err)
	require.True(t, staged.Closed, changeDump(staged))
	require.Equal(t, []string{"Staged"}, changeSymbolNames(staged))
	require.Empty(t, changeFileOf(t, staged, "lone.go").Class, "a diff says nothing about when")

	all, err := f.s.changeValidate(f.ctx, "", "all", "")
	require.NoError(t, err)
	require.True(t, changeFileOf(t, all, "fresh.go").Untracked)
	require.Contains(t, changeSymbolNames(all), "InFresh")

	// The working copy moves on from the staged content.
	f.write("lone.go", changeLoneSrc+"\nfunc Staged() {}\n\nfunc Later() {}\n")
	f.publish("lone.go")
	staged, err = f.s.changeValidate(f.ctx, "", "staged", "")
	require.NoError(t, err)
	require.False(t, staged.Complete)
	require.Equal(t, changeUnsure, changeCoverageOf(t, staged, "selected_content").State)

	for _, bad := range [][2]string{{"", ""}, {"compare", ""}, {"staged", "main"}, {"files", ""}} {
		_, err := f.s.changeValidate(f.ctx, "", bad[0], bad[1])
		requireChangeReason(t, err, changeInvalid)
	}
}

func TestChangeSessionDiffContinuationNeedsSameDiff(t *testing.T) {
	f := newChangeFixture(t)
	f.write("lone.go", changeLoneSrc+"\nfunc Added() {}\n")
	r, err := f.s.changeValidate(f.ctx, "", "unstaged", "")
	require.NoError(t, err)
	require.False(t, r.Closed)
	f.write("lone.go", changeLoneSrc+"\nfunc Different() {}\n")
	_, err = f.s.changeFinish(f.ctx, r.ID)
	requireChangeReason(t, err, changeInputsMoved)
	_, err = f.s.changeRefresh(f.ctx, r.ID, changeAnchors{})
	requireChangeReason(t, err, changeInvalid)
}

// Staging part of a file changes what an unstaged diff compares with, though
// the file itself stays as it is.
func TestChangeSessionPartialStagingIsAnotherDiff(t *testing.T) {
	f := newChangeFixture(t)
	f.write("lone.go", changeLoneSrc+"\nfunc First() {}\n\nfunc Second() {}\n")
	r, err := f.s.changeValidate(f.ctx, "", "unstaged", "")
	require.NoError(t, err)
	require.False(t, r.Closed)
	f.write("lone.go", changeLoneSrc+"\nfunc First() {}\n")
	mustGit(t, f.dir, "add", "lone.go")
	f.write("lone.go", changeLoneSrc+"\nfunc First() {}\n\nfunc Second() {}\n")
	_, err = f.s.changeFinish(f.ctx, r.ID)
	requireChangeReason(t, err, changeInputsMoved)
}

// A file that only left the index is compared like a tracked one.
func TestChangeSessionRemovedFromIndexOnly(t *testing.T) {
	f := newChangeFixture(t)
	mustGit(t, f.dir, "rm", "--cached", "lone.go")
	f.write("lone.go", "package p\n\nfunc Other() int { return 2 }\n")
	f.publish("lone.go")
	r, err := f.s.changeValidate(f.ctx, "", "all", "")
	require.NoError(t, err)
	require.Equal(t, []string{"Other"}, changeSymbolNames(r))
	require.Len(t, r.Removed, 1, changeDump(r))
	require.Equal(t, "Lone", r.Removed[0].Name)
}

// A conflicted file has no staged version to validate. Its bytes on disk are
// still content like any other, which is all a planned change compares.
func TestChangeSessionMergeConflict(t *testing.T) {
	f := newChangeFixture(t)
	mustGit(t, f.dir, "switch", "-c", "other")
	f.write("lone.go", strings.Replace(changeLoneSrc, "return a", "return a + 1", 1))
	mustGit(t, f.dir, "commit", "-am", "other")
	mustGit(t, f.dir, "switch", "main")
	f.write("lone.go", strings.Replace(changeLoneSrc, "return a", "return a + 2", 1))
	mustGit(t, f.dir, "commit", "-am", "main")
	require.Error(t, tryChangeGit(f.dir, "merge", "other"))
	for _, scope := range []string{"staged", "unstaged"} {
		r, err := f.s.changeValidate(f.ctx, "", scope, "")
		require.NoError(t, err)
		require.False(t, r.Complete)
		detection := changeCoverageOf(t, r, "detection")
		require.Equal(t, changeUnsure, detection.State)
		require.Equal(t, []string{"lone.go"}, detection.Items)
	}
	r := f.begin(changeAnchors{})
	f.write("lone.go", changeLoneSrc)
	r = f.refresh(r.ID)
	require.Equal(t, changeClassMixed, changeFileOf(t, r, "lone.go").Class, changeDump(r))
}

// Later edits cannot be told from files that were unreadable at the start.
func TestChangeSessionRefusesUnprovenBaseline(t *testing.T) {
	f := newChangeFixture(t)
	mustGit(t, f.dir, "init", "nested")
	mustGit(t, filepath.Join(f.dir, "nested"), "commit", "--allow-empty", "-m", "nested")
	mustGit(t, f.dir, "add", "nested")
	_, err := f.s.changeBegin(f.ctx, "x", "", changeAnchors{})
	requireChangeReason(t, err, changeBaselineUnsure)
	require.ErrorContains(t, err, "nested")
	require.Empty(t, f.s.changes.owners, "a refused begin leaves no record")
	require.Zero(t, f.s.changes.bytes)
}

func TestChangeSessionUnresolvedTargets(t *testing.T) {
	f := newChangeFixture(t)
	f.write("sub/dup.go", "package sub\n\nfunc Lone() {}\n")
	f.publish("sub/dup.go")
	r := f.begin(changeAnchors{Symbols: []string{"Lone", "NoSuchThing"}})
	require.False(t, r.Complete)
	require.Len(t, r.Targets, 2)
	require.Empty(t, r.Targets[0].ID)
	require.Len(t, r.Targets[0].Candidates, 2, changeDump(r))
	require.NotEmpty(t, r.Targets[1].Problem)
	require.Contains(t, r.NextAction, "refresh")
	id := r.Targets[0].Candidates[0]
	r, err := f.s.changeRefresh(f.ctx, r.ID, changeAnchors{Symbols: []string{id}})
	require.NoError(t, err)
	require.Equal(t, id, r.Targets[0].ID)
	require.Equal(t, changeCovered, changeCoverageOf(t, r, "targets").State)

	for _, bad := range []changeAnchors{
		{File: "lone.go", Symbols: []string{"Lone"}},
		{Symbols: []string{" "}},
		{Proposals: []changeProposalInput{{Symbol: "Target"}}},
		{Proposals: []changeProposalInput{{Symbol: "Target", Signature: "func Target()"}, {Symbol: "Target", Signature: "func Target(a int)"}}},
	} {
		_, err := f.s.changeBegin(f.ctx, "x", "", bad)
		requireChangeReason(t, err, changeInvalid)
	}
	_, err = f.s.changeBegin(f.ctx, "  ", "", changeAnchors{})
	requireChangeReason(t, err, changeInvalid)
}

func TestChangeSessionFileAnchor(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{File: "lone.go"})
	require.Len(t, r.Targets, 2, changeDump(r))
	require.Equal(t, "lone.go", r.Targets[0].File)
}

// A record never survives its server, its session, its checkout or its scope.
func TestChangeSessionLifetime(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{Symbols: []string{"Target"}})

	other := WithSessionID(context.Background(), "someone else")
	_, err := f.s.changeStatus(other, r.ID)
	require.Equal(t, errChangeUnknown, err, "a foreign id answers like one that never was")
	_, err = f.s.changeFinish(other, r.ID)
	require.Equal(t, errChangeUnknown, err)
	require.Equal(t, errChangeUnknown, f.s.changeDiscard(other, r.ID))

	list, err := f.s.changeList(f.ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, r.ID, list[0].ID)

	f.s.ReleaseSession("owner")
	_, err = f.s.changeStatus(f.ctx, r.ID)
	require.Equal(t, errChangeUnknown, err)

	r = f.begin(changeAnchors{})
	require.NoError(t, f.s.changeDiscard(f.ctx, r.ID))
	_, err = f.s.changeFinish(f.ctx, r.ID)
	require.Equal(t, errChangeUnknown, err)

	r = f.begin(changeAnchors{})
	old := f.s
	f.index()
	_, err = f.s.changeFinish(f.ctx, r.ID)
	require.Equal(t, errChangeUnknown, err, "records do not outlive the server")
	old.DrainBackground()
	require.Zero(t, old.changes.bytes)
	_, err = old.changeFinish(f.ctx, r.ID)
	require.Equal(t, errChangeClosing, err)
}

func TestChangeSessionReplacedCheckout(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{})
	snapshot, err := f.s.changes.read("owner", r.ID)
	require.NoError(t, err)
	st, err := decodeChangeState(snapshot.state)
	require.NoError(t, err)
	require.NoError(t, f.s.rebindChange(f.ctx, st.Binding))

	for name, change := range map[string]func(*changeBinding){
		"root":        func(b *changeBinding) { b.Root = filepath.Join(f.dir, "elsewhere") },
		"root file":   func(b *changeBinding) { b.RootID += "x" },
		"git dir":     func(b *changeBinding) { b.GitDirID += "x" },
		"checkout":    func(b *changeBinding) { b.CheckoutID = "another" },
		"incarnation": func(b *changeBinding) { b.Incarnation = "another" },
		"workspace":   func(b *changeBinding) { b.Workspace = "another" },
	} {
		t.Run(name, func(t *testing.T) {
			b := st.Binding
			change(&b)
			requireChangeReason(t, f.s.rebindChange(f.ctx, b), changeWrongCheckout)
		})
	}
	// Replacing .git replaces the repository, even at the same path.
	require.NoError(t, os.Rename(filepath.Join(f.dir, ".git"), filepath.Join(t.TempDir(), "old")))
	mustGit(t, f.dir, "init", "-b", "main")
	mustGit(t, f.dir, "add", "-A")
	mustGit(t, f.dir, "commit", "-m", "another history")
	_, err = f.s.changeFinish(f.ctx, r.ID)
	require.Error(t, err)
	if st.Binding.GitDirID != "" {
		requireChangeReason(t, err, changeWrongCheckout)
	}
}

// What a record holds is its encoded state, and that names files by digest.
func TestChangeSessionRetainsNoSource(t *testing.T) {
	f := newChangeFixture(t)
	const secret = "bodyOnlyMarker"
	f.write("lone.go", "package p\n\nfunc Lone(a int) string {\n\treturn \""+secret+"\"\n}\n")
	f.write("untracked.go", "package p\n\nfunc Fresh() string { return \""+secret+"\" }\n")
	f.publish("lone.go", "untracked.go")
	r := f.begin(changeAnchors{Symbols: []string{"Lone"}})
	f.write("user.go", "package p\n\nfunc User() int { return Target(len(\""+secret+"\")) }\n")
	f.publish("user.go")
	r = f.refresh(r.ID)
	snapshot, err := f.s.changes.read("owner", r.ID)
	require.NoError(t, err)
	require.Contains(t, string(snapshot.state), "lone.go")
	require.NotContains(t, string(snapshot.state), secret)
	require.Nil(t, f.s.changes.owners["owner"][r.ID].op)
}

// A record made in one workspace is of no use to a session that has moved to
// another, and the refusal names nothing of it. Discarding still works.
func TestChangeSessionLostScope(t *testing.T) {
	body := "package main\n\nfunc Target() {}\n\nfunc main() { Target() }\n"
	srv, paths := newAnalyzeServer(t, true,
		analyzeRepoSpec{name: "repo-a", workspace: "ws-a", body: body},
		analyzeRepoSpec{name: "repo-b", workspace: "ws-b", body: body})
	t.Cleanup(srv.DrainBackground)
	for _, dir := range paths {
		mustGit(t, dir, "init", "-b", "main")
		mustGit(t, dir, "add", ".")
		mustGit(t, dir, "commit", "-m", "base")
	}
	session := WithSessionID(context.Background(), "owner")
	inA, inB := WithSessionCWD(session, paths["repo-a"]), WithSessionCWD(session, paths["repo-b"])
	require.NotEqual(t, srv.changeScope(inA), srv.changeScope(inB), "evidence is not shared between scopes")
	r, err := srv.changeBegin(inA, "x", "", changeAnchors{Symbols: []string{"Target"}})
	require.NoError(t, err)
	require.False(t, r.Complete, "relations between repositories are not resolved yet")
	require.Equal(t, changePending, changeCoverageOf(t, r, "publication").State)
	srv.multiIndexer.CompleteStartupRelations()
	r, err = srv.changeRefresh(inA, r.ID, changeAnchors{})
	require.NoError(t, err)
	require.True(t, r.Complete, changeDump(r))
	require.Equal(t, "repo-a/main.go::Target", r.Targets[0].ID)
	require.Equal(t, "main.go", r.Targets[0].File)

	for name, call := range map[string]func() error{
		"status":  func() error { _, err := srv.changeStatus(inB, r.ID); return err },
		"refresh": func() error { _, err := srv.changeRefresh(inB, r.ID, changeAnchors{}); return err },
		"finish":  func() error { _, err := srv.changeFinish(inB, r.ID); return err },
	} {
		t.Run(name, func(t *testing.T) {
			err := call()
			requireChangeReason(t, err, changeOutOfScope)
			require.NotContains(t, err.Error(), "repo-a")
		})
	}
	list, err := srv.changeList(inB)
	require.NoError(t, err)
	require.Empty(t, list)
	_, err = srv.changeBegin(inB, "x", "repo-a", changeAnchors{})
	requireChangeReason(t, err, changeInvalid)

	r, err = srv.changeFinish(inA, r.ID)
	require.NoError(t, err)
	require.True(t, r.Closed, changeDump(r))
	require.NoError(t, srv.changeDiscard(inB, r.ID))
}

// Unsaved buffers and committed trees are not the working copy a diff reads.
func TestChangeSessionNeedsPlainWorkingCopy(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{})
	buffers := withOverlayRequestSnapshot(f.ctx, &overlayRequestSnapshot{sessionID: "owner",
		files: []daemon.OverlayFile{{Path: filepath.Join(f.dir, "lone.go"), Content: "package p\n"}}})
	_, err := f.s.changeBegin(buffers, "x", "", changeAnchors{})
	requireChangeReason(t, err, changeNoWorkingCopy)
	_, err = f.s.changeFinish(buffers, r.ID)
	requireChangeReason(t, err, changeNoWorkingCopy)
}

// While the selected checkout has no published graph, the base graph must not
// answer for it: the files are reported and nothing else is claimed.
func TestChangeSessionPendingCheckout(t *testing.T) {
	stack := newViewStack(t)
	root := stack.worktreeRoot
	require.NoError(t, os.MkdirAll(root, 0o755))
	path := filepath.Join(root, "edit.go")
	require.NoError(t, os.WriteFile(path, []byte("package sample\n\nfunc Before() {}\n"), 0o600))
	mustGit(t, root, "init")
	mustGit(t, root, "add", ".")
	mustGit(t, root, "commit", "-m", "baseline")
	require.NoError(t, os.WriteFile(path, []byte("package sample\n\nfunc After() {}\n"), 0o600))

	at := func(checkout, incarnation string) (context.Context, *pendingDetectReader) {
		reader := &pendingDetectReader{}
		ctx := WithSessionCWD(WithSessionID(context.Background(), "owner"), stack.repoRoot)
		ctx = withCheckoutControl(ctx, &checkoutControlScope{RepoPrefix: "repo", CheckoutScoped: true,
			Checkout: store_sqlite.Checkout{CheckoutID: checkout, Incarnation: incarnation, RootPath: root}})
		return withRequestView(ctx, &requestView{reader: reader}), reader
	}
	ctx, reader := at(viewTestWorktree, "1")
	r, err := stack.srv.changeValidate(ctx, "", "all", "")
	require.NoError(t, err)
	require.False(t, r.Complete)
	require.Equal(t, "edit.go", changeFileOf(t, r, "edit.go").Path)
	require.Empty(t, r.Symbols)
	require.Nil(t, r.Observed)
	require.Equal(t, changePending, changeCoverageOf(t, r, "graph").State)
	require.Zero(t, reader.reads)

	ctx, _ = at(viewTestWorktree, "2")
	_, err = stack.srv.changeFinish(ctx, r.ID)
	requireChangeReason(t, err, changeWrongCheckout)
}

// The gate through the daemon's own path: a linked worktree with its own
// published layers, the tool middleware, and an edit that publishes in the
// background.
func TestChangeSessionLinkedWorktree(t *testing.T) {
	f := newRealCheckoutMutationFixture(t)
	f.srv.multiIndexer.CompleteStartupRelations()
	t.Cleanup(f.srv.DrainBackground)
	call := func(cwd string, operation func(context.Context) (*changeReport, error)) (report *changeReport, err error) {
		t.Helper()
		req := mcplib.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = changeToolName, map[string]any{"action": "begin", "intent": "x"}
		handler := f.srv.wrapToolHandler(func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			report, err = operation(ctx)
			return mcplib.NewToolResultText("{}"), nil
		})
		result, callErr := handler(WithSessionCWD(WithSessionID(context.Background(), "owner"), cwd), req)
		require.NoError(t, callErr)
		require.False(t, result.IsError, toolResultText(result))
		return report, err
	}
	r, err := call(f.worktree, func(ctx context.Context) (*changeReport, error) {
		return f.srv.changeBegin(ctx, "x", "", changeAnchors{Proposals: []changeProposalInput{{Symbol: "New", Signature: "func New(a int)"}}})
	})
	require.NoError(t, err)
	require.True(t, r.Complete, changeDump(r))
	require.Equal(t, changeCompatible, r.Proposals[0].Check.State)
	require.Equal(t, changeClassPreExisting, changeFileOf(t, r, "edit.go").Class)

	result := f.edit(t, f.worktree, map[string]any{"path": "edit.go", "old_string": "func New() {}\n",
		"new_string": "func New() {}\n\nfunc Caller() { New() }\n"})
	require.False(t, result.IsError, toolResultText(result))
	refresh := func(ctx context.Context) (*changeReport, error) {
		return f.srv.changeRefresh(ctx, r.ID, changeAnchors{})
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		now, err := call(f.worktree, refresh)
		require.NoError(t, err)
		if now.Planned != nil && len(now.Planned.Direct) > 0 {
			require.Equal(t, "Caller", now.Planned.Direct[0].Name)
			require.Equal(t, changeIncompatible, now.Proposals[0].Check.State)
			break
		}
		require.False(t, now.Complete, "the new caller is missing and nothing says so: %s", changeDump(now))
		require.True(t, time.Now().Before(deadline), "the edit was never published: %s", changeDump(now))
	}
	// The primary checkout is another working copy of the same repository.
	_, err = call(f.primary, refresh)
	requireChangeReason(t, err, changeWrongCheckout)
}
