package store_sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	sqlite "modernc.org/sqlite"
)

type shadowDeleteProbe struct{ fire func(string) }

var shadowDeleteObserver atomic.Pointer[shadowDeleteProbe]
var shadowDeleteRegister sync.Once

func installShadowDeleteFunction(t *testing.T) {
	t.Helper()
	shadowDeleteRegister.Do(func() {
		err := sqlite.RegisterScalarFunction("gortex_test_shadow_delete", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			if p := shadowDeleteObserver.Load(); p != nil {
				p.fire(args[0].(string))
			}
			return int64(0), nil
		})
		require.NoError(t, err)
	})
}

func shadowEvictionFixture(t *testing.T, n int) (*Store, []*graph.Node) {
	t.Helper()
	installShadowDeleteFunction(t)
	s, err := Open(filepath.Join(t.TempDir(), "shadow.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	nodes := make([]*graph.Node, n)
	for i := range nodes {
		nodes[i] = &graph.Node{ID: fmt.Sprintf("shadow::N%05d", i), Kind: graph.KindFunction, Name: fmt.Sprintf("N%d", i), FilePath: "shadow::source.go", RepoPrefix: "shadow", Language: "go"}
	}
	s.AddBatch(nodes, nil)
	return s, nodes
}

func shadowDeleteTrigger(t *testing.T, s *Store, table, value string) {
	t.Helper()
	_, err := s.writerDB.Exec(`CREATE TRIGGER test_shadow_delete BEFORE DELETE ON ` + table + ` BEGIN SELECT gortex_test_shadow_delete(` + value + `); END`)
	require.NoError(t, err)
	t.Cleanup(func() { shadowDeleteObserver.Store(nil) })
}

func TestShadowReplacementAdmitsForegroundWriter(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprint(bounded), func(t *testing.T) {
			s, nodes := shadowEvictionFixture(t, 1024)
			_, checkout := beginGenerationEvictionHandle(t, s, 1)
			entered := make(chan struct{})
			releaseFirst := make(chan struct{})
			foregroundDone := make(chan struct{})
			var releaseOnce sync.Once
			unpark := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
			evictCtx, cancelEviction := context.WithTimeout(t.Context(), 5*time.Second)
			var triggerCalls atomic.Int64
			shadowDeleteObserver.Store(&shadowDeleteProbe{fire: func(string) {
				switch triggerCalls.Add(1) {
				case 1:
					close(entered)
					select {
					case <-releaseFirst:
					case <-evictCtx.Done():
					}
				case int64(shadowEvictBatchRows) + 1:
					// A bounded delete has released the writer gate before
					// this row. An unbounded delete still holds it: retain
					// that hold until the foreground attempt has returned.
					select {
					case <-foregroundDone:
					case <-evictCtx.Done():
					}
				}
			}})
			shadowDeleteTrigger(t, s, "nodes", "OLD.id")
			type result struct {
				n, e    int
				err     error
				elapsed time.Duration
			}
			done := make(chan struct{})
			var eviction result
			var foregroundStarted bool
			var cancelForeground context.CancelFunc
			go func() {
				defer close(done)
				start := time.Now()
				var n, e int
				var err error
				if bounded {
					n, e, err = s.EvictRepoForShadowReplacement(evictCtx, "shadow", nil)
				} else {
					n, e, err = s.evictByPredicateResult(evictRepoPredicate, "shadow", evictThisGeneration)
				}
				eviction = result{n, e, err, time.Since(start)}
			}()
			t.Cleanup(func() {
				if cancelForeground != nil {
					cancelForeground()
				}
				cancelEviction()
				unpark()
				if foregroundStarted {
					select {
					case <-foregroundDone:
					case <-time.After(5 * time.Second):
						t.Error("foreground writer failed to join")
					}
				}
				select {
				case <-done:
					r := eviction
					t.Logf("eviction joined: bounded=%v nodes=%d edges=%d elapsed=%s triggers=%d err=%v", bounded, r.n, r.e, r.elapsed, triggerCalls.Load(), r.err)
				case <-time.After(5 * time.Second):
					t.Error("eviction failed to join")
				}
			})
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("eviction never entered real SQL delete")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 750*time.Millisecond)
			cancelForeground = cancel
			start := time.Now()
			phase := "write_gate"
			phaseStart := start
			var gateElapsed, beginElapsed, insertElapsed, commitElapsed time.Duration
			triggersAtStart := triggerCalls.Load()
			var err error
			var foreground time.Duration
			var triggersAtAdmission int64
			foregroundStarted = true
			go func() {
				defer close(foregroundDone)
				err = s.writeMu.LockContext(ctx)
				gateElapsed = time.Since(phaseStart)
				triggersAtAdmission = triggerCalls.Load()
				if err == nil {
					phase = "begin_write"
					phaseStart = time.Now()
					tx, txErr := checkout.beginWriteContext(ctx)
					beginElapsed = time.Since(phaseStart)
					if txErr == nil {
						phase = "insert"
						phaseStart = time.Now()
						_, txErr = tx.ExecContext(ctx, `INSERT INTO nodes(id,view_gen,kind,name,file_path,repo_prefix) VALUES(?,?,?,?,?,?)`, "checkout::write", checkout.viewGen, "function", "Write", "checkout::write.go", "checkout")
						insertElapsed = time.Since(phaseStart)
						if txErr == nil {
							phase = "commit"
							phaseStart = time.Now()
							txErr = tx.Commit()
							commitElapsed = time.Since(phaseStart)
						} else {
							_ = tx.Rollback()
						}
					}
					if txErr == nil {
						checkout.finishAnalysisMutationLocked(true)
					}
					s.writeMu.Unlock()
					err = txErr
				}
				foreground = time.Since(start)
				cancel()
			}()
			// The first SQL row remains parked until this fixture's only
			// foreground writer is positively witnessed in the gate queue.
			for s.writeMu.waiting() == 0 && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			require.Positive(t, s.writeMu.waiting(), "foreground writer never queued behind the first delete")
			unpark()
			select {
			case <-foregroundDone:
			case <-time.After(5 * time.Second):
				t.Fatal("foreground writer did not finish")
			}
			t.Logf("foreground: bounded=%v phase=%s err=%v total=%s gate=%s begin=%s insert=%s commit=%s triggers_start=%d triggers_admission=%d triggers_end=%d", bounded, phase, err, foreground, gateElapsed, beginElapsed, insertElapsed, commitElapsed, triggersAtStart, triggersAtAdmission, triggerCalls.Load())
			if bounded {
				require.NoError(t, err)
				require.NotNil(t, checkout.GetNode("checkout::write"))
			} else {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("eviction did not finish")
			}
			r := eviction
			require.NoError(t, r.err)
			require.Equal(t, len(nodes), r.n)
			require.Zero(t, r.e)
			require.Zero(t, s.NodeCount())
			t.Logf("bounded=%v nodes=%d total=%s foregroundSQL=%s", bounded, r.n, r.elapsed, foreground)
		})
	}
}

func TestShadowReplacementRetiresLateIncomingEdges(t *testing.T) {
	s, nodes := shadowEvictionFixture(t, 600)
	survivor := &graph.Node{ID: "other::survivor", Kind: graph.KindFunction, Name: "Survivor", FilePath: "other::file.go", RepoPrefix: "other"}
	s.AddNode(survivor)
	edges := make([]*graph.Edge, 600)
	for i := range edges {
		edges[i] = &graph.Edge{From: survivor.ID, To: nodes[i].ID, Kind: graph.EdgeCalls, Line: i + 1}
	}
	s.AddBatch(nil, edges)
	entered := make(chan struct{})
	release := make(chan struct{})
	deletes := 0 // fires in the batch after the one that holds nodes[0]
	var releaseOnce sync.Once
	unpark := func() { releaseOnce.Do(func() { close(release) }) }
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	shadowDeleteObserver.Store(&shadowDeleteProbe{fire: func(string) {
		if deletes++; deletes == 257 {
			close(entered)
			<-release
		}
	}})
	shadowDeleteTrigger(t, s, "edges", "CAST(OLD.id AS TEXT)")
	done := make(chan error, 1)
	wrote := make(chan struct{})
	var writerStarted bool
	t.Cleanup(func() {
		cancel()
		unpark()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("retirement did not join")
		}
		if writerStarted {
			select {
			case <-wrote:
			case <-time.After(5 * time.Second):
				t.Error("late writer did not join")
			}
		}
	})
	go func() {
		n, e, err := s.EvictRepoForShadowReplacement(ctx, "shadow", nil)
		if err == nil && (n != 600 || e != 601) {
			err = fmt.Errorf("counts %d/%d, want600/601", n, e)
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no edge deletion")
	}
	writerStarted = true
	go func() {
		s.AddEdge(&graph.Edge{From: survivor.ID, To: nodes[0].ID, Kind: graph.EdgeCalls, Line: 9999})
		close(wrote)
	}()
	// Positively witness an actual sibling drain writer queued before releasing
	// the first delete batch. It must commit before the next retirement step.
	deadline := time.Now().Add(5 * time.Second)
	for s.writeMu.waiting() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	require.Positive(t, s.writeMu.waiting())
	unpark()
	select {
	case <-wrote:
	case <-time.After(5 * time.Second):
		t.Fatal("late edge writer did not complete")
	}
	select {
	case err := <-done:
		done <- err
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("retirement did not finish")
	}
	require.NotNil(t, s.GetNode(survivor.ID))
	require.Equal(t, 1, s.NodeCount())
	require.Zero(t, s.EdgeCount())
}

func TestShadowReplacementCancelInvalidatesPriorProvenanceAndRetries(t *testing.T) {
	s, nodes := shadowEvictionFixture(t, 600)
	require.NoError(t, s.SetRepoIndexState(graph.RepoIndexState{RepoPrefix: "shadow", IndexedSHA: "unchanged-clean-head", NodeCount: 600}))
	_, checkout := beginGenerationEvictionHandle(t, s, 1)
	checkout.AddBatch(nodes, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var count atomic.Int32
	shadowDeleteObserver.Store(&shadowDeleteProbe{fire: func(string) {
		if count.Add(1) == 257 {
			cancel()
		}
	}})
	shadowDeleteTrigger(t, s, "nodes", "OLD.id")
	before, partly := s.RepoRetirements(), false
	n, e, err := s.EvictRepoForShadowReplacement(ctx, "shadow", nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 256, n)
	require.Zero(t, e)
	_, err = s.ReplaceFiles(FileReplacement{Paths: []string{"app/a.go"}, Nodes: []*graph.Node{{ID: "app/a.go", Kind: graph.KindFile, Name: "a.go", FilePath: "app/a.go", RepoPrefix: "app"}}, Retirements: before, Retired: func(cleared func(string) bool) {
		partly = cleared("shadow")
	}})
	require.NoError(t, err)
	require.True(t, partly, "a file replacement learns of a clearing that stopped halfway")
	var states int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM repo_index_state WHERE view_gen=0 AND repo_prefix='shadow'`).Scan(&states))
	require.Zero(t, states)
	require.Equal(t, 600, checkout.NodeCount())
	shadowDeleteObserver.Store(nil)
	n, e, err = s.EvictRepoForShadowReplacement(t.Context(), "shadow", nil)
	require.NoError(t, err)
	require.Equal(t, 344, n)
	require.Zero(t, e)
	require.Equal(t, 1, s.NodeCount(), "the added file")
	require.Equal(t, 600, checkout.NodeCount())
	_, _, err = s.AtGeneration(checkout.viewGen).EvictRepoForShadowReplacement(t.Context(), "shadow", nil)
	require.Error(t, err)
}

func TestShadowReplacementCompletesUnderUnrelatedWriters(t *testing.T) {
	s, nodes := shadowEvictionFixture(t, 600)
	_, checkout := beginGenerationEvictionHandle(t, s, 1)
	anchors := []*graph.Node{{ID: "other::A", Kind: graph.KindFunction, Name: "A", FilePath: "other::a.go", RepoPrefix: "other"}, {ID: "other::B", Kind: graph.KindFunction, Name: "B", FilePath: "other::b.go", RepoPrefix: "other"}}
	s.AddBatch(anchors, nil)
	checkout.AddBatch(anchors, nil)
	edges := make([]*graph.Edge, 8000)
	for i := range edges {
		edges[i] = &graph.Edge{From: anchors[0].ID, To: anchors[1].ID, Kind: graph.EdgeCalls, Line: i + 1}
	}
	s.AddBatch(nil, edges)
	checkout.AddBatch(nil, edges)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	var baseWrites, checkoutWrites atomic.Int32
	var producerErrorMu sync.Mutex
	var producerErrors []string
	producerErrorSnapshot := func() []string {
		producerErrorMu.Lock()
		defer producerErrorMu.Unlock()
		return append([]string(nil), producerErrors...)
	}
	for _, producer := range []struct {
		name  string
		store *Store
		count *atomic.Int32
	}{{"base", s, &baseWrites}, {"checkout", checkout, &checkoutWrites}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ctx.Err() == nil; i++ {
				node := *anchors[0]
				node.Name = fmt.Sprint(i)
				if err := producer.store.AddBatchChecked([]*graph.Node{&node}, []*graph.Edge{{From: anchors[0].ID, To: anchors[1].ID, Kind: graph.EdgeCalls, Line: 10000 + i}}); err != nil {
					producerErrorMu.Lock()
					producerErrors = append(producerErrors, fmt.Sprintf("%s: %v", producer.name, err))
					producerErrorMu.Unlock()
					return
				}
				producer.count.Add(1)
			}
		}()
	}
	joined := make(chan struct{})
	go func() { wg.Wait(); close(joined) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("producer did not join")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for (baseWrites.Load() < 2 || checkoutWrites.Load() < 2) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	t.Logf("producer qualification: base_commits=%d checkout_commits=%d errors=%v context=%v", baseWrites.Load(), checkoutWrites.Load(), producerErrorSnapshot(), ctx.Err())
	require.GreaterOrEqual(t, baseWrites.Load(), int32(2))
	require.GreaterOrEqual(t, checkoutWrites.Load(), int32(2))
	beforeBase, beforeCheckout := baseWrites.Load(), checkoutWrites.Load()
	// This is an algorithm-completion fixture cap, not a foreground latency
	// promise. Host and race slack allow slow fixture completion while both
	// checked producers must keep committing.
	attempt, cancelAttempt := context.WithTimeout(t.Context(), testTimingSlack(2*time.Second))
	defer cancelAttempt()
	start := time.Now()
	n, e, err := s.EvictRepoForShadowReplacement(attempt, "shadow", nil)
	t.Logf("retirement attempt: elapsed=%s nodes_removed=%d edges_removed=%d base_commits=%d checkout_commits=%d attempt_context=%v producer_context=%v errors=%v returned_error=%v", time.Since(start), n, e, baseWrites.Load()-beforeBase, checkoutWrites.Load()-beforeCheckout, attempt.Err(), ctx.Err(), producerErrorSnapshot(), err)
	require.Empty(t, producerErrorSnapshot())
	require.NoError(t, err)
	require.Equal(t, len(nodes), n)
	require.Zero(t, e)
	require.NoError(t, ctx.Err(), "producers were stopped before retirement completed")
	require.Greater(t, baseWrites.Load(), beforeBase)
	require.Greater(t, checkoutWrites.Load(), beforeCheckout)
	t.Logf("total=%s removed=%d active base commits=%d checkout commits=%d", time.Since(start), n, baseWrites.Load()-beforeBase, checkoutWrites.Load()-beforeCheckout)
	cancel()
	<-joined
	require.Empty(t, producerErrorSnapshot())
	require.Equal(t, 2, s.NodeCount())
	require.Equal(t, 2, checkout.NodeCount())
	require.GreaterOrEqual(t, s.EdgeCount(), 8000)
	require.GreaterOrEqual(t, checkout.EdgeCount(), 8000)
}

func TestShadowReplacementTracksRetargetBehindPhysicalCursor(t *testing.T) {
	for _, managed := range []bool{false, true} {
		t.Run(fmt.Sprint(managed), func(t *testing.T) {
			base, nodes := shadowEvictionFixture(t, 600)
			s := base
			if managed {
				_, s = beginGenerationEvictionHandle(t, base, 1)
				require.NoError(t, s.AddBatchChecked(nodes, nil))
			}
			survivor := &graph.Node{ID: "other::survivor", Kind: graph.KindFunction, Name: "Survivor", FilePath: "other::file.go", RepoPrefix: "other"}
			s.AddNode(survivor)
			oldTo := graph.UnresolvedMarker + "Missing"
			oldEdge := &graph.Edge{From: survivor.ID, To: oldTo, Kind: graph.EdgeCalls, Line: 9999}
			s.AddEdge(oldEdge)
			edges := make([]*graph.Edge, 700)
			for i := range edges {
				edges[i] = &graph.Edge{From: survivor.ID, To: nodes[i%600].ID, Kind: graph.EdgeCalls, Line: i + 1}
			}
			s.AddBatch(nil, edges)
			var originalID int64
			require.NoError(t, s.db.QueryRow(`SELECT id FROM edges WHERE view_gen=? AND line=9999`, s.viewGen).Scan(&originalID))
			entered, release := make(chan struct{}), make(chan struct{})
			deletes := 0 // fires in the batch after the one that holds nodes[0]
			var releaseOnce sync.Once
			unpark := func() { releaseOnce.Do(func() { close(release) }) }
			shadowDeleteObserver.Store(&shadowDeleteProbe{fire: func(string) {
				if deletes++; deletes == 357 {
					close(entered)
					<-release
				}
			}})
			shadowDeleteTrigger(t, s, "edges", "CAST(OLD.id AS TEXT)")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			retargeted := make(chan error, 1)
			var writerStarted bool
			t.Cleanup(func() {
				cancel()
				unpark()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("evict join")
				}
				if writerStarted {
					select {
					case <-retargeted:
					case <-time.After(5 * time.Second):
						t.Error("retarget join")
					}
				}
			})
			go func() {
				n, e, err := s.EvictRepoForShadowReplacement(ctx, "shadow", nil)
				if err == nil && (n != 600 || e != 701) {
					err = fmt.Errorf("removed %d/%d want600/701", n, e)
				}
				done <- err
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("no deletion witness")
			}
			writerStarted = true
			go func() {
				stats, err := s.reindexEdgesSetOriented([]graph.EdgeReindex{{OldTo: oldTo, Edge: &graph.Edge{From: survivor.ID, To: nodes[0].ID, Kind: graph.EdgeCalls, Line: 9999}}})
				if err == nil && stats.updatedRows != 1 {
					err = fmt.Errorf("not an in-place UPDATE: %+v", stats)
				}
				retargeted <- err
			}()
			deadline := time.Now().Add(5 * time.Second)
			for s.writeMu.waiting() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			require.Positive(t, s.writeMu.waiting())
			unpark()
			select {
			case err := <-retargeted:
				retargeted <- err
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("retarget stalled")
			}
			select {
			case err := <-done:
				done <- err
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("eviction stalled")
			}
			require.Positive(t, s.shadowEndpointRevision().Load())
			require.Zero(t, s.EdgeCount())
			require.Equal(t, 1, s.NodeCount())
			t.Logf("retargeted actual physical edge %d behind first scan page; surviving edges=0", originalID)
		})
	}
}

func TestShadowReplacementHighFanoutWithoutEndpointIndexes(t *testing.T) {
	s, nodes := shadowEvictionFixture(t, 3)
	_, checkout := beginGenerationEvictionHandle(t, s, 1)
	checkout.AddBatch(nodes, nil)
	survivor := &graph.Node{ID: "other::survivor", Kind: graph.KindFunction, Name: "Survivor", FilePath: "other::file.go", RepoPrefix: "other"}
	s.AddNode(survivor)
	edges := make([]*graph.Edge, 4000)
	for i := range edges {
		from, to := survivor.ID, nodes[0].ID
		if i%2 == 0 {
			from, to = nodes[1].ID, survivor.ID
		}
		edges[i] = &graph.Edge{From: from, To: to, Kind: graph.EdgeCalls, Line: i + 1}
	}
	s.AddBatch(nil, edges)
	checkout.AddBatch(nil, edges)
	require.NoError(t, s.UpsertSymbolFTS(nodes[0].ID, "Witness"))
	_, err := s.writerDB.Exec(`INSERT INTO semantic_binding_types(view_gen,repo_prefix,file_path,line,name,type_name) VALUES(0,'shadow','shadow::source.go',1,'N0','int'),(0,'other','other::file.go',1,'Survivor','int'); INSERT INTO file_index_failures(view_gen,repo_prefix,file_path,error) VALUES(0,'shadow','shadow::source.go','old failure'),(0,'other','other::file.go','kept')`)
	require.NoError(t, err)
	for _, index := range []string{"edges_by_from", "edges_by_to"} {
		_, err = s.writerDB.Exec(`DROP INDEX ` + index)
		require.NoError(t, err)
	}
	buildMinimalAnalysisGeneration(t, s, "shadow-analysis", 0, true)
	before := s.AnalysisMutationRevision()
	baseToken, checkoutToken := s.BeginMutationReceipt(), checkout.BeginMutationReceipt()
	n, e, err := s.EvictRepoForShadowReplacement(t.Context(), "shadow", nil)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.Equal(t, 4000, e)
	require.Equal(t, 1, s.NodeCount())
	require.Zero(t, s.EdgeCount())
	require.Equal(t, 3, checkout.NodeCount())
	require.Equal(t, 4000, checkout.EdgeCount())
	require.Greater(t, s.AnalysisMutationRevision(), before)
	receipt := s.EndMutationReceipt(baseToken)
	require.True(t, receipt.Complete)
	require.True(t, receipt.ResolutionRelevant)
	require.Contains(t, receipt.TargetIDs, nodes[0].ID)
	untouched := checkout.EndMutationReceipt(checkoutToken)
	require.True(t, untouched.Complete)
	require.False(t, untouched.ResolutionRelevant)
	count, err := s.SymbolFTSCount()
	require.NoError(t, err)
	require.Equal(t, 1, count, "FTS reset remains the caller's separate operation")
	for _, table := range []string{"semantic_binding_types", "file_index_failures"} {
		var count int
		require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE view_gen=0 AND repo_prefix='shadow'`).Scan(&count))
		require.Zero(t, count)
		require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE view_gen=0 AND repo_prefix='other'`).Scan(&count))
		require.Equal(t, 1, count)
	}
}

func TestShadowEndpointRevisionIgnoresPositiveWritesAndRollback(t *testing.T) {
	s, _ := shadowEvictionFixture(t, 0)
	_, checkout := beginGenerationEvictionHandle(t, s, 1)
	old := graph.UnresolvedMarker + "Missing"
	seed := &graph.Edge{From: "other::Caller", To: old, Kind: graph.EdgeCalls, FilePath: "other::file.go", Line: 1}
	batch := []graph.EdgeReindex{{OldTo: old, Edge: &graph.Edge{From: seed.From, To: "other::Target", Kind: seed.Kind, FilePath: seed.FilePath, Line: seed.Line}}}
	checkout.AddEdge(seed)
	stats, err := checkout.reindexEdgesSetOriented(batch)
	require.NoError(t, err)
	require.Equal(t, 1, stats.updatedRows)
	require.Zero(t, s.baseEdgeEndpointRevision.Load())
	require.Equal(t, uint64(1), checkout.shadowEndpointRevision().Load())
	_, other := beginGenerationEvictionHandle(t, s, 2)
	require.Zero(t, other.shadowEndpointRevision().Load())
	s.AddEdge(seed)
	secondSeed := *seed
	secondSeed.Line = 2
	checkout.AddEdge(&secondSeed)
	secondBatch := []graph.EdgeReindex{{OldTo: old, Edge: &graph.Edge{From: seed.From, To: "other::SecondTarget", Kind: seed.Kind, FilePath: seed.FilePath, Line: 2}}}
	_, err = s.writerDB.Exec(`CREATE TRIGGER reject_test_retarget BEFORE UPDATE OF to_key ON edges BEGIN SELECT RAISE(ABORT,'controlled rollback'); END`)
	require.NoError(t, err)
	_, err = s.reindexEdgesSetOriented(batch)
	require.Error(t, err)
	require.Zero(t, s.baseEdgeEndpointRevision.Load())
	_, err = checkout.reindexEdgesSetOriented(secondBatch)
	require.Error(t, err)
	require.Equal(t, uint64(1), checkout.shadowEndpointRevision().Load(), "rolled-back positive endpoint update advanced its clock")
	_, err = s.writerDB.Exec(`DROP TRIGGER reject_test_retarget`)
	require.NoError(t, err)
	stats, err = s.reindexEdgesSetOriented(batch)
	require.NoError(t, err)
	require.Equal(t, 1, stats.updatedRows)
	require.Equal(t, uint64(1), s.baseEdgeEndpointRevision.Load())
}

func TestShadowEvictStepNormalizesOnlyCanceledCompletedTransactions(t *testing.T) {
	for _, stage := range []string{"mutate", "invalidation", "commit"} {
		t.Run(stage, func(t *testing.T) {
			for _, canceled := range []bool{false, true} {
				name := "live"
				if canceled {
					name = "canceled"
				}
				t.Run(name, func(t *testing.T) {
					s, _ := shadowEvictionFixture(t, 0)
					s.analysisGenerationPresent = stage == "invalidation"
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					n, err := s.shadowEvictStep(ctx, func(tx *sql.Tx) (int, *sqliteMutationReceiptAccumulator, error) {
						// Complete rollback before the selected operation, without
						// depending on database/sql's rollback goroutine scheduling.
						if err := tx.Rollback(); err != nil {
							return 0, nil, err
						}
						if canceled {
							cancel()
						}
						switch stage {
						case "mutate":
							_, err := tx.Exec(`SELECT 1`)
							return 0, nil, err
						case "invalidation":
							// A successful mutation with a positive count forces the
							// next SQL call through invalidateAnalysisViewTx.
							return 1, nil, nil
						default:
							return 0, nil, nil
						}
					})
					require.Zero(t, n)
					if canceled {
						require.ErrorIs(t, err, context.Canceled)
					} else {
						require.ErrorIs(t, err, sql.ErrTxDone)
					}
				})
			}
		})
	}
}

func TestShadowEvictStepKeepsARealErrorWhenACancelRacesIt(t *testing.T) {
	s, _ := shadowEvictionFixture(t, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sentinel := errors.New("controlled write failure")
	n, err := s.shadowEvictStep(ctx, func(*sql.Tx) (int, *sqliteMutationReceiptAccumulator, error) {
		// The cancel lands while the transaction is still open, so only the
		// real error, not a completed transaction, reaches the normalizer.
		cancel()
		return 0, nil, sentinel
	})
	require.Zero(t, n)
	require.ErrorIs(t, err, sentinel)
	require.NotErrorIs(t, err, context.Canceled)
}

func TestShadowReplacementDoesNotReadUnrelatedEdges(t *testing.T) {
	s, nodes := shadowEvictionFixture(t, 3)
	s.AddEdge(&graph.Edge{From: "other::a", To: nodes[0].ID, Kind: graph.EdgeCalls, Line: 1})
	// A text generation makes any page that reads this row fail to scan.
	writeTextEdges(t, s.writerDB)
	_, err := s.writerDB.Exec(`INSERT INTO edges_text(from_id,to_id,kind,view_gen) VALUES('other::a','other::b','calls','unread')`)
	require.NoError(t, err)
	n, e, err := s.EvictRepoForShadowReplacement(t.Context(), "shadow", nil)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	require.Equal(t, 1, e)
}

func TestShadowReplacementReceiptNamesBothEndpointsAfterCancel(t *testing.T) {
	n0, n1 := "shadow::N00000", "shadow::N00001"
	for name, edges := range map[string][]*graph.Edge{
		"from": {{From: n0, To: n1, Kind: graph.EdgeCalls}, {From: n0, To: "other::x", Kind: graph.EdgeCalls}},
		"to":   {{From: n1, To: n0, Kind: graph.EdgeCalls}, {From: "other::x", To: n0, Kind: graph.EdgeCalls}},
	} {
		t.Run(name, func(t *testing.T) {
			defer SetShadowEvictBatchRowsForTest(1)()
			s, _ := shadowEvictionFixture(t, 2)
			s.AddBatch(nil, edges)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			deletes := 0
			shadowDeleteObserver.Store(&shadowDeleteProbe{fire: func(string) {
				if deletes++; deletes == 2 {
					cancel()
				}
			}})
			shadowDeleteTrigger(t, s, "edges", "CAST(OLD.id AS TEXT)")
			token := s.BeginMutationReceipt()
			_, removed, err := s.EvictRepoForShadowReplacement(ctx, "shadow", nil)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, 1, removed)
			receipt := s.EndMutationReceipt(token)
			require.Contains(t, receipt.TargetIDs, n0)
			require.Contains(t, receipt.TargetIDs, n1)
		})
	}
}

// A file replacement learns of a repository cleared after its edges were read,
// also while the clearing still runs.
func TestReplaceFilesReportsRepositoriesClearedSince(t *testing.T) {
	s, _ := shadowEvictionFixture(t, 1)
	caller := &graph.Node{ID: "app/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "app/a.go", RepoPrefix: "app", Language: "go"}
	cleared := func(since uint64) (out []string) {
		_, err := s.ReplaceFiles(FileReplacement{
			Paths: []string{caller.FilePath}, Nodes: []*graph.Node{caller}, Retirements: since,
			Retired: func(cleared func(string) bool) {
				for _, repo := range []string{"app", "shadow"} {
					if cleared(repo) {
						out = append(out, repo)
					}
				}
			},
		})
		require.NoError(t, err)
		return out
	}
	before := s.RepoRetirements()
	require.Empty(t, cleared(before))

	refused := errors.New("refused")
	refuse := func(during []string) {
		t.Helper()
		n, e, err := s.EvictRepoForShadowReplacement(t.Context(), "shadow", func() error {
			require.Equal(t, during, cleared(before))
			return refused
		})
		require.ErrorIs(t, err, refused)
		require.Zero(t, n+e)
	}
	refuse([]string{"shadow"})
	require.Empty(t, cleared(before), "nothing left")
	ctx, cancel := context.WithCancel(t.Context())
	_, _, err := s.EvictRepoForShadowReplacement(ctx, "shadow", func() error { cancel(); return nil })
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, cleared(before), "canceled before the first row left")

	_, _, err = s.EvictRepoForShadowReplacement(t.Context(), "shadow", func() error {
		require.Equal(t, []string{"shadow"}, cleared(s.RepoRetirements()))
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"shadow"}, cleared(before))
	require.Empty(t, cleared(s.RepoRetirements()))

	refuse([]string{"shadow"})
	require.Equal(t, []string{"shadow"}, cleared(before), "the clearing before the refused one")
}
