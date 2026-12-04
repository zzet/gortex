package store_sqlite

import (
	"context"
	"github.com/zzet/gortex/internal/graph"
	"path/filepath"
	"testing"
)

func seedBareOwnerFixture(t *testing.T, seedHead ...func(*Store)) (*dedicatedPublicationFixture, Checkout) {
	t.Helper()
	ctx := context.Background()
	f := newDedicatedPublicationFixture(t)
	claim := f.claim(t, "lower", 0, 0)
	f.publish(t, claim)
	f.adopt(t, claim)
	identity := f.desire.Identity
	identity.TreeOID = "delta"
	f.observe(t, identity)
	head := f.claim(t, "upper", claim.GenerationID, claim.GenerationID)
	f.store.AtGeneration(head.GenerationID).AddNode(&graph.Node{ID: "retained", RepoPrefix: f.graph.RepoPrefix, Kind: graph.KindFunction, Name: "legacy", FilePath: "legacy.go"})
	for _, seed := range seedHead {
		seed(f.store.AtGeneration(head.GenerationID))
	}
	f.publish(t, head)
	f.adopt(t, head)
	f.graph.ActiveGenerationID = head.GenerationID
	f.owner.RootPath = f.owner.GitDir
	f.owner.AdminName = "@main"
	if err := f.c.UpsertCheckout(ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "UPDATE repository_families SET state='family_ready'")
	target := f.owner
	target.CheckoutID, target.Incarnation = "target", "target-inc"
	target.AdminName, target.HeadRef = "main", "refs/heads/main"
	target.RootPath, target.GitDir = filepath.Join(f.owner.RootPath, "checkout"), filepath.Join(f.owner.GitDir, "worktrees", "main")
	if err := f.c.UpsertCheckout(ctx, target); err != nil {
		t.Fatal(err)
	}
	for _, co := range []Checkout{f.owner, target} {
		if err := f.c.UpsertTrackingIntent(ctx, TrackingIntent{IntentID: "config-" + co.CheckoutID, CheckoutID: co.CheckoutID, SourceKind: IntentSourceManualConfig, SourceLocator: co.RootPath, Active: true}); err != nil {
			t.Fatal(err)
		}
	}
	return f, target
}
