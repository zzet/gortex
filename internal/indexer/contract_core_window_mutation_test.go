package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// contractLaneMutation runs one mutation body through the Indexer's own lane
// or the MultiIndexer's repository lane of the fixture repository, and
// overtakes it, when asked, with a newer mutation of the same owner admitted
// as the body ends.
type contractLaneMutation struct {
	f    *contractJobFixture
	idx  *Indexer
	lane string
}

func newContractLaneMutation(t *testing.T, f *contractJobFixture, lane string) *contractLaneMutation {
	t.Helper()
	f.mi.mu.RLock()
	idx := f.mi.indexers["fixture"]
	f.mi.mu.RUnlock()
	require.NotNil(t, idx)
	return &contractLaneMutation{f: f, idx: idx, lane: lane}
}

// overtake admits a newer mutation of the lane's owner and waits until the
// running one is superseded; the returned func abandons the newer receipt.
func (m *contractLaneMutation) overtake() func() {
	authority, target := m.idx.outputGenerationAuthority(), m.idx.legacyOutputTarget()
	if m.lane == "multi_indexer" {
		authority = m.f.mi.outputGenerationAuthority()
		target = legacyOutputTargetFor(outputStoreIdentity(m.f.mi.graph), "fixture", m.f.mi.repoRootPath("fixture"), "prefix:fixture")
	}
	newer := make(chan *OutputMutationReceipt, 1)
	issued := authority.Stats().Issued
	go func() {
		receipt, err := authority.Begin(context.Background(), OutputEntryIndexFile, target)
		if err != nil {
			receipt = nil
		}
		newer <- receipt
	}()
	for deadline := time.Now().Add(10 * time.Second); authority.Stats().Issued == issued && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	return func() {
		if receipt := <-newer; receipt != nil {
			receipt.Abandon()
		}
	}
}

func (m *contractLaneMutation) run(ctx context.Context, body func(func(*OutputSourceContent)) error) error {
	if m.lane == "multi_indexer" {
		return m.f.mi.withRepositoryOutputGenerationSource(ctx, "fixture", OutputEntryRepositoryReconcileLane, body)
	}
	return m.idx.withOutputGenerationSource(ctx, OutputEntryRepositoryReconcileLane, body)
}

// patch rewrites the fixture file name and applies it in the lane's body.
func (m *contractLaneMutation) patch(t *testing.T, name, text string) (string, func() error) {
	t.Helper()
	path := filepath.Join(m.f.root, name)
	writeFile(t, path, text)
	future := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, future, future))
	return path, func() error {
		_, err := m.idx.incrementalPointWatcherPath(m.idx.rootPath, path)
		return err
	}
}

// TestContractOvertakenApplySettlesInOneEvent: a mutation overtaken after
// its body completed every core write settles its receipts before closing
// their windows, on both lanes. The settle closes the windows it settles, so
// the close and the settled flip land as one receipt event, and a contract
// job woken by it reads the final stamp: it asks once and publishes. The close
// after the settle closes only a window the settle could not, one whose path a
// later receipt write moved (here, a refused one), and a full scan taken
// during the body is never reused for the settled state.
func TestContractOvertakenApplySettlesInOneEvent(t *testing.T) {
	const owner = "fixture/consts.go"
	for _, lane := range []string{"indexer", "multi_indexer"} {
		for _, row := range []struct {
			name string
			// moved refuses a receipt write of the path after the staging:
			// the seq moves past the one the mutation staged, its window
			// stays open.
			moved bool
		}{{"settled_and_closed", false}, {"seq_moved_under_its_window", true}} {
			t.Run(lane+"/"+row.name, func(t *testing.T) {
				f := newRouteConstantFixture(t)
				m := newContractLaneMutation(t, f, lane)
				consts := jobConsts + "// overtaken\n"
				_, apply := m.patch(t, "consts.go", consts)
				scanner := newFixtureScanner(t, f)
				staged, proceed := make(chan struct{}), make(chan struct{})
				var during ContractFollowupScan
				var eventsBefore uint64
				var abandon func()
				key, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
				require.NoError(t, err)
				require.True(t, found)
				body := func(func(*OutputSourceContent)) error {
					if err := apply(); err != nil {
						return err
					}
					// The apply's receipt and window move, the attachment key
					// does not.
					f.restoreKey(key)
					if row.moved {
						current, _, err := f.store.ContractBoundaryReceiptContext(context.Background(), "fixture", "", owner)
						if err != nil {
							return err
						}
						stale := *current
						stale.Fingerprint = "refused"
						if err := f.store.AcceptContractBoundaryReceiptsContext(context.Background(), []graph.ContractBoundaryReceipt{stale}); !errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
							t.Errorf("an accept of another row is refused: %v", err)
						}
					}
					var err error
					during, err = scanner.scan(context.Background(), nil)
					if err != nil {
						return err
					}
					eventsBefore, _ = f.store.ContractReceiptEvents()
					close(staged)
					<-proceed
					abandon = m.overtake()
					return nil
				}
				done := make(chan error, 1)
				var woke, asks int
				var atWake ContractReceiptStamp
				if row.moved {
					close(proceed)
					done <- m.run(t.Context(), body)
				} else {
					// The job is captured before the apply begins and runs
					// while its window is open; the apply is overtaken while
					// the job waits on it.
					f.adjust = func(*ContractFollowupSnapshot) {
						go func() { done <- m.run(context.Background(), body) }()
						<-staged
					}
					f.onWait = func() {
						select {
						case <-proceed:
						default:
							close(proceed)
						}
					}
					hooks := &contractConvergenceHooks{
						roundWait: 5 * time.Second,
						woke: func() {
							woke++
							scan, err := newFixtureScanner(t, f).scan(context.Background(), []string{owner})
							if err == nil {
								atWake = scan.Stamps[owner]
							}
						},
						beforeAsk: func() { asks++ },
					}
					report, err := f.job(hooks, contractJobDeadline(time.Minute))
					f.onWait = nil
					require.NoError(t, err)
					require.True(t, report.Published)
					require.Equal(t, 1, woke, "the overtaken apply's end woke the job once")
					require.Equal(t, 1, asks, "the woken round asked once")
					require.True(t, atWake.Settled && !atWake.Writing, "the job woke to the final stamp: %+v", atWake)
					require.Equal(t, contractIDs(coldContracts(t, map[string]string{"routes.go": jobRoutes, "consts.go": consts, "helper.go": jobHelper})), contractIDs(f.contracts()))
				}
				err = <-done
				if abandon != nil {
					abandon()
				}
				require.ErrorIs(t, err, ErrOutputMutationReceiptSuperseded)
				require.True(t, during.Stamps[owner].Writing, "the body's windows were open as it ended")
				eventsAfter, _ := f.store.ContractReceiptEvents()
				require.Equal(t, eventsBefore+1, eventsAfter, "the overtaken apply's end is one receipt event")
				final, err := newFixtureScanner(t, f).scan(t.Context(), []string{owner})
				require.NoError(t, err)
				stamp := final.Stamps[owner]
				require.False(t, stamp.Accepted, "an overtaken apply is never accepted")
				require.False(t, stamp.Writing, "its window closed")
				require.True(t, stamp.quiescent())
				require.Equal(t, !row.moved, stamp.Settled, "it settled unless a later receipt write moved its seq")
				reused, err := scanner.scan(t.Context(), nil)
				require.NoError(t, err)
				require.Equal(t, stamp, reused.Stamps[owner], "a full scan after the end sees it, not the scan taken during the body")
				require.Empty(t, f.store.OrphanedContractCoreWindows("fixture"), "a completed body orphans nothing")
			})
		}
	}
}

// TestContractCoreWindowFailedBodyIsMarkedOrphaned: a mutation whose body
// fails after it staged a file's receipt leaves the file's core-write window
// open, on both lanes, and marks it orphaned at the seq that opened it, with
// one line naming the file: nothing of that mutation will close it. The next
// save of the file closes the window and drops the mark.
func TestContractCoreWindowFailedBodyIsMarkedOrphaned(t *testing.T) {
	const owner = "fixture/consts.go"
	for _, lane := range []string{"indexer", "multi_indexer"} {
		t.Run(lane, func(t *testing.T) {
			f := newRouteConstantFixture(t)
			m := newContractLaneMutation(t, f, lane)
			core, logs := observer.New(zapcore.InfoLevel)
			m.idx.logger = zap.New(core)
			_, apply := m.patch(t, "consts.go", jobConsts+"// a failed apply\n")
			events, _ := f.store.ContractCoreOrphanEvents()
			err := m.run(t.Context(), func(func(*OutputSourceContent)) error {
				if err := apply(); err != nil {
					return err
				}
				return errors.New("injected body failure")
			})
			require.ErrorContains(t, err, "injected body failure")
			stamps, scanErr := newFixtureScanner(t, f).scan(t.Context(), []string{owner})
			require.NoError(t, scanErr)
			stamp := stamps.Stamps[owner]
			require.True(t, stamp.Writing, "a failed body leaves its window open")
			orphaned := f.store.OrphanedContractCoreWindows("fixture")
			require.Len(t, orphaned, 1)
			require.Equal(t, owner, orphaned[0].Path)
			require.Equal(t, stamp.Seq, orphaned[0].OpenerSeq, "marked at the seq that opened the window")
			require.Equal(t, orphaned, f.store.OpenContractCoreWindows("fixture"), "the only open window is the orphaned one")
			now, _ := f.store.ContractCoreOrphanEvents()
			require.Equal(t, events+1, now, "the mark is one orphan event")
			lines := logs.FilterMessage("contract journal orphaned").All()
			require.Len(t, lines, 1)
			require.Equal(t, []any{owner}, lines[0].ContextMap()["paths"])

			f.save("consts.go", jobConsts+"// saved again\n")
			require.Empty(t, f.store.OrphanedContractCoreWindows("fixture"), "the next save of the file drops the mark")
			require.Empty(t, f.store.OpenContractCoreWindows("fixture"), "and closes the window")
		})
	}
}

// TestContractLandedOvertakenPatchWithNoOpSuccessorLeavesNoPendingHeader: a
// point patch lands every core write, then a newer generation of the same file
// overtakes it (one save arriving as several notifications), so its receipts
// are settled, never accepted. The newer generation finds the persisted
// receipt already matching and patches nothing. Nothing then accepts the
// settled receipts: the namespace header stays pending until the stuck repair
// rebuilds the baseline, whose accept marks the namespace's membership unknown
// and sends the next contract job cold. After the no-op successor the header
// must be accepted, on both lanes, with no open window left for the repair.
func TestContractLandedOvertakenPatchWithNoOpSuccessorLeavesNoPendingHeader(t *testing.T) {
	for _, lane := range []string{"indexer", "multi_indexer"} {
		t.Run(lane, func(t *testing.T) {
			f := newRouteConstantFixture(t)
			// The fixture's baseline leaves namespace-wide work pending, which
			// is the baseline's own to certify; a published job consumes it.
			initial, err := f.job(nil, nil)
			require.NoError(t, err)
			require.True(t, initial.Published)
			m := newContractLaneMutation(t, f, lane)
			_, apply := m.patch(t, "consts.go", jobConsts+"// landed, then overtaken by a no-op\n")
			err = m.run(t.Context(), func(func(*OutputSourceContent)) error {
				if err := apply(); err != nil {
					return err
				}
				journal := m.idx.contractCoreInputs
				require.NotNil(t, journal)
				journal.settle()
				journal.written()
				return errPatchLandedSuperseded
			})
			require.ErrorIs(t, err, errMutationSuperseded)
			// Precondition: the landed pass left the header pending on its own
			// settled, closed file, with no namespace-wide work.
			pending, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found)
			require.False(t, pending.Accepted, "the landed, overtaken pass leaves the header pending")
			work, err := f.store.PendingContractWorkForScopeContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			var paths []string
			for _, row := range work {
				require.NotEqual(t, "fixture/", row.FilePath, "no namespace-wide work is pending")
				paths = append(paths, row.FilePath)
			}
			require.Contains(t, paths, "fixture/consts.go")
			writes := f.store.ContractReceiptWriteStates("fixture", "", []string{"fixture/consts.go"})
			require.True(t, writes["fixture/consts.go"].Settled)
			require.False(t, writes["fixture/consts.go"].Writing)
			// The overtaking generation: the persisted receipt matches the disk,
			// so its body writes nothing (pointDuplicateSourceContent).
			require.NoError(t, m.run(t.Context(), func(func(*OutputSourceContent)) error { return nil }))

			state, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found)
			require.True(t, state.Accepted, "the namespace header is not left pending for the stuck repair")
			require.Empty(t, f.store.OpenContractCoreWindows("fixture"))
		})
	}
}

// TestContractLandedOvertakenPatchNoContractChangeLeavesNoUnacceptedReceipt:
// an overtaken patch that touches a file with a contract change (moving the
// namespace header pending) and a file with no contract change (which adds no
// pending-work row) settles both receipts and closes their windows. When a
// no-op successor then accepts the settled pending header, it must leave no
// unaccepted receipt row for the repository and checkout (Regression: #2418).
func TestContractLandedOvertakenPatchNoContractChangeLeavesNoUnacceptedReceipt(t *testing.T) {
	const unchangedContractFile = "fixture/helper.go"
	for _, lane := range []string{"indexer", "multi_indexer"} {
		t.Run(lane, func(t *testing.T) {
			f := newRouteConstantFixture(t)
			initial, err := f.job(nil, nil)
			require.NoError(t, err)
			require.True(t, initial.Published)
			m := newContractLaneMutation(t, f, lane)
			_, applyConsts := m.patch(t, "consts.go", jobConsts+"// landed, then overtaken by a no-op\n")
			_, applyHelper := m.patch(t, "helper.go", jobHelper+"// no contract change, landed then overtaken\n")
			err = m.run(t.Context(), func(func(*OutputSourceContent)) error {
				if err := applyConsts(); err != nil {
					return err
				}
				if err := applyHelper(); err != nil {
					return err
				}
				journal := m.idx.contractCoreInputs
				require.NotNil(t, journal)
				journal.settle()
				journal.written()
				return errPatchLandedSuperseded
			})
			require.ErrorIs(t, err, errMutationSuperseded)

			pending, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found)
			require.False(t, pending.Accepted, "the landed, overtaken pass leaves the header pending")
			work, err := f.store.PendingContractWorkForScopeContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			var paths []string
			for _, row := range work {
				require.NotEqual(t, "fixture/", row.FilePath, "no namespace-wide work is pending")
				paths = append(paths, row.FilePath)
			}
			require.Contains(t, paths, "fixture/consts.go")
			require.NotContains(t, paths, unchangedContractFile, "a file with no contract change adds no pending work")
			writes := f.store.ContractReceiptWriteStates("fixture", "", []string{"fixture/consts.go", unchangedContractFile})
			require.True(t, writes["fixture/consts.go"].Settled)
			require.False(t, writes["fixture/consts.go"].Writing)
			require.True(t, writes[unchangedContractFile].Settled)
			require.False(t, writes[unchangedContractFile].Writing)

			// The overtaking generation: persisted receipts match disk, so its
			// body writes nothing and accepts the settled pending header.
			require.NoError(t, m.run(t.Context(), func(func(*OutputSourceContent)) error { return nil }))

			state, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found)
			require.True(t, state.Accepted, "the namespace header is accepted")
			require.Empty(t, f.store.OpenContractCoreWindows("fixture"))
			stamps, err := f.store.ContractBoundaryReceiptStampsContext(t.Context(), "fixture", "", nil)
			require.NoError(t, err)
			require.Contains(t, stamps, unchangedContractFile)
			for path, stamp := range stamps {
				require.True(t, stamp.Accepted, "receipt %s must be accepted once the header is accepted", path)
			}
		})
	}
}

// TestContractSettledReceiptIsNotAcceptedPastANewerMutation: the no-op
// successor's accept of a settled header is guarded. An older pass on one file
// landed and was overtaken (its receipt settled, never accepted); a newer
// mutation of another file then began and failed, leaving its window open.
// A pass that writes nothing must accept neither the header the newer
// mutation moved nor the older settled receipt, on both lanes: the newer
// mutation's file is not complete.
func TestContractSettledReceiptIsNotAcceptedPastANewerMutation(t *testing.T) {
	const older = "fixture/consts.go"
	for _, lane := range []string{"indexer", "multi_indexer"} {
		t.Run(lane, func(t *testing.T) {
			f := newRouteConstantFixture(t)
			initial, err := f.job(nil, nil)
			require.NoError(t, err)
			require.True(t, initial.Published)
			m := newContractLaneMutation(t, f, lane)
			_, applyOlder := m.patch(t, "consts.go", jobConsts+"// older, landed then overtaken\n")
			require.ErrorIs(t, m.run(t.Context(), func(func(*OutputSourceContent)) error {
				if err := applyOlder(); err != nil {
					return err
				}
				journal := m.idx.contractCoreInputs
				require.NotNil(t, journal)
				journal.settle()
				journal.written()
				return errPatchLandedSuperseded
			}), errMutationSuperseded)
			_, applyNewer := m.patch(t, "helper.go", jobHelper+"// newer, failed mid-flight\n")
			require.ErrorContains(t, m.run(t.Context(), func(func(*OutputSourceContent)) error {
				if err := applyNewer(); err != nil {
					return err
				}
				return errors.New("injected newer body failure")
			}), "injected newer body failure")
			// The refusal must come from the newer mutation's open window: the
			// header's pending work holds the older settled file and no
			// namespace-wide row, and the older file is complete.
			work, err := f.store.PendingContractWorkForScopeContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			var pending []string
			for _, row := range work {
				require.NotEqual(t, "fixture/", row.FilePath, "no namespace-wide work is pending")
				pending = append(pending, row.FilePath)
			}
			require.Contains(t, pending, older)
			writes := f.store.ContractReceiptWriteStates("fixture", "", []string{older, "fixture/helper.go"})
			require.True(t, writes[older].Settled, "the older receipt is settled")
			require.False(t, writes[older].Writing, "and its window closed")
			// helper.go carries no contract change, so it adds no pending work:
			// only its open window shows the newer mutation never ended.
			require.True(t, writes["fixture/helper.go"].Writing, "the newer mutation's window stays open")

			require.NoError(t, m.run(t.Context(), func(func(*OutputSourceContent)) error { return nil }))

			state, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
			require.NoError(t, err)
			require.True(t, found)
			require.False(t, state.Accepted, "the header a newer, incomplete mutation moved stays pending")
			receipt, known, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", older)
			require.NoError(t, err)
			require.True(t, known)
			require.False(t, receipt.Accepted, "the older settled receipt is not accepted past the newer mutation")
		})
	}
}

func TestContractSettledHeaderAcceptRefusesWideOrIncompleteReceipts(t *testing.T) {
	setupPendingHeader := func(t *testing.T) (*contractJobFixture, graph.ContractBoundaryReceipt) {
		t.Helper()
		f := newRouteConstantFixture(t)
		initial, err := f.job(nil, nil)
		require.NoError(t, err)
		require.True(t, initial.Published)
		m := newContractLaneMutation(t, f, "indexer")
		_, apply := m.patch(t, "consts.go", jobConsts+"// landed, then overtaken\n")
		err = m.run(t.Context(), func(func(*OutputSourceContent)) error {
			if err := apply(); err != nil {
				return err
			}
			journal := m.idx.contractCoreInputs
			require.NotNil(t, journal)
			journal.settle()
			journal.written()
			return errPatchLandedSuperseded
		})
		require.ErrorIs(t, err, errMutationSuperseded)
		return f, f.stagedReceipt("fixture/helper.go", "template")
	}

	settleAndClose := func(t *testing.T, f *contractJobFixture, rows []graph.ContractBoundaryReceipt) {
		t.Helper()
		require.NoError(t, f.store.SetContractBoundaryReceiptsContext(t.Context(), rows))
		paths := make([]string, len(rows))
		for i, row := range rows {
			paths[i] = row.FilePath
		}
		seqs := f.store.ContractReceiptWriteSeqs("fixture", "", paths)
		f.store.SettleContractReceiptWrites("fixture", "", seqs)
		f.store.EndContractCoreWrites("fixture", "", seqs)
	}

	t.Run("wide_receipts", func(t *testing.T) {
		f, template := setupPendingHeader(t)
		extras := make([]graph.ContractBoundaryReceipt, 64)
		for i := range extras {
			row := template
			row.FilePath = fmt.Sprintf("fixture/extra_%02d.go", i)
			extras[i] = row
		}
		settleAndClose(t, f, extras)

		backend, err := newPrimaryContractCoreStorageBackend(t.Context(), f.store, "fixture")
		require.NoError(t, err)
		outcome, err := backend.acceptSettledPendingHeader(t.Context())
		require.NoError(t, err)
		require.Equal(t, "wide_receipts", outcome)

		state, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
		require.NoError(t, err)
		require.True(t, found)
		require.False(t, state.Accepted)
		consts, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/consts.go")
		require.NoError(t, err)
		require.False(t, consts.Accepted)
	})

	t.Run("restart_left_non_work_receipt", func(t *testing.T) {
		f, row := setupPendingHeader(t)
		require.NoError(t, f.store.SetContractBoundaryReceiptsContext(t.Context(), []graph.ContractBoundaryReceipt{row}))
		f.store.ForgetContractReceiptWritesForTest("fixture", "", []string{row.FilePath})

		backend, err := newPrimaryContractCoreStorageBackend(t.Context(), f.store, "fixture")
		require.NoError(t, err)
		outcome, err := backend.acceptSettledPendingHeader(t.Context())
		require.NoError(t, err)
		require.Equal(t, "path_unsettled", outcome)

		state, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
		require.NoError(t, err)
		require.True(t, found)
		require.False(t, state.Accepted)
		helper, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", row.FilePath)
		require.NoError(t, err)
		require.False(t, helper.Accepted)
	})

	t.Run("failure_envelope_receipt", func(t *testing.T) {
		f, row := setupPendingHeader(t)
		row.SourceFingerprint = contractFailureEnvelopeSource(row.FilePath)
		row.Scope = graph.ContractWorkScope{Unknown: true, Causes: []string{contractFileIndexFailed}}
		settleAndClose(t, f, []graph.ContractBoundaryReceipt{row})

		backend, err := newPrimaryContractCoreStorageBackend(t.Context(), f.store, "fixture")
		require.NoError(t, err)
		outcome, err := backend.acceptSettledPendingHeader(t.Context())
		require.NoError(t, err)
		require.Equal(t, "failure_envelope", outcome)

		state, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
		require.NoError(t, err)
		require.True(t, found)
		require.False(t, state.Accepted)
		helper, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", row.FilePath)
		require.NoError(t, err)
		require.False(t, helper.Accepted)
	})

	t.Run("64_paths_accepted", func(t *testing.T) {
		f, template := setupPendingHeader(t)
		extras := make([]graph.ContractBoundaryReceipt, 63)
		for i := range extras {
			row := template
			row.FilePath = fmt.Sprintf("fixture/extra_%02d.go", i)
			extras[i] = row
		}
		settleAndClose(t, f, extras)

		backend, err := newPrimaryContractCoreStorageBackend(t.Context(), f.store, "fixture")
		require.NoError(t, err)
		outcome, err := backend.acceptSettledPendingHeader(t.Context())
		require.NoError(t, err)
		require.Equal(t, "accepted", outcome)

		state, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, state.Accepted)
		consts, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/consts.go")
		require.NoError(t, err)
		require.True(t, consts.Accepted)
		for _, extra := range extras {
			stored, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", extra.FilePath)
			require.NoError(t, err)
			require.True(t, stored.Accepted)
		}
	})

	t.Run("pending_work_failure_envelope_accepted", func(t *testing.T) {
		f := newRouteConstantFixture(t)
		initial, err := f.job(nil, nil)
		require.NoError(t, err)
		require.True(t, initial.Published)

		m := newContractLaneMutation(t, f, "indexer")
		err = m.run(t.Context(), func(func(*OutputSourceContent)) error {
			journal := m.idx.contractCoreInputs
			require.NotNil(t, journal)
			if err := journal.stageFailureEnvelopes(t.Context(), []string{"fixture/consts.go"}); err != nil {
				return err
			}
			journal.settle()
			journal.written()
			return errPatchLandedSuperseded
		})
		require.ErrorIs(t, err, errMutationSuperseded)

		pending, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
		require.NoError(t, err)
		require.True(t, found)
		require.False(t, pending.Accepted)
		work, err := f.store.PendingContractWorkForScopeContext(t.Context(), "fixture", "")
		require.NoError(t, err)
		require.NotEmpty(t, work)
		var workPaths []string
		for _, row := range work {
			workPaths = append(workPaths, row.FilePath)
		}
		require.Contains(t, workPaths, "fixture/consts.go")

		require.NoError(t, m.run(t.Context(), func(func(*OutputSourceContent)) error { return nil }))

		state, found, err := f.store.ContractInputStateContext(t.Context(), "fixture", "")
		require.NoError(t, err)
		require.True(t, found)
		require.True(t, state.Accepted, "a settled failure envelope on a pending-work path must be accepted with the header")
		consts, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", "fixture/consts.go")
		require.NoError(t, err)
		require.True(t, consts.Accepted)
		require.True(t, contractReceiptIsFailureEnvelope(consts))
		require.Empty(t, f.store.OpenContractCoreWindows("fixture"))
	})
}
