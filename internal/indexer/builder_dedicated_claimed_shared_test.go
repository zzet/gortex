package indexer

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/testdsn"
)

// privateGitIdentityEnv gives a fixture's git subprocess an author and
// committer identity of its own.
//
// GIT_CONFIG_GLOBAL/GIT_CONFIG_NOSYSTEM deliberately hide every configured
// user.name/user.email, which leaves git auto-detecting one from the passwd
// entry and the hostname. A developer machine has a hostname git accepts, so
// the auto-detected identity works and the fixture looks hermetic; a CI runner
// has an unqualified hostname, git marks the guess bogus, and every commit in
// the fixture dies with "Author identity unknown". Naming the identity in the
// environment rather than as `-c user.name=` arguments covers every git
// subcommand that writes an object — commit, merge, am, rebase — instead of
// only the call sites that remembered to pass the flags.
var privateGitIdentityEnv = []string{
	"GIT_AUTHOR_NAME=Private Test",
	"GIT_AUTHOR_EMAIL=private@example.invalid",
	"GIT_COMMITTER_NAME=Private Test",
	"GIT_COMMITTER_EMAIL=private@example.invalid",
}

type dedicatedBuilderFixtureRequest struct {
	Identity    GenerationIdentity
	RootPath    string
	RepoPrefix  string
	WorkspaceID string
	ProjectID   string
	StorePath   string
}

func privateDedicatedBuilderFixture(t testing.TB) (*SparseGenerationBuilder, dedicatedBuilderFixtureRequest, func(...string) string) {
	t.Helper()
	return privateDedicatedBuilderFixtureWithRegistry(t, builderRegistry())
}

func privateDedicatedBuilderFixtureWithRegistry(t testing.TB, registry *parser.Registry) (*SparseGenerationBuilder, dedicatedBuilderFixtureRequest, func(...string) string) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
		cmd.Env = append(cmd.Env, privateGitIdentityEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for name, body := range map[string]string{
		"go.mod":  "module example.invalid/dedicated\n\ngo 1.24\n",
		"base.go": "package dedicated\n\nfunc Committed() string { return \"committed\" }\nfunc Caller() string { return Committed() }\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	git("add", "go.mod", "base.go")
	git("-c", "user.name=Private Test", "-c", "user.email=private@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "initial committed snapshot")
	tree, commit := git("rev-parse", "HEAD^{tree}"), git("rev-parse", "HEAD")
	storePath := filepath.Join(t.TempDir(), "store.sqlite")
	store := builderOpenStoreAt(t, storePath)
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	builder := &SparseGenerationBuilder{Store: store, Registry: registry, Config: config.Default().Index, Logger: zap.NewNop()}
	// ExtractorVersions is the REAL fingerprint rather than a placeholder token,
	// because it is not an opaque identity component: a reservation's
	// extractor versions and the repo_index_state row an index pass writes are
	// the same string from the same snapshot (extractorVersionsFingerprint /
	// persistRepoIndexState), and the claimed-base copy route refuses when the
	// two disagree. A placeholder here would make every copy-route test a
	// version-mismatch refusal test by accident.
	request := dedicatedBuilderFixtureRequest{
		Identity:  GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "private-dedicated-graph", CheckoutID: "private-owner", GenerationKind: "dedicated", TreeOID: tree, ProvenanceCommitOID: commit, ConfigHash: "private-config-v1", ExtractorVersions: extractorVersionsFingerprint(), ResolverVersion: "private-resolver-v1"},
		StorePath: storePath, RootPath: root, RepoPrefix: "private-dedicated", WorkspaceID: "private-workspace", ProjectID: "private-project",
	}
	catalog := store.Catalog()
	family := store_sqlite.RepositoryFamily{FamilyID: "private-family", CommonDirIdentity: filepath.Join(root, ".git"), State: "active"}
	if err := catalog.UpsertRepositoryFamily(ctx, family); err != nil {
		t.Fatal(err)
	}
	owner := store_sqlite.Checkout{
		CheckoutID: request.Identity.CheckoutID, Incarnation: "private-incarnation", FamilyID: family.FamilyID,
		RootPath: root, GitDir: family.CommonDirIdentity, AdminName: "main", State: store_sqlite.CheckoutStateReady,
		DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
		HeadTree: tree, HeadCommit: commit,
	}
	if err := catalog.UpsertCheckout(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID: request.Identity.GraphID, OwnerCheckoutID: owner.CheckoutID, RepoPrefix: request.RepoPrefix,
		FamilyID: family.FamilyID, IsPrimaryBase: true, State: store_sqlite.DedicatedGraphReady,
	}); err != nil {
		t.Fatal(err)
	}
	return builder, request, git
}

func privateClaimedDedicatedFixture(t testing.TB) (*SparseGenerationBuilder, dedicatedBuilderFixtureRequest, store_sqlite.DedicatedBaseBuildClaim) {
	t.Helper()
	builder, request, _ := privateDedicatedBuilderFixture(t)
	return builder, request, privateClaimDedicatedBase(t, builder, request)
}

// privateClaimDedicatedBase claims the initial dedicated base build for the
// tree request names. It is split from the fixture so a test can commit more
// content into the fixture repository first and claim that tree instead.
func privateClaimDedicatedBase(t testing.TB, builder *SparseGenerationBuilder, request dedicatedBuilderFixtureRequest) store_sqlite.DedicatedBaseBuildClaim {
	t.Helper()
	ctx := context.Background()
	// Production Open must install the publication schema; do not create it in this fixture.
	catalog := builder.Store.Catalog()
	authority, err := catalog.AcquireDedicatedBaseAuthority(ctx, store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: request.Identity.GraphID,
		Owner:   store_sqlite.DedicatedBaseOwner{CheckoutID: request.Identity.CheckoutID, Incarnation: "private-incarnation"},
		Token:   "private-authority-one",
	})
	if err != nil {
		t.Fatal(err)
	}
	desire, err := catalog.RecordDedicatedBaseDesire(ctx, store_sqlite.RecordDedicatedBaseDesireRequest{
		Authority: authority, Identity: store_sqlite.DedicatedBaseIdentity{
			TreeOID: request.Identity.TreeOID, ConfigHash: request.Identity.ConfigHash,
			ExtractorVersions: request.Identity.ExtractorVersions, ResolverVersion: request.Identity.ResolverVersion,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := catalog.ClaimDedicatedBaseBuild(ctx, store_sqlite.ClaimDedicatedBaseBuildRequest{
		Desire: desire, AttemptToken: "private-attempt-one", ProvenanceCommitOID: request.Identity.ProvenanceCommitOID, CreatedAt: 1,
	})
	if err != nil || claim.GenerationID <= 0 || claim.Status != "allocated" {
		t.Fatalf("initial claim=%+v err=%v", claim, err)
	}
	return claim
}

// installDedicatedWriteAudit instruments only a test-owned database. Keeping
// this in the indexer test package avoids exporting production-only test hooks
// from store_sqlite. All DDL commits before the measured interval starts.
func installDedicatedWriteAudit(ctx context.Context, store *store_sqlite.Store, path string) (func() error, error) {
	// The preceding full build scheduled its planner-statistics work before
	// returning. Join that owed work before this second connection's DDL tries
	// to take the writer lock; a quiet WAL sample alone cannot prove the lane
	// has finished.
	if err := store.AwaitMaintenanceIdle(ctx); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE dedicated_write_audit(n INTEGER NOT NULL); INSERT INTO dedicated_write_audit VALUES(0)`); err != nil {
		return nil, err
	}
	for _, table := range []string{"dedicated_base_publications", "dedicated_graphs", "view_generations", "nodes", "edges"} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			query := fmt.Sprintf(`CREATE TRIGGER dedicated_audit_%s_%s AFTER %s ON %s BEGIN UPDATE dedicated_write_audit SET n=n+1; END`, table, op, op, table)
			if _, err := tx.ExecContext(ctx, query); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// Exclude instrumentation connection cleanup from the measured interval.
	if err := db.Close(); err != nil {
		return nil, err
	}
	// A completed build can owe asynchronous planner statistics that write
	// sqlite_stat1 outside these table triggers. The Store barrier observes
	// queued and running lane work; it does not hide a write made after this
	// baseline by a ready-reuse caller.
	if err := store.AwaitMaintenanceIdle(ctx); err != nil {
		return nil, err
	}
	before, err := os.Stat(path + "-wal")
	if err != nil {
		return nil, err
	}
	return func() error {
		probe, err := sql.Open("sqlite", testdsn.FileURI(path, "mode=ro"))
		if err != nil {
			return err
		}
		defer probe.Close()
		var writes int
		if err := probe.QueryRowContext(ctx, `SELECT n FROM dedicated_write_audit`).Scan(&writes); err != nil {
			return err
		}
		after, err := os.Stat(path + "-wal")
		if err != nil {
			return err
		}
		if writes != 0 || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
			return fmt.Errorf("ready reuse wrote store: logical writes=%d WAL=%d->%d mtime=%v->%v", writes, before.Size(), after.Size(), before.ModTime(), after.ModTime())
		}
		return nil
	}, nil
}
