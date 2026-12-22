//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

type catchupCarryFixture struct {
	root    string
	store   *store_sqlite.Store
	cm      *config.ConfigManager
	entry   config.RepoEntry
	mi      *MultiIndexer
	idx     *Indexer
	watcher *Watcher
	logs    *observer.ObservedLogs
}

func newCatchupCarryFixture(t *testing.T, files map[string]string) *catchupCarryFixture {
	t.Helper()
	f := &catchupCarryFixture{root: t.TempDir(), store: openTestSqlite(t), cm: newTestConfigManager(t)}
	for name, content := range files {
		writeFile(t, filepath.Join(f.root, name), content)
	}
	f.entry = config.RepoEntry{Path: f.root, Name: "repo"}
	f.cm.Global().ReplaceRepos([]config.RepoEntry{f.entry})
	core, logs := observer.New(zap.DebugLevel)
	f.logs = logs
	f.mi = NewMultiIndexer(graph.Store(f.store), newTestRegistry(), search.NewNull(), f.cm, zap.New(core))
	_, err := f.mi.IndexAll()
	require.NoError(t, err)
	f.mi.ResetBatch() // the fixture leaves its batch mode on, which never parks
	mw, err := NewMultiWatcher(f.mi, map[string]config.WatchConfig{"repo": {Enabled: true, DebounceMs: 5}}, zap.New(core))
	require.NoError(t, err)
	f.idx, f.watcher = f.mi.GetIndexer("repo"), mw.watchers["repo"]
	require.NoError(t, f.watcher.Start([]string{t.TempDir()}))
	t.Cleanup(func() { require.NoError(t, f.watcher.Stop()) })
	return f
}

func (f *catchupCarryFixture) save(t *testing.T, name, content string) *MutationTicket {
	t.Helper()
	path := filepath.Join(f.root, name)
	// Rename into place, as the edit tools do: a read of a half-written file
	// can fail its attempt before this edit is queued.
	staged := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(staged, []byte(content), 0600))
	require.NoError(t, os.Rename(staged, path))
	ticket, err := f.watcher.EnqueueToolMutation(t.Context(), path)
	require.NoError(t, err)
	return ticket
}

// park lands content and leaves its whole catch-up behind, as a hold with a
// newer edit waiting does.
func (f *catchupCarryFixture) park(t *testing.T, name, content string) *catchupHold {
	t.Helper()
	path := filepath.Join(f.root, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	hold := &catchupHold{began: time.Now(), budget: time.Nanosecond, forceAfter: time.Hour, newer: func(string, uint64) bool { return false },
		landing: &catchupLanding{watcher: f.watcher, path: path}}
	mode := f.watcher.pointRelationsMode(path, 0, nil)
	mode.hold = hold
	result, err := f.mi.incrementalReindexRepoRawMode("repo", []string{path}, mode)
	require.NoError(t, err)
	require.True(t, result.catchupParked)
	return hold
}

func catchupEdges(store *store_sqlite.Store) []string {
	var out []string
	for edge := range store.EdgesByKinds([]graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences, graph.EdgeTypedAs, graph.EdgeInstantiates, graph.EdgeImplements}) {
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
// must leave the graph the same edits leave when each one finishes alone.
func TestParkedCatchupsMatchSerialEdits(t *testing.T) {
	content := func(rng *rand.Rand, file int) string {
		var b strings.Builder
		b.WriteString("package sample\n")
		for i := range rng.Intn(3) {
			fmt.Fprintf(&b, "// shift %d\n", i)
		}
		for fn := range 4 {
			if rng.Intn(4) == 0 {
				continue // the declaration vanishes, or comes back
			}
			args := []string{"", "n int"}[rng.Intn(2)]
			fmt.Fprintf(&b, "func F%d_%d(%s) {\n", file, fn, args)
			for range rng.Intn(3) {
				fmt.Fprintf(&b, "\tF%d_%d()\n", rng.Intn(3), rng.Intn(4))
			}
			b.WriteString("}\n")
		}
		return b.String()
	}
	for seed := range int64(6) {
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

			serial := newCatchupCarryFixture(t, files)
			for _, e := range edits {
				require.NoError(t, awaitCarriedTicket(t, serial.save(t, e.name, e.content)).Err)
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

			require.Equal(t, catchupEdges(serial.store), catchupEdges(parked.store))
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

// Edits that never stop must not postpone an earlier edit's relations past
// the bound.
func TestContinuousEditsStillCatchUp(t *testing.T) {
	const force = 300 * time.Millisecond
	f := newCatchupCarryFixture(t, map[string]string{"main.go": "package sample\nfunc Target() {}\n"})
	f.watcher.catchupBudget, f.watcher.catchupForce = time.Nanosecond, force
	content := "package sample\nfunc Target() {}\n"
	type landed struct {
		wait time.Duration
		err  error
	}
	results := make(chan landed, 1000)
	saves := 0
	for stop := time.Now().Add(3 * time.Second); time.Now().Before(stop); saves++ {
		content += fmt.Sprintf("func Call%d() { Target() }\n", saves)
		ticket, saved := f.save(t, "main.go", content), time.Now()
		go func() {
			result := <-ticket.Done
			results <- landed{time.Since(saved), result.Err}
		}()
		time.Sleep(12 * time.Millisecond)
	}
	during := len(results)
	var worst time.Duration
	for range saves {
		result := <-results
		require.NoError(t, result.err)
		worst = max(worst, result.wait)
	}
	t.Logf("%d saves, %d complete before the edits stopped, worst %s", saves, during, worst)
	require.Greater(t, during, saves/2, "relations waited for the edits to stop")
	require.Less(t, worst, force+time.Second)
	for i := range saves {
		edges := f.store.GetOutEdges(fmt.Sprintf("repo/main.go::Call%d", i))
		require.Len(t, edges, 1)
		require.Equal(t, "repo/main.go::Target", edges[0].To)
	}
}

// A daemon that dies with a catch-up parked, before it started or between any
// two of its stages, resolves the edit on its next start.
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
			work, owed := graph.FindRepoWork(f.store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
			require.True(t, owed, "nothing durable records the owed resolve")
			require.True(t, work.HasPass(graph.DeferredPassResolve))

			restarted := NewMultiIndexer(graph.Store(f.store), newTestRegistry(), search.NewNull(), f.cm, zap.NewNop())
			restarted.BeginParallelBatch()
			result, err := restarted.ReconcileRepoCtx(t.Context(), f.entry, f.idx.FileMtimes())
			require.NoError(t, err)
			require.Contains(t, result.RearmedDeferredPasses, graph.DeferredPassResolve)
			require.NoError(t, restarted.RunPreEnrichResolve(t.Context(), nil, nil))
			restarted.RunDeferredPassesAllResult(t.Context())
			restarted.EndBatch()

			for from, to := range map[string]string{"repo/main.go::Added": "repo/main.go::Target", "repo/other.go::Use": "repo/main.go::Added"} {
				edges := f.store.GetOutEdges(from)
				require.Len(t, edges, 1)
				require.Equal(t, to, edges[0].To)
			}
			_, owed = graph.FindRepoWork(f.store.RepoWork("repo"), graph.RepoWorkDeferredPasses)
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
