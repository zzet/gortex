package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/zzet/gortex/internal/testdsn"
)

// installCheckoutLayerWriteAudit counts the writes a measured interval makes to
// the payload tables and to view_generations, on a test-owned database.
//
// It instruments the store file directly for the reason installDedicatedWriteAudit
// does: keeping the probe in the test package avoids exporting a production-only
// hook. checkout_routes is deliberately NOT audited — the route flip is the one
// write a reuse is allowed to make, and the caller makes it after this returns.
func installCheckoutLayerWriteAudit(t *testing.T, path string) func(*testing.T) int {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open the store for instrumentation: %v", err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin the instrumentation transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx,
		`CREATE TABLE checkout_layer_write_audit(n INTEGER NOT NULL); INSERT INTO checkout_layer_write_audit VALUES(0)`)
	if err != nil {
		t.Fatalf("create the audit table: %v", err)
	}
	for _, table := range []string{"view_generations", "nodes", "edges"} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			query := fmt.Sprintf(
				`CREATE TRIGGER checkout_layer_audit_%s_%s AFTER %s ON %s BEGIN UPDATE checkout_layer_write_audit SET n=n+1; END`,
				table, op, op, table)
			if _, err := tx.ExecContext(ctx, query); err != nil {
				t.Fatalf("install the %s %s trigger: %v", table, op, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit the instrumentation: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close the instrumentation connection: %v", err)
	}
	return func(t *testing.T) int {
		t.Helper()
		probe, err := sql.Open("sqlite", testdsn.FileURI(path, "mode=ro"))
		if err != nil {
			t.Fatalf("open the audit probe: %v", err)
		}
		defer probe.Close()
		var writes int
		if err := probe.QueryRowContext(ctx, `SELECT n FROM checkout_layer_write_audit`).Scan(&writes); err != nil {
			t.Fatalf("read the audit counter: %v", err)
		}
		return writes
	}
}
