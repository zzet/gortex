package indexer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

type dedicatedAdvanceFixture struct {
	builder   *SparseGenerationBuilder
	request   dedicatedBuilderFixtureRequest
	publisher *dedicatedBasePublisher
	leases    *graphview.LeaseManager
	identity  store_sqlite.DedicatedBaseIdentity
	workspace string
}

func newDedicatedAdvanceFixture(t testing.TB) *dedicatedAdvanceFixture {
	t.Helper()
	b, request, claim := privateClaimedDedicatedFixture(t)
	return &dedicatedAdvanceFixture{
		builder: b, request: request,
		publisher: &dedicatedBasePublisher{runtime: &dedicatedBaseRuntime{store: b.Store}, authority: claim.Desire.Authority},
		leases:    graphview.NewLeaseManager(), identity: claim.Desire.Identity, workspace: request.WorkspaceID,
	}
}

func (f *dedicatedAdvanceFixture) git(t testing.TB, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = f.request.RootPath
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
	cmd.Env = append(cmd.Env, privateGitIdentityEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("private git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *dedicatedAdvanceFixture) observe(t testing.TB, ctx context.Context) (dedicatedBaseObservation, error) {
	t.Helper()
	g, found, err := f.builder.Store.Catalog().GetDedicatedGraph(ctx, f.publisher.authority.GraphID)
	if err != nil {
		return dedicatedBaseObservation{}, err
	}
	if !found {
		return dedicatedBaseObservation{}, errors.New("private graph missing")
	}
	identity := f.identity
	identity.TreeOID = f.git(t, "rev-parse", "HEAD^{tree}")
	return dedicatedBaseObservation{
		Identity: identity, ExpectedActiveGenerationID: g.ActiveGenerationID,
		RootPath: f.request.RootPath, WorkspaceID: f.workspace, ProjectID: f.request.ProjectID,
		ProvenanceCommitOID: f.git(t, "rev-parse", "HEAD"), CreatedAt: 1, Builder: *f.builder,
	}, nil
}

func (f *dedicatedAdvanceFixture) ensure(t testing.TB, ctx context.Context) dedicatedBaseResult {
	t.Helper()
	out, err := f.publisher.ensureCurrent(ctx, f.leases, func(ctx context.Context) (dedicatedBaseObservation, error) { return f.observe(t, ctx) })
	if err != nil {
		t.Fatal(err)
	}
	if out.Claim.GenerationID <= 0 || out.Adoption.GenerationID != out.Claim.GenerationID {
		t.Fatalf("invalid publication: %+v", out)
	}
	return out
}

func (f *dedicatedAdvanceFixture) commitFile(t testing.TB, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.request.RootPath, "advance.go"), []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(t, "add", "advance.go")
	f.git(t, "commit", "-qm", "private advancement")
}

func (f *dedicatedAdvanceFixture) view(t testing.TB, ctx context.Context, generation int64) *graphview.RepoView {
	t.Helper()
	m := graphview.Materializer{Store: f.builder.Store, Catalog: f.builder.Store.Catalog(), Leases: f.leases, Logger: f.builder.Logger}
	v, err := m.MaterializeRefView(ctx, f.publisher.authority.GraphID, generation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Close)
	return v
}
