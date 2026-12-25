package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func TestLegacyJournalCauseInference(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		name := "active-intent"
		if revoked {
			name = "revoked-intent"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, Default())
			f.seedCheckout("owner", "inc", "work", store_sqlite.CheckoutModeDedicated)
			f.seedOwnedGraph("owned", "owner")
			epoch := f.promoteToPrimary("owned")
			intent := store_sqlite.TrackingIntent{IntentID: "explicit", CheckoutID: "owner", SourceKind: store_sqlite.IntentSourceCLITrack, SourceLocator: "cli", Active: !revoked}
			if revoked {
				intent.RevokedAt = time.Now().Unix()
			}
			if err := f.catalog.UpsertTrackingIntent(context.Background(), intent); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(map[string]any{"kind": "retire_primary_closure", "graph_id": "owned", "family_id": f.familyID, "checkout_id": "owner", "primary_epoch": epoch})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.catalog.UpsertCleanupEntry(context.Background(), store_sqlite.CleanupEntry{CleanupID: "retire-primary-closure:owned", OpaqueTargetIDs: string(payload), Reason: "retire_primary_closure", Phase: store_sqlite.CleanupPhasePending}); err != nil {
				t.Fatal(err)
			}
			if err := f.rec.Resume(context.Background()); err != nil {
				t.Fatal(err)
			}
			_, exists, err := f.catalog.GetCheckout(context.Background(), "owner")
			if err != nil || exists == revoked {
				t.Fatalf("legacy revoked=%v: owner exists=%v err=%v cleanup=%v", revoked, exists, err, f.hooks.snapshot())
			}
		})
	}
	t.Run("explicit-only-kind", testLegacyExplicitGraphCleanupInfersDemotion)
}

func TestCauseReachesReleaseGraphAcrossRestart(t *testing.T) {
	f := newFixture(t, Default())
	f.seedCheckout("owner", "inc", "work", store_sqlite.CheckoutModeDedicated)
	f.seedOwnedGraph("owned", "owner")
	f.hooks.failRelease = 1
	if err := f.rec.ForgetCheckout(context.Background(), "owner", "inc"); err == nil {
		t.Fatal("expected failed graph release")
	}
	entry, exists, err := f.catalog.GetCleanupEntry(context.Background(), "forget-checkout:owner:inc")
	if err != nil || !exists {
		t.Fatalf("cleanup journal missing: %v %v", exists, err)
	}
	var payload struct {
		Cause string `json:"cause"`
	}
	if err := json.Unmarshal([]byte(entry.OpaqueTargetIDs), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Cause != "forget" {
		t.Fatalf("durable attempt cause=%q want forget", payload.Cause)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(t.TempDir(), "restart.sqlite")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(f.dbPath + suffix)
		if os.IsNotExist(err) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copyPath+suffix, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	migrations := 0
	reopened, err := store_sqlite.Open(copyPath, store_sqlite.WithUpgradeBackup(), store_sqlite.WithMigrationObserver(func(store_sqlite.MigrationProgress) { migrations++ }))
	if migrations != 0 {
		t.Fatalf("cause recovery unexpectedly migrated unchanged schema: %d callbacks", migrations)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	hooks := &recordingHooks{}
	rec, err := New(reopened.Catalog(), hooks, Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	hooks.mu.Lock()
	defer hooks.mu.Unlock()
	if len(hooks.causes) != 1 || hooks.causes[0] != CauseForget {
		t.Fatalf("restarted release causes=%v", hooks.causes)
	}
}

func testLegacyExplicitGraphCleanupInfersDemotion(t *testing.T) {
	f := newFixture(t, Default())
	f.seedCheckout("owner", "inc", "work", store_sqlite.CheckoutModeDedicated)
	f.seedOwnedGraph("owned", "owner")
	target := sagaTarget{Kind: sagaRetireGraph, GraphID: "owned", CheckoutID: "owner", FamilyID: f.familyID}
	payload, err := json.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.catalog.UpsertCleanupEntry(context.Background(), store_sqlite.CleanupEntry{CleanupID: target.cleanupID(), OpaqueTargetIDs: string(payload), Reason: string(target.Kind), Phase: store_sqlite.CleanupPhasePending}); err != nil {
		t.Fatal(err)
	}
	if err := f.rec.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.hooks.mu.Lock()
	defer f.hooks.mu.Unlock()
	if len(f.hooks.causes) != 1 || f.hooks.causes[0] != CauseDemotion {
		t.Fatalf("legacy explicit-only cleanup causes=%v", f.hooks.causes)
	}
}

func TestLegacyAutomaticForgetRetainsActiveIntent(t *testing.T) {
	f := newFixture(t, Default())
	f.seedCheckout("owner", "inc", "work", store_sqlite.CheckoutModeDedicated)
	f.seedOwnedGraph("owned", "owner")
	if err := f.catalog.UpsertTrackingIntent(context.Background(), store_sqlite.TrackingIntent{IntentID: "wanted", CheckoutID: "owner", SourceKind: store_sqlite.IntentSourceManualConfig, SourceLocator: "config", Active: true}); err != nil {
		t.Fatal(err)
	}
	target := sagaTarget{Kind: sagaForgetCheckout, CheckoutID: "owner", Incarnation: "inc", FamilyID: f.familyID, GraphID: "owned"}
	payload, err := json.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.catalog.UpsertCleanupEntry(context.Background(), store_sqlite.CleanupEntry{CleanupID: target.cleanupID(), OpaqueTargetIDs: string(payload), Reason: string(target.Kind), Phase: store_sqlite.CleanupPhasePending}); err != nil {
		t.Fatal(err)
	}
	if err := f.rec.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	owner, found, err := f.catalog.GetCheckout(context.Background(), "owner")
	if err != nil || !found || owner.State != store_sqlite.CheckoutStateUnavailable {
		t.Fatalf("legacy automatic forget lost intended identity: %+v found=%v err=%v", owner, found, err)
	}
	if !f.graphExists("owned") {
		t.Fatal("legacy automatic forget released intended graph")
	}
}

func TestExplicitUntrackDoesNotAdoptAutomaticCleanupCause(t *testing.T) {
	f := newFixture(t, Default())
	f.seedCheckout("owner", "inc", "work", store_sqlite.CheckoutModeDedicated)
	f.seedOwnedGraph("owned", "owner")
	if err := f.catalog.UpsertTrackingIntent(context.Background(), store_sqlite.TrackingIntent{IntentID: "wanted", CheckoutID: "owner", SourceKind: store_sqlite.IntentSourceCLITrack, SourceLocator: "cli", Active: true}); err != nil {
		t.Fatal(err)
	}
	target := sagaTarget{Kind: sagaForgetCheckout, CheckoutID: "owner", Incarnation: "inc", FamilyID: f.familyID, GraphID: "owned", Cause: CauseReconcileRemoval}
	payload, err := json.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	entry := store_sqlite.CleanupEntry{CleanupID: target.cleanupID(), OpaqueTargetIDs: string(payload), Reason: string(target.Kind), Phase: store_sqlite.CleanupPhasePending}
	if err := f.catalog.UpsertCleanupEntry(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	if _, err := f.rec.ForgetCheckoutExplicit(context.Background(), "owner", "inc", f.familyID, "owned"); !errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
		t.Fatalf("explicit request adopted automatic work without authorization: %v", err)
	}
	graph, found, err := f.catalog.GetDedicatedGraph(context.Background(), "owned")
	if err != nil || !found || graph.State != GraphStateReady {
		t.Fatalf("refused adoption closed graph: %+v found=%v err=%v", graph, found, err)
	}
	intents, err := f.catalog.ListTrackingIntents(context.Background(), "owner")
	if err != nil || len(intents) != 1 || !intents[0].Active {
		t.Fatalf("refused adoption changed intent: %+v err=%v", intents, err)
	}
	current, found, err := f.catalog.GetCleanupEntry(context.Background(), target.cleanupID())
	if err != nil || !found || current.OpaqueTargetIDs != entry.OpaqueTargetIDs || current.Phase != entry.Phase {
		t.Fatalf("refused adoption changed journal: %+v err=%v", current, err)
	}
	if err := f.rec.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.rec.ForgetCheckoutExplicit(context.Background(), "owner", "inc", f.familyID, "owned"); err != nil {
		t.Fatalf("explicit retry after safe automatic resume: %v", err)
	}
	if _, found, err := f.catalog.GetCheckout(context.Background(), "owner"); err != nil || found {
		t.Fatalf("explicit retry did not finish: found=%v err=%v", found, err)
	}
}

type failingCancelHooks struct {
	*recordingHooks
	failCount int
	calls     int
	sawEntry  []bool
	catalog   *store_sqlite.Catalog
	cleanupID string
}

func (h *failingCancelHooks) CancelGraphCleanup(ctx context.Context, graphID string) error {
	h.calls++
	if h.catalog != nil && h.cleanupID != "" {
		_, present, _ := h.catalog.GetCleanupEntry(ctx, h.cleanupID)
		h.sawEntry = append(h.sawEntry, present)
	}
	if h.calls <= h.failCount {
		return errors.New("injected cancel cleanup failure")
	}
	return nil
}

func TestRefuseAutomaticCleanupPreservesJournalWhenCancelFails(t *testing.T) {
	f := newFixture(t, Default())
	f.seedCheckout("owner", "inc", "work", store_sqlite.CheckoutModeDedicated)
	f.seedOwnedGraph("owned", "owner")
	if err := f.catalog.UpsertTrackingIntent(context.Background(), store_sqlite.TrackingIntent{
		IntentID: "wanted", CheckoutID: "owner", SourceKind: store_sqlite.IntentSourceCLITrack, SourceLocator: "cli", Active: true,
	}); err != nil {
		t.Fatal(err)
	}
	target := sagaTarget{
		Kind:        sagaForgetCheckout,
		CheckoutID:  "owner",
		Incarnation: "inc",
		FamilyID:    f.familyID,
		GraphID:     "owned",
		Cause:       CauseReconcileRemoval,
	}
	payload, err := json.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	entry := store_sqlite.CleanupEntry{
		CleanupID:       target.cleanupID(),
		OpaqueTargetIDs: string(payload),
		Reason:          string(target.Kind),
		Phase:           store_sqlite.CleanupPhasePending,
	}
	if err := f.catalog.UpsertCleanupEntry(context.Background(), entry); err != nil {
		t.Fatal(err)
	}

	cancelHooks := &failingCancelHooks{
		recordingHooks: f.hooks,
		failCount:      1,
		catalog:        f.catalog,
		cleanupID:      target.cleanupID(),
	}
	rec, err := New(f.catalog, cancelHooks, Default(),
		WithInventory(f.git.inventory),
		WithPathSampler(f.git.sample),
		WithHEADSampler(f.git.head),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// First Resume: CancelGraphCleanup fails -> error returned AND journal entry
	// MUST remain intact so a subsequent Resume retries CancelGraphCleanup.
	if err := rec.Resume(context.Background()); err == nil {
		t.Fatal("first Resume unexpectedly succeeded despite failing CancelGraphCleanup")
	}
	if cancelHooks.calls != 1 {
		t.Fatalf("CancelGraphCleanup calls = %d, want 1", cancelHooks.calls)
	}
	if len(cancelHooks.sawEntry) != 1 || !cancelHooks.sawEntry[0] {
		t.Fatalf("CancelGraphCleanup must run BEFORE journal entry deletion; sawEntry=%v", cancelHooks.sawEntry)
	}
	if _, present, err := f.catalog.GetCleanupEntry(context.Background(), target.cleanupID()); err != nil || !present {
		t.Fatalf("journal entry must stay intact after CancelGraphCleanup failure: present=%v err=%v", present, err)
	}

	// Second Resume: CancelGraphCleanup succeeds -> journal entry is now deleted.
	if err := rec.Resume(context.Background()); err != nil {
		t.Fatalf("second Resume failed: %v", err)
	}
	if cancelHooks.calls != 2 {
		t.Fatalf("CancelGraphCleanup calls after retry = %d, want 2", cancelHooks.calls)
	}
	if _, present, err := f.catalog.GetCleanupEntry(context.Background(), target.cleanupID()); err != nil || present {
		t.Fatalf("journal entry must be deleted after CancelGraphCleanup succeeds: present=%v err=%v", present, err)
	}
}

type replacementCancelHooks struct {
	*recordingHooks
	rec                 *Reconciler
	catalog             *store_sqlite.Catalog
	cleanupID           string
	replacement         store_sqlite.CleanupEntry
	pendingBeforeSwap   bool
	pendingAfterSwap    bool
	pendingBeforeCalled bool
	pendingAfterCalled  bool
}

func (h *replacementCancelHooks) CancelGraphCleanup(ctx context.Context, graphID string) error {
	pending, err := h.rec.RepositoryCleanupPending(ctx, graphID, "owner", "inc", "")
	if err != nil {
		return err
	}
	h.pendingBeforeSwap = pending
	h.pendingBeforeCalled = true

	// Replace the cleanup row under the SAME cleanup ID with a newer attempt ID
	// while the stale refusal is still inside CancelGraphCleanup.
	if err := h.catalog.UpsertCleanupEntry(ctx, h.replacement); err != nil {
		return err
	}

	pending, err = h.rec.RepositoryCleanupPending(ctx, graphID, "owner", "inc", "")
	if err != nil {
		return err
	}
	h.pendingAfterSwap = pending
	h.pendingAfterCalled = true
	return nil
}

func TestRefuseAutomaticCleanupDoesNotSkipReplacementAttempt(t *testing.T) {
	f := newFixture(t, Default())
	f.seedCheckout("owner", "inc", "work", store_sqlite.CheckoutModeDedicated)
	f.seedOwnedGraph("owned", "owner")
	if err := f.catalog.UpsertTrackingIntent(context.Background(), store_sqlite.TrackingIntent{
		IntentID: "wanted", CheckoutID: "owner", SourceKind: store_sqlite.IntentSourceCLITrack, SourceLocator: "cli", Active: true,
	}); err != nil {
		t.Fatal(err)
	}

	origTarget := sagaTarget{
		Kind:        sagaForgetCheckout,
		CheckoutID:  "owner",
		Incarnation: "inc",
		FamilyID:    f.familyID,
		GraphID:     "owned",
		Cause:       CauseReconcileRemoval,
		AttemptID:   "attempt-old",
	}
	origPayload, err := json.Marshal(origTarget)
	if err != nil {
		t.Fatal(err)
	}
	origEntry := store_sqlite.CleanupEntry{
		CleanupID:       origTarget.cleanupID(),
		OpaqueTargetIDs: string(origPayload),
		Reason:          string(origTarget.Kind),
		Phase:           store_sqlite.CleanupPhasePending,
	}
	if err := f.catalog.UpsertCleanupEntry(context.Background(), origEntry); err != nil {
		t.Fatal(err)
	}

	replacementTarget := origTarget
	replacementTarget.Cause = CauseUntrack
	replacementTarget.AttemptID = "attempt-new"
	replacementPayload, err := json.Marshal(replacementTarget)
	if err != nil {
		t.Fatal(err)
	}
	replacementEntry := store_sqlite.CleanupEntry{
		CleanupID:       replacementTarget.cleanupID(),
		OpaqueTargetIDs: string(replacementPayload),
		Reason:          string(replacementTarget.Kind),
		Phase:           store_sqlite.CleanupPhasePending,
	}

	hooks := &replacementCancelHooks{
		recordingHooks: f.hooks,
		catalog:        f.catalog,
		cleanupID:      origTarget.cleanupID(),
		replacement:    replacementEntry,
	}
	rec, err := New(f.catalog, hooks, Default(),
		WithInventory(f.git.inventory),
		WithPathSampler(f.git.sample),
		WithHEADSampler(f.git.head),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hooks.rec = rec

	// Resume invokes refuseAutomaticCleanup for attempt-old; during
	// CancelGraphCleanup the row is replaced by attempt-new under the same
	// cleanup ID, so DeleteCleanupAttempt must fail as stale AND
	// RepositoryCleanupPending must report pending=true once attempt-new replaces
	// attempt-old (while still reporting pending=false for attempt-old itself).
	err = rec.Resume(context.Background())
	if !errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
		t.Fatalf("Resume error = %v, want ErrCatalogStaleGuard", err)
	}
	if !hooks.pendingBeforeCalled || hooks.pendingBeforeSwap {
		t.Fatalf("exact (cleanupID, attempt-old) should be skipped: called=%v pending=%v", hooks.pendingBeforeCalled, hooks.pendingBeforeSwap)
	}
	if !hooks.pendingAfterCalled || !hooks.pendingAfterSwap {
		t.Fatalf("replacement (cleanupID, attempt-new) MUST NOT be skipped by attempt-old's cancel context: called=%v pending=%v", hooks.pendingAfterCalled, hooks.pendingAfterSwap)
	}
	current, present, err := f.catalog.GetCleanupEntry(context.Background(), origTarget.cleanupID())
	if err != nil || !present {
		t.Fatalf("replacement cleanup entry must remain intact: present=%v err=%v", present, err)
	}
	decoded, err := decodeSagaTarget(current)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.AttemptID != "attempt-new" {
		t.Fatalf("remaining attempt = %q, want attempt-new", decoded.AttemptID)
	}
}
