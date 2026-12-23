package store_sqlite

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestContractPublishedCohortPersistRoundTripAndReplace(t *testing.T) {
	s := openCatalogStore(t)
	ctx := context.Background()
	key := graph.ContractCohortPersistKey("", []string{"b", "repo"})

	absent, err := s.LatestContractPublishedCohortContext(ctx, key)
	if err != nil || absent != nil {
		t.Fatalf("absent cohort: %+v %v", absent, err)
	}

	cohort := StoredContractCohort{
		CohortKey:   key,
		PublishedAt: 100,
		Witnesses: []graph.ContractInputWitness{
			{GenerationID: 7, Found: true, State: graph.ContractInputState{RepoPrefix: "b", InputVersion: "v1", InputFingerprint: "b-one", Accepted: true}},
			{GenerationID: 9, Found: true, State: graph.ContractInputState{RepoPrefix: "repo", InputVersion: "v1", InputFingerprint: "repo-one", PreviousInputVersion: "v0", PreviousInputFingerprint: "repo-zero", Accepted: true}},
		},
		Targets: []StoredContractCohortTarget{
			{Key: graph.ContractAttachmentKey{RepoPrefix: "b", InputVersion: "v1", InputFingerprint: "b-one"}, PayloadGeneration: 71},
			{Key: graph.ContractAttachmentKey{RepoPrefix: "repo", InputVersion: "v1", InputFingerprint: "repo-one"}, PayloadGeneration: 72},
		},
	}
	if err := s.SaveContractPublishedCohortContext(ctx, cohort); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.LatestContractPublishedCohortContext(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if loaded == nil || loaded.PublishedAt != 100 || len(loaded.Witnesses) != 2 || len(loaded.Targets) != 2 {
		t.Fatalf("round trip: %+v", loaded)
	}
	if loaded.Witnesses[1].State.PreviousInputFingerprint != "repo-zero" || loaded.Targets[1].PayloadGeneration != 72 {
		t.Fatalf("round trip lost provenance: %+v", loaded)
	}
	// A different repo set is a different cohort.
	other, err := s.LatestContractPublishedCohortContext(ctx, graph.ContractCohortPersistKey("", []string{"repo"}))
	if err != nil || other != nil {
		t.Fatalf("repo set must scope the cohort: %+v %v", other, err)
	}
	// A newer publication replaces the row.
	cohort.PublishedAt = 200
	cohort.Targets[1].PayloadGeneration = 82
	if err := s.SaveContractPublishedCohortContext(ctx, cohort); err != nil {
		t.Fatal(err)
	}
	reloaded, err := s.LatestContractPublishedCohortContext(ctx, key)
	if err != nil || reloaded == nil {
		t.Fatalf("reload: %+v %v", reloaded, err)
	}
	if reloaded.PublishedAt != 200 || reloaded.Targets[1].PayloadGeneration != 82 {
		t.Fatalf("replace: %+v", reloaded)
	}
	// Compare-and-delete: a reader holding the OLD row cannot delete its
	// replacement; a reader holding the current row can.
	if err := s.DeleteContractPublishedCohortIfUnchangedContext(ctx, loaded); err != nil {
		t.Fatal(err)
	}
	survived, err := s.LatestContractPublishedCohortContext(ctx, key)
	if err != nil || survived == nil || survived.PublishedAt != 200 {
		t.Fatalf("stale reader deleted the replacement: %+v %v", survived, err)
	}
	if err := s.DeleteContractPublishedCohortIfUnchangedContext(ctx, reloaded); err != nil {
		t.Fatal(err)
	}
	gone, err := s.LatestContractPublishedCohortContext(ctx, key)
	if err != nil || gone != nil {
		t.Fatalf("current reader could not prune: %+v %v", gone, err)
	}
	// Restore for the remaining checks.
	if err := s.SaveContractPublishedCohortContext(ctx, cohort); err != nil {
		t.Fatal(err)
	}
	loaded = reloaded
	// Empty writes refuse rather than persist a discovery row nothing can serve.
	if err := s.SaveContractPublishedCohortContext(ctx, StoredContractCohort{CohortKey: key}); err == nil {
		t.Fatal("empty cohort persisted")
	}
	if err := s.SaveContractPublishedCohortContext(ctx, StoredContractCohort{Witnesses: cohort.Witnesses, Targets: cohort.Targets}); err == nil {
		t.Fatal("keyless cohort persisted")
	}
}
