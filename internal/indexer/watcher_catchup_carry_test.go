//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/search"
)

type catchupCarryFixture struct {
	root    string
	dbPath  string
	store   *store_sqlite.Store
	cm      *config.ConfigManager
	entry   config.RepoEntry
	mi      *MultiIndexer
	idx     *Indexer
	watcher *Watcher
	stop    func() error
	logs    *observer.ObservedLogs
}

func newCatchupCarryFixture(t *testing.T, files map[string]string) *catchupCarryFixture {
	t.Helper()
	return newCatchupCarryFixtureFor(t, newTestRegistry(), files)
}

func newCatchupCarryFixtureFor(t *testing.T, registry *parser.Registry, files map[string]string) *catchupCarryFixture {
	t.Helper()
	f := &catchupCarryFixture{root: t.TempDir(), dbPath: filepath.Join(t.TempDir(), "store.sqlite"), cm: newTestConfigManager(t)}
	store, err := store_sqlite.Open(f.dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	f.store = store
	for name, content := range files {
		writeFileMk(t, filepath.Join(f.root, name), content)
	}
	f.entry = config.RepoEntry{Path: f.root, Name: "repo"}
	f.cm.Global().ReplaceRepos([]config.RepoEntry{f.entry})
	core, logs := observer.New(zap.DebugLevel)
	f.logs = logs
	f.mi = NewMultiIndexer(graph.Store(f.store), registry, search.NewNull(), f.cm, zap.New(core))
	_, err = f.mi.IndexAll()
	require.NoError(t, err)
	f.mi.ResetBatch() // the fixture leaves its batch mode on, which never parks
	mw, err := NewMultiWatcher(f.mi, map[string]config.WatchConfig{"repo": {Enabled: true, DebounceMs: 5}}, zap.New(core))
	require.NoError(t, err)
	f.idx, f.watcher = f.mi.GetIndexer("repo"), mw.watchers["repo"]
	require.NoError(t, f.watcher.Start([]string{t.TempDir()}))
	f.stop = sync.OnceValue(f.watcher.Stop)
	t.Cleanup(func() { require.NoError(t, f.stop()) })
	return f
}

func (f *catchupCarryFixture) save(t *testing.T, name, content string) *MutationTicket {
	t.Helper()
	path := filepath.Join(f.root, name)
	// Rename into place, as the edit tools do: a read of a half-written file
	// can fail its attempt before this edit is queued. On Windows the rename is
	// refused while the watcher reads the file, so it has to be tried again.
	staged := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(staged, []byte(content), 0600))
	require.NoError(t, platform.ReplaceFile(staged, path))
	ticket, err := f.watcher.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	return ticket
}

// park lands content and leaves its whole catch-up behind, as a hold with a
// newer edit waiting does.
func (f *catchupCarryFixture) park(t *testing.T, name, content string, saved ...string) *catchupHold {
	t.Helper()
	path := filepath.Join(f.root, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	hold := &catchupHold{began: time.Now(), budget: time.Nanosecond, forceAfter: time.Hour, newer: func(string, uint64) bool { return false },
		landing: &catchupLanding{watcher: f.watcher, path: path}}
	mode := f.watcher.pointRelationsMode(path, 0, nil)
	mode.hold = hold
	paths := []string{path}
	for _, other := range saved {
		paths = append(paths, filepath.Join(f.root, other))
	}
	result, err := f.mi.incrementalReindexRepoRawMode("repo", paths, mode)
	require.NoError(t, err)
	require.True(t, result.catchupParked)
	return hold
}

// detach admits a ticket for the landed edit of hold and one for a newer edit
// of the path, and leaves the landed one to the parked catch-up.
func (f *catchupCarryFixture) detach(t *testing.T, hold *catchupHold, name string) (landed, newer *MutationTicket) {
	t.Helper()
	w, path := f.watcher, filepath.Join(f.root, name)
	w.mu.Lock()
	if w.mutationWaiters == nil {
		w.mutationWaiters = map[string]map[uint64]mutationWaiter{}
	}
	if w.pendingGeneration == nil {
		w.pendingGeneration = map[string]uint64{}
	}
	w.mutationWaiters[path] = map[uint64]mutationWaiter{}
	admit := func() *MutationTicket {
		w.nextGeneration++
		done := make(chan MutationResult, 1)
		ticket := newMutationTierTicket(path, w.nextGeneration, done)
		w.mutationWaiters[path][ticket.Generation] = mutationWaiter{done: done, ticket: ticket, issued: time.Now()}
		w.pendingGeneration[path] = ticket.Generation
		return ticket
	}
	landed, newer = admit(), admit()
	w.mu.Unlock()
	// The newer edit is due to come back for the work, so the drain waits.
	f.idx.catchup.mu.Lock()
	hold.landing.generation = landed.Generation
	f.idx.catchup.workLocked().bodies[path] = landed.Generation
	f.idx.catchup.mu.Unlock()
	_, finished := w.leaveLanding(hold.landing, nil)
	require.False(t, finished)
	return landed, newer
}

// crashImage opens a copy of the store's files as they are now, which is what
// a killed process leaves: nothing in memory and no clean close.
func (f *catchupCarryFixture) crashImage(t *testing.T) *store_sqlite.Store {
	t.Helper()
	image := filepath.Join(t.TempDir(), "store.sqlite")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(f.dbPath + suffix)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(image+suffix, data, 0600))
	}
	store, err := store_sqlite.Open(image)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// catchupProgress describes what the watcher did with the saves of name, to
// tell apart why their relations are late.
func (f *catchupCarryFixture) catchupProgress(name string) string {
	applies, failures, parked := map[string]int{}, map[string]int{}, map[string]int{}
	overtaken, catchups := map[string]int{}, map[string]int{}
	for _, entry := range f.logs.All() {
		fields := entry.ContextMap()
		switch entry.Message {
		case "indexer: reconcile phase complete":
			if phase, _ := fields["phase"].(string); phase == "chunk_graph_apply" || phase == "chunk_fallback_parse_apply" {
				applies[phase]++
			}
		case "incremental reindex: failed to index file":
			failures[fmt.Sprint(fields["error"])]++
		case "indexer: newer edit overtook a body":
			overtaken[fmt.Sprintf("covers_ticket=%v", fields["covers_ticket"])]++
		case "indexer: relation catch-up parked":
			parked[fmt.Sprintf("started=%v", fields["started"])]++
		case "indexer: relation catch-up started":
			catchups[fmt.Sprintf("overdue=%v", fields["overdue"])]++
		}
	}
	oldest := "none"
	if since, open := f.watcher.oldestOpenTicket(filepath.Join(f.root, name), math.MaxUint64); open {
		oldest = time.Since(since).String()
	}
	carried := "none"
	if since, started, attended, ok := f.idx.carriedCatchup(f.watcher.newerGenerationQueued); ok {
		carried = fmt.Sprintf("age %s, started=%v, attended=%v", time.Since(since), started, attended)
	}
	return fmt.Sprintf("applies %v\novertaken bodies %v\nfailed files by error %v\ncatch-ups parked %v\ncatch-ups started %v\nattempts %v\noldest waiting edit %s\nparked now: %s",
		applies, overtaken, failures, parked, catchups, f.watcher.MutationCounters(), oldest, carried)
}

// parkedImpact reports whether an impact lookup of seed says it is pending.
func parkedImpact(t *testing.T, store graph.Store, seed string) bool {
	t.Helper()
	_, _, _, _, status := reach.LookupContext(t.Context(), store, seed)
	return status.Pending
}

func catchupEdges(store *store_sqlite.Store) []string {
	var out []string
	for edge := range store.EdgesByKinds([]graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences, graph.EdgeTypedAs, graph.EdgeInstantiates, graph.EdgeImplements}) {
		out = append(out, fmt.Sprintf("%s -%s-> %s @%d", edge.From, edge.Kind, edge.To, edge.Line))
	}
	sort.Strings(out)
	return out
}

// accessAndFlowEdges lists what catchupEdges leaves out: the fields a file reads
// and writes, and the values it passes between other files.
func accessAndFlowEdges(store *store_sqlite.Store) []string {
	var out []string
	for edge := range store.EdgesByKinds([]graph.EdgeKind{graph.EdgeReads, graph.EdgeWrites, graph.EdgeArgOf, graph.EdgeValueFlow, graph.EdgeReturnsTo}) {
		out = append(out, fmt.Sprintf("%s -%s-> %s @%d", edge.From, edge.Kind, edge.To, edge.Line))
	}
	sort.Strings(out)
	return out
}

func awaitCarriedTicket(t *testing.T, ticket *MutationTicket) MutationResult {
	t.Helper()
	select {
	case result := <-ticket.Done:
		return result
	case <-time.After(20 * time.Second):
		t.Fatalf("ticket %d never completed", ticket.Generation)
		return MutationResult{}
	}
}

// Random overlapping edits, with the lane given up at every stage boundary,
// must leave the relations a whole index of the final files has. The files pass
// each other's fields to each other's functions, so many links touch no node of
// the file that records them.
func TestParkedCatchupsMatchWholeIndex(t *testing.T) {
	content := func(rng *rand.Rand, file int) string {
		var b strings.Builder
		b.WriteString("package sample\n")
		for i := range rng.Intn(3) {
			fmt.Fprintf(&b, "// shift %d\n", i)
		}
		fmt.Fprintf(&b, "type T%d struct{ A, B int }\n", file)
		for fn := range 4 {
			if fn > 1 && rng.Intn(4) == 0 {
				continue // the declaration vanishes, or comes back
			}
			param, owner := []string{"v", "n"}[rng.Intn(2)], rng.Intn(3)
			if fn < 2 {
				param, owner = "v", (file+fn+1)%3 // the signature stays, with a type of another file
			}
			fmt.Fprintf(&b, "func F%d_%d(%s int, t *T%d) {\n", file, fn, param, owner)
			for range rng.Intn(3) {
				fmt.Fprintf(&b, "\tF%d_%d(t.%s, nil)\n", rng.Intn(3), rng.Intn(4), []string{"A", "B"}[rng.Intn(2)])
			}
			b.WriteString("}\n")
		}
		return b.String()
	}
	// A caller can lose its argument links into a function that vanishes or
	// changes its signature until it is saved again (#2776).
	changing := regexp.MustCompile(` -arg_of-> (repo/f\d\.go|unresolved)::F\d_[23]\b`)
	for seed := range int64(4) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			files := map[string]string{}
			for i := range 3 {
				files[fmt.Sprintf("f%d.go", i)] = content(rng, i)
			}
			type edit struct {
				name, content string
				pause         time.Duration
			}
			var edits []edit
			for range 30 {
				i := rng.Intn(3)
				next := edit{fmt.Sprintf("f%d.go", i), content(rng, i), time.Duration(rng.Intn(12)) * time.Millisecond}
				edits = append(edits, next)
				if rng.Intn(3) == 0 {
					edits = append(edits, next) // a second notification of the same bytes
				}
			}

			parked := newCatchupCarryFixture(t, files)
			parked.watcher.catchupBudget, parked.watcher.catchupForce = time.Nanosecond, 40*time.Millisecond
			parked.logs.TakeAll()
			var tickets []*MutationTicket
			for _, e := range edits {
				tickets = append(tickets, parked.save(t, e.name, e.content))
				time.Sleep(e.pause)
			}
			for _, ticket := range tickets {
				require.NoError(t, awaitCarriedTicket(t, ticket).Err)
				state := ticket.TierState()
				require.False(t, state.RelationsAt.IsZero(), "a completed ticket still reports pending relations: %+v", state)
				require.False(t, state.Failed)
			}
			require.Eventually(t, func() bool {
				_, _, _, carried := parked.idx.carriedCatchup(parked.watcher.newerGenerationQueued)
				return !carried
			}, 10*time.Second, 5*time.Millisecond)

			for _, e := range edits {
				files[e.name] = e.content
			}
			whole := newCatchupCarryFixture(t, files).store
			require.Equal(t, catchupEdges(whole), catchupEdges(parked.store))
			unchanged := func(store *store_sqlite.Store) []string {
				return slices.DeleteFunc(accessAndFlowEdges(store), changing.MatchString)
			}
			require.Equal(t, unchanged(whole), unchanged(parked.store))
			for edge := range parked.store.EdgesByKinds([]graph.EdgeKind{graph.EdgeArgOf}) {
				if !graph.IsUnresolvedTarget(edge.To) {
					require.NotNil(t, parked.store.GetNode(edge.To), "an argument link ends at no node: %s", edge.To)
				}
			}
			require.Empty(t, parked.store.RepoWork("repo"), "the owed-resolve record outlived the catch-up")
			require.Empty(t, parked.watcher.TierPaths())
			require.NotZero(t, parked.logs.FilterMessage("indexer: relation catch-up parked").Len(), "no hold gave the lane up")
			applies, reapplies := 0, parked.logs.FilterMessage("incremental reindex: failed to index file").Len()
			for _, entry := range parked.logs.All() {
				if phase := entry.ContextMap()["phase"]; entry.Message == "indexer: reconcile phase complete" &&
					(phase == "chunk_graph_apply" || phase == "chunk_fallback_parse_apply") {
					applies++
				}
			}
			announced := 0
			for _, event := range parked.watcher.History() {
				if event.Classification != "inert" { // an inert save applies nothing
					announced++
				}
			}
			// A body that changed under its apply is applied again in the same
			// hold, unless a newer edit is queued; the hold announces it once.
			require.LessOrEqual(t, announced, applies)
			require.GreaterOrEqual(t, announced, applies-reapplies, "an applied body was not announced")
		})
	}
}

// A body that passes an outside call's result to another file records a row
// that touches no node of its own. Replacing them is part of the save, and must leave the resolver to a later hold.
func TestSaveWithPassedResultsGivesTheLaneBack(t *testing.T) {
	body := func(shift string) string {
		return "package sample\nimport \"strings\"\n" + shift + "func Run() {\n\tv := strings.ToUpper(\"A\")\n\tUse(v)\n\tUse(strings.ToUpper(\"B\"))\n}\n"
	}
	f := newCatchupCarryFixture(t, map[string]string{"main.go": body(""), "use.go": "package sample\nfunc Use(s string) {}\n"})
	detached := 0
	for _, edge := range f.store.RecordedEdgesAt([]string{"repo/main.go"}) {
		if graph.DetachedEdgeSource(edge.From) && !strings.HasPrefix(edge.To, "repo/main.go") {
			detached++
		}
	}
	require.NotZero(t, detached, "precondition: the file records a row under no node")
	f.logs.TakeAll()
	f.park(t, "main.go", body("// shift\n"))
	parked := f.logs.FilterMessage("indexer: relation catch-up parked").All()
	require.Len(t, parked, 1)
	require.Equal(t, false, parked[0].ContextMap()["started"], "the hold ran the resolver after the body")
}

// A body whose file changed while it was parsed is applied from a second read.
// The next body of the file can join its pending relations, which must then
// cover what the first body refers to.
func TestBodyAfterASecondReadKeepsItsRelations(t *testing.T) {
	const body = "func Run(t *T) {\n\tt.Do()\n\tUse(t.A)\n}\n"
	files := map[string]string{
		"callee.go": "package sample\ntype T struct{ A int }\nfunc (t *T) Do() {}\nfunc Use(v int) {}\n",
		"caller.go": "package sample\n",
	}
	f := newCatchupCarryFixture(t, files)
	extractor, ok := f.idx.registry.GetByLanguage("go")
	require.True(t, ok)
	saver := &savingExtractor{Extractor: extractor, trigger: "caller.go", path: filepath.Join(f.root, "caller.go")}
	saver.armed.Store(true)
	f.idx.registry.Register(saver)
	f.logs.TakeAll()
	f.park(t, "caller.go", files["caller.go"]+body)
	f.idx.registry.Register(extractor)
	require.NotZero(t, f.logs.FilterField(zap.String("phase", "chunk_fallback_parse_apply")).Len(), "the first body was applied from its parse")

	files["caller.go"] += "// shift\n" + body
	f.park(t, "caller.go", files["caller.go"])
	require.True(t, f.idx.finishParkedCatchup())
	whole := newCatchupCarryFixture(t, files).store
	require.Equal(t, catchupEdges(whole), catchupEdges(f.store))
	require.Equal(t, accessAndFlowEdges(whole), accessAndFlowEdges(f.store))
}

// parkFrom parks content like park. With secondRead, a save lands while the file
// is parsed, so that the body is read again and applied on its own.
func (f *catchupCarryFixture) parkFrom(t *testing.T, extractor parser.Extractor, name, content string, secondRead bool) {
	t.Helper()
	if secondRead {
		saver := &savingExtractor{Extractor: extractor, trigger: name, path: filepath.Join(f.root, name), line: "\n"}
		saver.armed.Store(true)
		f.idx.registry.Register(saver)
		defer f.idx.registry.Register(extractor)
	}
	f.logs.TakeAll()
	f.park(t, name, content)
	require.Equal(t, secondRead, f.logs.FilterField(zap.String("phase", "chunk_fallback_parse_apply")).Len() > 0)
}

// A body that joins a waiting catch-up can make calls of its file worth another
// look: it declares a name they use, or its usings bring one into view. What the
// first body found open then says nothing about them.
func TestJoinedBodyLooksUpWhatItReopens(t *testing.T) {
	const (
		python = "import os\n\n\ndef use(s, key):\n    s.get(key)\n    return os.environ.get(key)\n"
		csharp = "using W;\nnamespace App {\n    public class R {\n        public void M() {\n            Crate c = new Crate();\n            c.Foo();\n        }\n    }\n}\n"
	)
	stripped := strings.Replace(python, "    s.get", "    key = key.strip()\n    s.get", 1)
	counted := strings.Replace(csharp, "            c.Foo", "            c.Count();\n            c.Foo", 1)
	for _, tc := range []struct {
		name, file, body, first, second string
		extractor                       parser.Extractor
		files                           map[string]string
		want                            []string
	}{
		{
			name: "python name declared", file: "use.py", body: python, extractor: languages.NewPythonExtractor(),
			first:  stripped,
			second: stripped + "\n\nclass Fake:\n    def get(self, key):\n        return key\n",
			files:  map[string]string{"sessions.py": "class Session:\n    def get(self, key):\n        return key\n\n\nclass Adapter:\n    def get(self, key):\n        return key\n"},
			want:   []string{"stdlib::os::get @7", "unresolved::*.get @6"},
		},
		{
			name: "csharp using added", file: "Caller.cs", body: csharp, extractor: languages.NewCSharpExtractor(),
			first:  counted,
			second: "using LibA;\n" + counted,
			files:  map[string]string{"W.cs": csVisCrate, "E1.cs": csVisExtA, "E2.cs": csVisExtB},
			want:   []string{"E1.Foo @8"},
		},
	} {
		for _, secondRead := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, applied from a second read %t", tc.name, secondRead), func(t *testing.T) {
				registry := newTestRegistry()
				registry.Register(tc.extractor)
				files := maps.Clone(tc.files)
				files[tc.file] = tc.body
				f := newCatchupCarryFixtureFor(t, registry, files)
				f.park(t, tc.file, tc.first)
				f.parkFrom(t, tc.extractor, tc.file, tc.second, secondRead)
				require.True(t, f.idx.finishParkedCatchup())

				files[tc.file] = tc.second
				whole := catchupEdges(newCatchupCarryFixtureFor(t, registry, files).store)
				for _, call := range tc.want {
					require.Contains(t, strings.Join(whole, "\n"), call)
				}
				require.Equal(t, whole, catchupEdges(f.store))
			})
		}
	}
}

// An ordinary body that joins a waiting catch-up keeps what is known about its
// file: the links that a compiler check confirmed, and what was open before.
func TestJoinedBodyKeepsConfirmedLinks(t *testing.T) {
	const caller = "package sample\n\nfunc Beta(s Elsewhere) {\n\tAlpha()\n\ts.Stop()\n}\n"
	registry := newTestRegistry()
	extractor := languages.NewGoExtractor()
	registry.Register(extractor)
	for _, secondRead := range []bool{false, true} {
		t.Run(fmt.Sprintf("applied from a second read %t", secondRead), func(t *testing.T) {
			f := newCatchupCarryFixtureFor(t, registry, map[string]string{"alpha.go": "package sample\n\nfunc Alpha() {}\n", "caller.go": caller})
			call := func() *graph.Edge {
				for _, e := range f.store.GetOutEdges("repo/caller.go::Beta") {
					if e.Kind == graph.EdgeCalls && e.To == "repo/alpha.go::Alpha" {
						return e
					}
				}
				t.Fatal("the call of Alpha has no link")
				return nil
			}
			open := func() (n int) {
				work, _ := f.idx.catchup.state()
				require.NotNil(t, work)
				for _, e := range work.batch.deferredPriorPending {
					if e != nil && e.FilePath == "repo/caller.go" {
						n++
					}
				}
				return n
			}
			confirmed := call()
			require.NotEqual(t, graph.OriginLSPResolved, confirmed.Origin)
			confirmed.Origin, confirmed.Confidence = graph.OriginLSPResolved, 1
			f.store.PersistEdgeAttributesBatch([]*graph.Edge{confirmed})

			f.park(t, "caller.go", strings.Replace(caller, "\tAlpha()", "\ts.Start()\n\tAlpha()", 1))
			before := open()
			require.NotZero(t, before)
			f.parkFrom(t, extractor, "caller.go", strings.Replace(caller, "\tAlpha()", "\ts.Start()\n\ts.Pause()\n\tAlpha()", 1), secondRead)
			require.Equal(t, before, open())
			require.True(t, f.idx.finishParkedCatchup())
			require.Equal(t, graph.OriginLSPResolved, call().Origin)
			require.Equal(t, 6, call().Line)
		})
	}
}

// An edit's ticket names the file it was issued for, also once a newer save
// renamed another file into place. Otherwise the body of an edit that a newer
// one overtook never completes its ticket.
func TestOvertakenBodyCoversItsTicketAfterReplace(t *testing.T) {
	for _, kind := range []ChangeKind{ChangeModified, ChangeCreated, ChangeRenamed} {
		t.Run(string(kind), func(t *testing.T) {
			f := newCatchupCarryFixture(t, map[string]string{"main.go": "package sample\nfunc Before() {}\n"})
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			f.watcher.pointMutationClaimed = func(string) { <-release } // keeps the ticket open
			path := filepath.Join(f.root, "main.go")
			ticket := f.watcher.scheduleFileMutation(path, kind)
			require.NotNil(t, ticket)
			_, read, err := readOSFileWithVersion(path)
			require.NoError(t, err)

			staged := filepath.Join(t.TempDir(), "main.go")
			require.NoError(t, os.WriteFile(staged, []byte("package sample\nfunc After() {}\n"), 0600))
			require.NoError(t, platform.ReplaceFile(staged, path))
			_, newer, err := readOSFileWithVersion(path)
			require.NoError(t, err)
			require.True(t, f.watcher.readCoversEdit(path, ticket.Generation, read))
			require.False(t, f.watcher.readCoversEdit(path, ticket.Generation, newer), "no ticket was issued for the newer file")
		})
	}
}

// Edits that never stop must not postpone an earlier edit's relations past
// the bound.
func TestContinuousEditsStillCatchUp(t *testing.T) {
	const (
		force = 300 * time.Millisecond
		// Without the bound no relations complete before the edits stop.
		limit = 60 * time.Second
	)
	// Enough calls that a catch-up outlasts the gap between two saves, so a
	// newer edit is always queued when one may start.
	const old = 200
	file := func(save int) string {
		content := fmt.Sprintf("package sample\nfunc Target() {}\nfunc Call%d() { Target() }\n", save)
		for i := range old {
			content += fmt.Sprintf("func Old%d() { Target() }\n", i)
		}
		return content
	}
	f := newCatchupCarryFixture(t, map[string]string{"main.go": file(0)})
	f.watcher.catchupBudget, f.watcher.catchupForce = time.Nanosecond, force
	type landed struct {
		save int
		err  error
	}
	results := make(chan landed, 100_000)
	saves, rounds, next, completed := 0, 0, 0, 0
	// waited is the most catch-ups that completed from a save up to its own.
	// It is counted in catch-ups, not in seconds: how long one takes depends on
	// the machine.
	waited := 0
	var savedIn []int // the rounds completed when each save was made
	take := func(result landed) {
		require.NoError(t, result.err)
		completed++
		if result.save >= next {
			// A round is the completion of a save newer than the last round.
			rounds, next = rounds+1, saves+1
		}
		waited = max(waited, rounds-savedIn[result.save])
	}
	for began := time.Now(); rounds < 3; saves++ {
		if time.Since(began) >= limit {
			require.FailNow(t, "relations waited for the edits to stop", "%d of %d saves complete\n%s", completed, saves, f.catchupProgress("main.go"))
		}
		savedIn = append(savedIn, rounds)
		save, ticket := saves, f.save(t, "main.go", file(saves+1))
		go func() {
			result := <-ticket.Done
			results <- landed{save, result.Err}
		}()
		time.Sleep(time.Millisecond)
		for len(results) > 0 {
			take(<-results)
		}
	}
	during := completed
	for completed < saves {
		take(<-results)
	}
	t.Logf("%d saves, %d complete before the edits stopped, longest wait %d catch-ups", saves, during, waited)
	// The catch-up in progress when the save was made, then the save's own.
	require.LessOrEqual(t, waited, 2)
	callers := []string{fmt.Sprintf("Call%d", saves)}
	for i := range old {
		callers = append(callers, fmt.Sprintf("Old%d", i))
	}
	for _, caller := range callers {
		edges := f.store.GetOutEdges("repo/main.go::" + caller)
		require.Len(t, edges, 1)
		require.Equal(t, "repo/main.go::Target", edges[0].To)
	}
}

// Stop in the real multi-file watcher lane. Neither the committed mtimes nor
// an already published relations tier means the derived pass finished.
func TestWatcherStopParksActiveCatchupForRestart(t *testing.T) {
	for _, phase := range []string{"resolve_incoming", "derived"} {
		t.Run(phase, func(t *testing.T) {
			f := newCatchupCarryFixture(t, map[string]string{
				"main.go":  "package sample\nfunc Target() {}\n",
				"other.go": "package sample\nfunc Use() { Added() }\n",
				"types.go": "package sample\ntype Runner interface { Run() }\n",
			})
			f.watcher.stopCtx.grace = 0 // stop at the next safe point
			main := filepath.Join(f.root, "main.go")
			types := filepath.Join(f.root, "types.go")
			writeFileMk(t, main, "package sample\nfunc Target() {}\nfunc Added() { Target() }\n")
			writeFileMk(t, types, "package sample\ntype Runner interface { Run() }\ntype Task struct{}\nfunc (Task) Run() {}\n")

			entered := make(chan struct{})
			release := make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			pause := sync.OnceFunc(func() {
				close(entered)
				<-release
			})
			f.logs.TakeAll()
			f.mi.logger = f.mi.logger.WithOptions(zap.Hooks(func(e zapcore.Entry) error {
				if phase == "resolve_incoming" && e.Message == "resolver: incremental phase starting" &&
					f.logs.FilterField(zap.String("phase", phase)).Len() > 0 {
					pause()
				}
				return nil
			}))
			var stages []string
			f.idx.incrementalCatchupHook = func(kind string, _ []string) {
				stages = append(stages, kind)
				if kind == phase {
					pause()
				}
			}
			tickets, err := f.watcher.EnqueueFileMutations(t.Context(), []string{main, types})
			require.NoError(t, err)
			require.Len(t, tickets, 2)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("watcher did not reach " + phase)
			}
			stopped := make(chan error, 1)
			go func() { stopped <- f.stop() }()
			<-f.watcher.done
			for _, ticket := range tickets {
				require.ErrorIs(t, (<-ticket.Done).Err, errWatcherStopped)
				state := ticket.TierState()
				require.True(t, state.DerivedAt.IsZero())
				require.Equal(t, phase == "resolve_incoming", state.RelationsAt.IsZero())
			}
			started := time.Now()
			resume()
			require.NoError(t, <-stopped)
			t.Logf("stop after releasing %s: %v", phase, time.Since(started))
			if phase == "resolve_incoming" {
				require.NotContains(t, stages, "dataflow")
				require.NotContains(t, stages, "derived")
			}
			require.Zero(t, f.logs.FilterMessage("incremental derived passes complete").Len())
			require.True(t, f.idx.catchup.parked())

			store := f.crashImage(t)
			restarted := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), f.cm, zap.NewNop())
			restarted.BeginParallelBatch()
			result, err := restarted.ReconcileRepoCtx(t.Context(), f.entry, store.LoadFileMtimes("repo"))
			require.NoError(t, err)
			require.Contains(t, result.RearmedDeferredPasses, graph.DeferredPassResolve)
			require.NoError(t, restarted.RunPreEnrichResolve(t.Context(), nil, nil))
			restarted.RunDeferredPassesAllResult(t.Context())
			require.NoError(t, restarted.EndBatchContext(t.Context()))
			_, owed := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
			require.False(t, owed)

			fresh := openTestSqlite(t)
			_, err = NewMultiIndexer(fresh, newTestRegistry(), search.NewNull(), f.cm, zap.NewNop()).IndexAll()
			require.NoError(t, err)
			require.Equal(t, allEdges(fresh), allEdges(store))
			require.Contains(t, strings.Join(catchupEdges(store), "\n"), "repo/other.go::Use -calls-> repo/main.go::Added")
		})
	}
}

// The file the parser claimed must be accepted even though the batch must
// report the remaining files as unread. Their old receipts must not move.
func TestWatcherStopAcceptsOnlyCompletedFiles(t *testing.T) {
	extractor := &gatedGoExtractor{GoExtractor: languages.NewGoExtractor()}
	reg := parser.NewRegistry()
	reg.Register(extractor)
	files := map[string]string{"a.go": "package fixture\nfunc A() {}\n", "b.go": "package fixture\nfunc B() {}\n"}
	job := newContractJobFixtureWithRegistry(t, files, reg)
	job.mi.ResetBatch()
	mw, err := NewMultiWatcher(job.mi, map[string]config.WatchConfig{"fixture": {Enabled: true}}, zap.NewNop())
	require.NoError(t, err)
	w := mw.watchers["fixture"]
	w.degradedNoFsnotify = true
	paths := []string{filepath.Join(job.root, "a.go"), filepath.Join(job.root, "b.go")}
	for _, path := range paths {
		writeFile(t, path, files[filepath.Base(path)]+"// changed\n")
	}
	entered, release := extractor.arm()
	done := make(chan error, 1)
	go func() {
		_, _, err := w.reindexExplicitMutationPaths(paths)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("no file reached the parser")
	}
	err = w.Stop()
	close(release)
	require.NoError(t, err)
	require.ErrorIs(t, <-done, errReindexStopped)
	read := extractor.readFiles()
	require.Len(t, read, 1)
	for file, content := range files {
		if file == read[0] {
			content += "// changed\n"
		}
		row, known, err := job.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/"+file)
		require.NoError(t, err)
		require.True(t, known)
		require.NotNil(t, row)
		sum := sha256.Sum256([]byte(content))
		require.Equal(t, hex.EncodeToString(sum[:]), row.SourceFingerprint, file)
		require.True(t, row.Accepted, file)
	}
	require.Empty(t, job.store.OpenContractCoreWindows("fixture"))
}

// A daemon killed with a catch-up parked, before it started or between any two
// of its stages, resolves the edit on its next start from the store alone.
func TestRestartFinishesParkedCatchup(t *testing.T) {
	for stages := range 5 {
		t.Run(fmt.Sprintf("after_%d_stages", stages), func(t *testing.T) {
			f := newCatchupCarryFixture(t, map[string]string{
				"main.go":  "package sample\nfunc Target() {}\n",
				"other.go": "package sample\nfunc Use() { Added() }\n",
			})
			hold := f.park(t, "main.go", "package sample\nfunc Target() {}\nfunc Added() { Target() }\n")
			for range stages {
				parked, err := f.idx.resumeCatchup(hold)
				require.NoError(t, err)
				require.True(t, parked, "one hold ran more than one stage")
			}
			_, active := f.idx.catchup.state()
			require.Equal(t, stages > 0, active != nil)
			store := f.crashImage(t)
			work, owed := graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
			require.True(t, owed, "nothing durable records the owed resolve")
			require.True(t, work.HasPass(graph.DeferredPassResolve))

			restarted := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), f.cm, zap.NewNop())
			restarted.BeginParallelBatch()
			result, err := restarted.ReconcileRepoCtx(t.Context(), f.entry, store.LoadFileMtimes("repo"))
			require.NoError(t, err)
			require.Contains(t, result.RearmedDeferredPasses, graph.DeferredPassResolve)
			require.NoError(t, restarted.RunPreEnrichResolve(t.Context(), nil, nil))
			restarted.RunDeferredPassesAllResult(t.Context())
			restarted.EndBatch()

			fresh := openTestSqlite(t)
			_, err = NewMultiIndexer(graph.Store(fresh), newTestRegistry(), search.NewNull(), f.cm, zap.NewNop()).IndexAll()
			require.NoError(t, err)
			require.Equal(t, catchupEdges(fresh), catchupEdges(store))
			require.Contains(t, strings.Join(catchupEdges(store), "\n"), "repo/other.go::Use -calls-> repo/main.go::Added")
			_, owed = graph.FindRepoWork(store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
			require.False(t, owed, "the restart left the record behind")
		})
	}
}

// Every other mutation of the repository finishes a parked catch-up itself.
func TestOtherMutationsFinishParkedCatchup(t *testing.T) {
	for _, started := range []bool{false, true} {
		for name, mutate := range map[string]func(*catchupCarryFixture, string) error{
			"batch": func(f *catchupCarryFixture, path string) error {
				_, err := f.watcher.batchReindex([]string{path})
				return err
			},
			"evict": func(f *catchupCarryFixture, path string) error {
				_, _, err := f.mi.incrementalEvictRepoRaw("repo", path)
				return err
			},
		} {
			t.Run(fmt.Sprintf("%s/started=%t", name, started), func(t *testing.T) {
				f := newCatchupCarryFixture(t, map[string]string{
					"main.go":  "package sample\nfunc Target() {}\n",
					"other.go": "package sample\nfunc Other() {}\n",
				})
				hold := f.park(t, "main.go", "package sample\nfunc Target() {}\nfunc Added() { Target() }\n")
				if started {
					parked, err := f.idx.resumeCatchup(hold)
					require.NoError(t, err)
					require.True(t, parked)
				}
				other := filepath.Join(f.root, "other.go")
				writeFile(t, other, "package sample\nfunc Other() { Added() }\n")
				require.NoError(t, mutate(f, other))
				_, err, finished := hold.landing.outcome()
				require.NoError(t, err)
				require.True(t, finished)
				edges := f.store.GetOutEdges("repo/main.go::Added")
				require.Len(t, edges, 1)
				require.Equal(t, "repo/main.go::Target", edges[0].To)
				require.Empty(t, f.store.RepoWork("repo"))
			})
		}
	}
}

// A landed ticket whose newer edit fails completes even when a full index took
// its Indexer away meanwhile, or failed and left it over evicted rows.
func TestFullIndexSettlesParkedCatchup(t *testing.T) {
	for name, tc := range map[string]struct {
		index func(*catchupCarryFixture) error
		fails bool
	}{
		"replaced": {index: func(f *catchupCarryFixture) error {
			_, err := f.mi.IndexRepo("repo")
			return err
		}},
		"rebuilt in place": {index: func(f *catchupCarryFixture) error {
			_, err := f.idx.IndexCtx(context.Background(), f.root)
			return err
		}},
		"failed after eviction": {fails: true, index: func(f *catchupCarryFixture) (err error) {
			restore := SetStructuralReplaceHookForTest(func(writer string, _ []string) {
				if writer == "repository" {
					panic("storage failed") // how the store reports a failed write
				}
			})
			defer restore()
			defer func() {
				if failure := recover(); failure != nil {
					err = fmt.Errorf("%v", failure)
				}
			}()
			_, err = f.mi.IndexRepo("repo")
			return err
		}},
	} {
		for _, started := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/started=%t", name, started), func(t *testing.T) {
				f := newCatchupCarryFixture(t, map[string]string{"main.go": "package sample\nfunc Target() {}\n"})
				hold := f.park(t, "main.go", "package sample\nfunc Target() {}\nfunc Added() { Target() }\n")
				if started {
					parked, err := f.idx.resumeCatchup(hold)
					require.NoError(t, err)
					require.True(t, parked)
				}
				landed, newer := f.detach(t, hold, "main.go")
				require.True(t, parkedImpact(t, f.store, "repo/main.go::Target"))

				err := tc.index(f)
				require.Equal(t, tc.fails, err != nil, "%v", err)
				f.watcher.completeMutationWaitersObserved(filepath.Join(f.root, "main.go"), newer.Generation,
					errors.New("exact-path reindex failed"), DerivedFanoutCompleteness{}, true, nil)
				require.Error(t, awaitCarriedTicket(t, newer).Err)
				require.NoError(t, awaitCarriedTicket(t, landed).Err)
				require.False(t, f.idx.catchup.parked())
				require.False(t, parkedImpact(t, f.store, "repo/main.go::Target"))
				if !tc.fails {
					edges := f.store.GetOutEdges("repo/main.go::Added")
					require.Len(t, edges, 1)
					require.Equal(t, "repo/main.go::Target", edges[0].To)
					require.Empty(t, f.store.RepoWork("repo"))
				}
			})
		}
	}
}

// Untracking a repository ends its parked catch-up: the ticket completes with
// an error and nothing keeps reporting the repository as pending.
func TestUntrackEndsParkedCatchup(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("started=%t", started), func(t *testing.T) {
			f := newCatchupCarryFixture(t, map[string]string{"main.go": "package sample\nfunc Target() {}\n"})
			hold := f.park(t, "main.go", "package sample\nfunc Target() {}\nfunc Added() { Target() }\n")
			if started {
				parked, err := f.idx.resumeCatchup(hold)
				require.NoError(t, err)
				require.True(t, parked)
			}
			landed, newer := f.detach(t, hold, "main.go")

			f.mi.UntrackRepo("repo")
			_, err, finished := hold.landing.outcome()
			require.True(t, finished)
			require.ErrorIs(t, err, errCatchupAbandoned)
			f.watcher.completeMutationWaitersObserved(filepath.Join(f.root, "main.go"), newer.Generation,
				errors.New("exact-path reindex failed"), DerivedFanoutCompleteness{}, true, nil)
			require.Error(t, awaitCarriedTicket(t, newer).Err)
			require.Error(t, awaitCarriedTicket(t, landed).Err)
			require.False(t, f.idx.catchup.parked())
			require.False(t, parkedImpact(t, f.store, "repo/main.go::Target"), "an unknown seed reads every repository")
			require.Empty(t, f.store.RepoWork("repo"))
			require.Empty(t, catchupEdges(f.store))
		})
	}
}

// A workspace-wide resolve binds a parked edit's references but runs none of
// its derived stages, so it leaves the record of them for the catch-up.
func TestWorkspaceResolveKeepsParkedCatchupRecord(t *testing.T) {
	f := newCatchupCarryFixture(t, map[string]string{"main.go": "package sample\nfunc Target() {}\n"})
	f.park(t, "main.go", "package sample\nfunc Target() {}\nfunc Added() { Target() }\n")
	require.NoError(t, f.mi.RunPreEnrichResolve(t.Context(), nil, nil))
	work, owed := graph.FindRepoWork(f.store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
	require.True(t, owed && work.HasPass(graph.DeferredPassResolve), "a crash now loses the derived stages")
	require.True(t, f.idx.finishParkedCatchup())
	require.Empty(t, f.store.RepoWork("repo"))
}

// While a hold is parked, an impact answer that may miss a dependent says so.
// A repository no edge joins to the parked one is not affected.
func TestImpactBetweenHoldsReportsPending(t *testing.T) {
	r := newInterleaveRig(t, true, map[string]string{"go.mod": "module a.test/a\n",
		"base.go": "package sample\nfunc Base() {}\n", "mid.go": "package sample\nfunc Mid() { Base() }\n",
		"x.go": "package sample\nfunc Foo() { Mid() }\n", "user.go": "package sample\nfunc User() { Foo() }\n",
	}, map[string]string{"go.mod": "module b.test/b\n", "z.go": "package zed\nfunc Z() {}\nfunc UseZ() { Z() }\n"})
	impact := func(ctx context.Context, seed string) *analysis.ImpactResult {
		return analysis.AnalyzeImpactContext(ctx, r.store, []string{seed}, nil, nil)
	}
	const base, other = "repo/base.go::Base", "other/z.go::Z"
	r.edit("mid.go", "package sample\n// moved\nfunc Mid() { Base() }\n") // learns the coupling
	r.finish()
	require.Eventually(t, func() bool {
		return !impact(t.Context(), base).Pending && reach.Topology(r.store).Coupling == "ready"
	}, 10*time.Second, 5*time.Millisecond)
	before := impact(t.Context(), base)
	require.Equal(t, 3, before.TotalAffected)

	r.edit("x.go", "package sample\nfunc Foo(n ...int) { Mid() }\n")
	require.Equal(t, 2, r.parks)
	started := time.Now()
	during := impact(t.Context(), base)
	require.Less(t, time.Since(started), time.Second, "a plain read waited for the parked relations")
	require.True(t, during.Pending && during.LowerBound)
	require.Contains(t, during.Summary, "still being resolved")
	require.False(t, impact(t.Context(), other).Pending, "an uncoupled repository looks pending")

	fresh, stillParked := reach.WithParkedWait(t.Context(), time.Now().Add(50*time.Millisecond))
	require.True(t, impact(fresh, base).Pending)
	require.True(t, stillParked())
	fresh, stillParked = reach.WithParkedWait(t.Context(), time.Now().Add(20*time.Second))
	answer := make(chan *analysis.ImpactResult, 1)
	go func() { answer <- impact(fresh, base) }()
	time.Sleep(20 * time.Millisecond)
	r.finish()
	after := <-answer
	require.False(t, stillParked())
	require.False(t, after.Pending)
	require.Equal(t, before.ByDepth, after.ByDepth)
}

// A save that renames a declaration names the files it wrote at, like any other
// save, so what is known of the store's repositories stays known. Forgetting it
// made the next save read every link of the store again.
func TestRenamingSaveKeepsTheRepositoryCoupling(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("split=%t", split), func(t *testing.T) {
			r := newInterleaveRig(t, split, map[string]string{"go.mod": "module a.test/a\n",
				"base.go": "package sample\nfunc Base() {}\n", "use.go": "package sample\nfunc Use() { Base() }\n",
			}, map[string]string{"go.mod": "module b.test/b\n", "z.go": "package zed\nfunc Z() {}\n"})
			save := func(content string) {
				r.edit("base.go", content)
				for r.idx.catchup.parked() {
					r.resume()
				}
			}
			save("package sample\n// moved\nfunc Base() {}\n") // reads the coupling
			require.Eventually(t, func() bool { return reach.Topology(r.store).Coupling == "ready" }, 10*time.Second, time.Millisecond)
			before := reach.Topology(r.store).LastRead

			save("package sample\n// moved\nfunc Renamed() {}\n")
			require.True(t, graph.IsUnresolvedTarget(callTargetForName(t, r.store, "repo/use.go", "Use")))
			after := reach.Topology(r.store)
			require.Equal(t, "ready", after.Coupling, "the save forgot which repositories are joined")
			require.Equal(t, before, after.LastRead, "the save read the whole store again")
		})
	}
}

// A save that renames a declaration also tries the references that wait for the
// name in other repositories. One that finds its target beside it joins no
// repositories, but the target has a new caller. The impact answer stored for it
// must not be given any more, although nothing links it with the saved repository.
func TestRenamingSaveShowsTheCallerItBoundInAnotherRepository(t *testing.T) {
	r := newInterleaveRig(t, false, map[string]string{"go.mod": "module a.test/a\n", "base.go": "package sample\nfunc Base() {}\n"},
		map[string]string{"go.mod": "module b.test/b\n", "z.go": "package zed\nfunc Base() {}\nfunc Z() {}\n"})
	settled := func() bool {
		topology := reach.Topology(r.store)
		return topology.Coupling == "ready" && topology.FrontierReads == nil
	}
	r.edit("base.go", "package sample\n// moved\nfunc Base() {}\n") // reads the coupling
	require.Eventually(t, settled, 10*time.Second, time.Millisecond)
	const callee = "other/z.go::Base"
	dependents := func() int {
		return analysis.AnalyzeImpactContext(t.Context(), r.store, []string{callee}, nil, nil).TotalAffected
	}
	// A call that an earlier pass left waiting.
	r.store.AddBatch(nil, []*graph.Edge{{From: "other/z.go::Z", To: graph.UnresolvedMarker + "Base", Kind: graph.EdgeCalls, FilePath: "other/z.go", Line: 3}})
	reach.BuildIndex(r.store)
	require.Zero(t, dependents())

	r.edit("base.go", "package sample\n// moved\nfunc Renamed() {}\n")
	require.Eventually(t, settled, 10*time.Second, time.Millisecond)
	require.Equal(t, callee, callTargetForName(t, r.store, "other/z.go", "Z"))
	require.Equal(t, 1, dependents(), "the impact answer misses the caller that the save bound")
}

// Contract jobs read a header's rows as final, so none is accepted while the
// repository's relations are parked. The hold that finishes them accepts it.
func TestContractHeaderWaitsForParkedCatchup(t *testing.T) {
	job := newContractJobFixture(t, map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper})
	// The fixture's baseline leaves namespace-wide work; a published job consumes it.
	initial, err := job.job(nil, nil)
	require.NoError(t, err)
	require.True(t, initial.Published)
	job.mi.ResetBatch()
	mw, err := NewMultiWatcher(job.mi, map[string]config.WatchConfig{"fixture": {Enabled: true, DebounceMs: 5}}, zap.NewNop())
	require.NoError(t, err)
	w, idx := mw.watchers["fixture"], job.mi.GetIndexer("fixture")
	accepted := func() bool {
		state, found, err := job.store.ContractInputStateContext(t.Context(), "fixture", "")
		require.NoError(t, err)
		require.True(t, found)
		return state.Accepted
	}
	require.True(t, accepted())
	path := filepath.Join(job.root, "consts.go")
	require.NoError(t, os.WriteFile(path, []byte("package fixture\nconst RoutePath = \"/after\"\n"), 0600))
	hold := &catchupHold{began: time.Now(), budget: time.Nanosecond, forceAfter: time.Hour,
		newer: func(string, uint64) bool { return false }, landing: &catchupLanding{watcher: w, path: path}}
	mutate := func(fn func() error) {
		require.NoError(t, idx.coordinateRepositoryMutation(t.Context(), OutputEntryWatcherPatchGraph, fn))
	}
	before := job.epoch.Load()
	mutate(func() error {
		mode := w.pointRelationsMode(path, 0, nil)
		mode.hold = hold
		result, err := job.mi.incrementalReindexRepoRawMode("fixture", []string{path}, mode)
		require.True(t, err != nil || result.catchupParked)
		return err
	})
	require.False(t, accepted())
	mutate(func() error { return nil }) // any other mutation of the lane
	require.False(t, accepted(), "accepted while the relations are parked")
	require.Equal(t, before, job.epoch.Load())
	mutate(func() error { idx.finishParkedCatchup(); return nil })
	require.True(t, accepted())
	require.Greater(t, job.epoch.Load(), before)
}

func checkStoppedContractReceipt(t *testing.T, job *contractJobFixture, idx *Indexer, file string) {
	t.Helper()
	check := func(accepted bool) {
		t.Helper()
		row, known, err := job.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/"+file)
		require.NoError(t, err)
		require.True(t, known)
		require.NotNil(t, row)
		data, err := os.ReadFile(filepath.Join(job.root, file))
		require.NoError(t, err)
		sum := sha256.Sum256(data)
		require.Equal(t, hex.EncodeToString(sum[:]), row.SourceFingerprint)
		require.Equal(t, accepted, row.Accepted)
		if !accepted {
			header, found, err := job.store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found)
			require.False(t, header.Accepted)
		}
		require.Empty(t, job.store.OpenContractCoreWindows("fixture"))
	}
	require.True(t, idx.catchup.parked())
	check(false)
	// Even an otherwise successful lane turn must not accept the parked rows.
	require.NoError(t, idx.coordinateRepositoryMutation(t.Context(), OutputEntryWatcherPatchGraph, func() error { return nil }))
	check(false)
	require.NoError(t, idx.coordinateRepositoryMutation(t.Context(), OutputEntryWatcherPatchGraph, func() error {
		require.True(t, idx.finishParkedCatchup())
		return nil
	}))
	check(true)
}

func TestStoppedRepositoryReceiptClosesWindowsUntilResume(t *testing.T) {
	job := newRouteConstantFixture(t)
	job.mi.ResetBatch()
	idx := job.mi.GetIndexer("fixture")
	path := filepath.Join(job.root, "consts.go")
	writeFile(t, path, "package fixture\nconst RoutePath = \"/changed\"\n")
	stop := newWatcherStop()
	idx.incrementalCatchupHook = func(kind string, _ []string) {
		if kind == "derived" && stop.Err() == nil {
			stop.request(time.Now().Add(-catchupStopGrace))
		}
	}
	err := job.mi.withRepositoryOutputGenerationSource(t.Context(), "fixture", OutputEntryRepositoryReconcileLane, func(func(*OutputSourceContent)) error {
		_, err := job.mi.incrementalReindexRepoRawMode("fixture", []string{path}, incrementalPathMode{
			forceExplicitFiles: true, stopped: stop.parkDeadline,
		})
		return err
	})
	require.ErrorIs(t, err, errReindexStopped)
	checkStoppedContractReceipt(t, job, idx, "consts.go")
}

func TestShortPointSaveFinishesDuringWatcherStop(t *testing.T) {
	job := newRouteConstantFixture(t)
	job.mi.ResetBatch()
	mw, err := NewMultiWatcher(job.mi, map[string]config.WatchConfig{"fixture": {Enabled: true, DebounceMs: 1}}, zap.NewNop())
	require.NoError(t, err)
	w, idx := mw.watchers["fixture"], job.mi.GetIndexer("fixture")
	w.degradedNoFsnotify = true
	// The watcher fails the ticket on stop, but should finish the admitted
	// save rather than make the next process repair it.
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	idx.incrementalCatchupHook = func(kind string, _ []string) {
		if kind == "resolve" {
			close(entered)
			<-release
		}
	}
	path := filepath.Join(job.root, "consts.go")
	writeFile(t, path, "package fixture\nconst RoutePath = \"/short\"\n")
	ticket, err := w.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("point save never entered the resolver")
	}
	done := make(chan error, 1)
	go func() { done <- w.Stop() }()
	require.ErrorIs(t, (<-ticket.Done).Err, errWatcherStopped)
	resume()
	require.NoError(t, <-done)
	require.False(t, idx.catchup.parked())
	row, found, err := job.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/consts.go")
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, row.Accepted)
	require.Empty(t, job.store.OpenContractCoreWindows("fixture"))
	work, _ := graph.FindRepoWork(job.store.RepoWork("fixture"), graph.RepoWorkDeferredPasses)
	require.False(t, work.HasPass(graph.DeferredPassResolve), "short save forced a repository resolve on restart")
}

// The hold that finishes parked relations accepts the receipts of the files
// they belong to, as a save in one hold does: also when the header has
// namespace-wide work and stays pending, and when the save left it accepted.
func TestFinishedCatchupAcceptsFileReceipts(t *testing.T) {
	for _, tc := range []struct {
		name          string
		baselineOwed  bool
		file, content string
		header        bool
	}{
		{"header has namespace work", true, "consts.go", "package fixture\nconst RoutePath = \"/after\"\n", false},
		{"header already accepted", false, "helper.go", jobHelper + "\n// a comment\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := newContractJobFixture(t, map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper})
			if !tc.baselineOwed {
				_, err := job.job(nil, nil) // consumes the baseline's namespace-wide work
				require.NoError(t, err)
			}
			job.mi.ResetBatch()
			mw, err := NewMultiWatcher(job.mi, map[string]config.WatchConfig{"fixture": {Enabled: true, DebounceMs: 5}}, zap.NewNop())
			require.NoError(t, err)
			w, idx := mw.watchers["fixture"], job.mi.GetIndexer("fixture")
			path := filepath.Join(job.root, tc.file)
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0600))
			state := func() (receipt, header bool) {
				row, known, err := job.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/"+tc.file)
				require.NoError(t, err)
				require.True(t, known)
				require.NotNil(t, row)
				sum := sha256.Sum256([]byte(tc.content))
				require.Equal(t, hex.EncodeToString(sum[:]), row.SourceFingerprint)
				input, found, err := job.store.ContractInputStateContext(t.Context(), "fixture", "")
				require.NoError(t, err)
				require.True(t, found)
				return row.Accepted, input.Accepted
			}
			hold := &catchupHold{began: time.Now(), budget: time.Nanosecond, forceAfter: time.Hour,
				newer: func(string, uint64) bool { return false }, landing: &catchupLanding{watcher: w, path: path}}
			require.NoError(t, idx.coordinateRepositoryMutation(t.Context(), OutputEntryWatcherPatchGraph, func() error {
				mode := w.pointRelationsMode(path, 0, nil)
				mode.hold = hold
				result, err := job.mi.incrementalReindexRepoRawMode("fixture", []string{path}, mode)
				if err == nil {
					require.True(t, result.catchupParked)
				}
				return err
			}))
			receipt, header := state()
			require.False(t, receipt, "accepted while the relations are parked")
			require.Equal(t, tc.header, header)
			require.NoError(t, idx.coordinateRepositoryMutation(t.Context(), OutputEntryWatcherPatchGraph, func() error { idx.finishParkedCatchup(); return nil }))
			receipt, header = state()
			require.True(t, receipt, "the finished save's receipt stays unaccepted")
			require.Equal(t, tc.header, header)
			require.Empty(t, job.store.OpenContractCoreWindows("fixture"))
		})
	}
}

// The edit that finishes a parked catch-up writes receipts of its own over a
// header that is already pending. It accepts the parked edit's rows too;
// otherwise the header waits for the repair, which makes the next job cold.
func TestEditAfterParkedCatchupAcceptsContractHeader(t *testing.T) {
	const after, later = "package fixture\nconst RoutePath = \"/after\"\n", "package fixture\nconst RoutePath = \"/later\"\n"
	for _, tc := range []struct {
		name, file, content string
		park                bool
	}{
		{"nothing parked", "helper.go", jobHelper + "\nfunc added() {}\n", false},
		{"another file", "helper.go", jobHelper + "\nfunc added() {}\n", true},
		{"the same file", "consts.go", later, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := newContractJobFixture(t, map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper})
			_, err := job.job(nil, nil) // consumes the baseline's namespace-wide work
			require.NoError(t, err)
			job.mi.ResetBatch()
			mw, err := NewMultiWatcher(job.mi, map[string]config.WatchConfig{"fixture": {Enabled: true, DebounceMs: 5}}, zap.NewNop())
			require.NoError(t, err)
			w, idx := mw.watchers["fixture"], job.mi.GetIndexer("fixture")
			accepted := func() bool {
				state, found, err := job.store.ContractInputStateContext(t.Context(), "fixture", "")
				require.NoError(t, err)
				require.True(t, found)
				return state.Accepted
			}
			edit := func(name, content string, park bool) {
				path := filepath.Join(job.root, name)
				require.NoError(t, os.WriteFile(path, []byte(content), 0600))
				require.NoError(t, idx.coordinateRepositoryMutation(t.Context(), OutputEntryWatcherPatchGraph, func() error {
					mode := w.pointRelationsMode(path, 0, nil)
					if park {
						mode.hold = &catchupHold{began: time.Now(), budget: time.Nanosecond, forceAfter: time.Hour,
							newer: func(string, uint64) bool { return false }, landing: &catchupLanding{watcher: w, path: path}}
					}
					result, err := job.mi.incrementalReindexRepoRawMode("fixture", []string{path}, mode)
					if err == nil {
						require.Equal(t, park, result.catchupParked)
					}
					return err
				}))
			}
			require.True(t, accepted())
			edit("consts.go", after, tc.park)
			require.Equal(t, !tc.park, accepted())
			edit(tc.file, tc.content, false)
			require.True(t, accepted())
			require.Empty(t, job.store.OpenContractCoreWindows("fixture"))
			report, err := job.job(nil, nil)
			require.NoError(t, err)
			require.True(t, report.Published)
		})
	}
}
