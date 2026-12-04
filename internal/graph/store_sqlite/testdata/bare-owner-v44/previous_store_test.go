package store_sqlite

import (
	"context"
	"errors"
	"os"
	"testing"
)

// Compile this test and catalog_bare_owner_fixture_test.go against the actual v44 source.
func TestPreviousBareOwnerStore(t *testing.T) {
	path := os.Getenv("BARE_OWNER_TEST_STORE")
	if path == "" || currentSchemaVersion != 44 {
		t.Fatal("expected a disposable path and the v44 library")
	}
	action := os.Getenv("BARE_OWNER_TEST_ACTION")
	if action == "seed" {
		f, _ := seedBareOwnerFixture(t)
		_, err := f.store.writerDB.Exec("VACUUM INTO ?", path)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	var opts []Option
	if action == "refuse-rebuild" {
		opts = []Option{WithRebuild()}
	}
	s, err := Open(path, opts...)
	if action == "restore" {
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		g, ok, err := s.Catalog().GetDedicatedGraph(context.Background(), "graph")
		if err != nil || !ok || g.OwnerCheckoutID != "owner" || s.AtGeneration(g.ActiveGenerationID).GetNode("retained") == nil {
			t.Fatalf("v44 restored snapshot unavailable: %+v, %v", g, err)
		}
		return
	}
	var newer *SchemaTooNewError
	if !errors.As(err, &newer) || newer.Supported != 44 || newer.Stored != 45 {
		t.Fatalf("v44 open %s returned %v", action, err)
	}
}
