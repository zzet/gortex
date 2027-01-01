//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
)

// One cold op is a simultaneous branch + commit pair. Both arms use fresh
// selectors and trees over a fixed dedicated base. Time through both ready
// answers, excluding fixture Git commits and the independent graph checks.
func BenchmarkRefViewAlias(b *testing.B) {
	b.Run("Warm", func(b *testing.B) {
		f := newRefAliasBenchmark(b)
		branch := f.branch(b, 0)
		ctx := b.Context()
		first, err := f.manager.EnsureRefView(ctx, branch.request)
		f.check(b, branch, first, err)
		first.Built = false
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			got, err := f.manager.EnsureRefView(ctx, branch.request)
			if err != nil || got != first {
				b.Fatalf("warm hit = %+v, err=%v, want %+v", got, err, first)
			}
		}
		b.StopTimer()
		n := f.generations(b)
		if n != 1 {
			b.Fatalf("warm selection left %d generations including priming build", n)
		}
		b.ReportMetric(float64(n-1)/float64(b.N), "generations/op")
		b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "requests/s")
	})

	for _, arm := range []struct {
		name      string
		unrelated bool
	}{
		{"ColdEquivalent", false},
		{"ColdUnrelated", true},
	} {
		b.Run(arm.name, func(b *testing.B) {
			f := newRefAliasBenchmark(b)
			ctx := b.Context()
			b.ReportAllocs()
			b.StopTimer()
			b.ResetTimer()
			for i := range b.N {
				branch := f.branch(b, 2*i)
				commit := branch
				if arm.unrelated {
					commit = f.branch(b, 2*i+1)
				}
				commit.request.SelectorKind = gitstate.ViewSelectorCommit
				commit.request.SelectorValue = commit.want.CommitOID
				commit.want.FullRef = ""
				pair := [2]refAliasTarget{branch, commit}
				var got [2]RefViewResult
				var errs [2]error
				var wg sync.WaitGroup
				start := make(chan struct{})
				for j := range pair {
					wg.Go(func() {
						<-start
						got[j], errs[j] = f.untilReady(ctx, pair[j].request)
					})
				}
				b.StartTimer()
				close(start)
				wg.Wait()
				b.StopTimer()
				for j := range pair {
					f.check(b, pair[j], got[j], errs[j])
				}
			}
			// Measure rather than assume sharing: this same benchmark runs
			// on revisions where even equivalent cold selectors build twice.
			b.ReportMetric(float64(f.generations(b))/float64(b.N), "generations/op")
			b.ReportMetric(float64(2*b.N)/b.Elapsed().Seconds(), "requests/s")
		})
	}
}

// A caller can miss the local flight between observing its claim and
// joining it. Count the retry and its wait in the timed request.
func (f *refAliasBenchmark) untilReady(ctx context.Context, req RefViewRequest) (RefViewResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		result, err := f.manager.EnsureRefView(ctx, req)
		if err != nil || result.State != store_sqlite.RefViewBuilding {
			return result, err
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

type refAliasBenchmark struct {
	*dedicatedAdvanceFixture
	manager *RefViewManager
	base    int64
}

func newRefAliasBenchmark(b *testing.B) *refAliasBenchmark {
	b.Helper()
	f := newDedicatedAdvanceFixture(b)
	base := f.ensure(b, b.Context()).Claim.GenerationID
	auth := f.publisher.authority
	if err := f.leases.RegisterRepositoryOwner(graphview.RepositoryOwner{
		GraphID: auth.GraphID, CheckoutID: auth.Owner.CheckoutID,
		Incarnation: auth.Owner.Incarnation, RepoPrefix: f.request.RepoPrefix,
	}); err != nil {
		b.Fatal(err)
	}
	manager, err := NewRefViewManager(RefViewManagerConfig{
		Store: f.builder.Store, Builder: f.builder, Leases: f.leases,
		Config: f.builder.Config, ConfigSections: dedicatedBaseConfigSections(config.Default()),
	})
	if err != nil {
		b.Fatal(err)
	}
	return &refAliasBenchmark{f, manager, base}
}

type refAliasTarget struct {
	request RefViewRequest
	want    gitstate.ResolvedSelector
	marker  string
}

func (f *refAliasBenchmark) branch(b *testing.B, i int) refAliasTarget {
	b.Helper()
	suffix := strconv.Itoa(i)
	name := "alias-" + suffix
	marker := "Marker" + suffix
	f.git(b, "switch", "-q", "-c", name)
	f.commitFile(b, "package dedicated\nfunc "+marker+"() int { return 1 }\nfunc Probe() int { return "+marker+"() }\n")
	want := gitstate.ResolvedSelector{
		FullRef: "refs/heads/" + name, CommitOID: f.git(b, "rev-parse", "HEAD"), TreeOID: f.git(b, "rev-parse", "HEAD^{tree}"),
	}
	f.git(b, "switch", "-q", "-")
	return refAliasTarget{request: RefViewRequest{
		GraphID: f.request.Identity.GraphID, RepoDir: f.request.RootPath,
		RepoPrefix: f.request.RepoPrefix, WorkspaceID: f.request.WorkspaceID, ProjectID: f.request.ProjectID,
		SelectorKind: gitstate.ViewSelectorGitRef, SelectorValue: want.FullRef,
	}, want: want, marker: marker}
}

func (f *refAliasBenchmark) check(b *testing.B, target refAliasTarget, got RefViewResult, err error) {
	b.Helper()
	if err != nil || got.State != store_sqlite.RefViewReady || got.Resolved != target.want {
		b.Fatalf("selection = %+v, err=%v, want ready at %+v", got, err, target.want)
	}
	store := f.builder.Store
	row, found, err := store.Catalog().GetRefView(b.Context(), got.RefViewID)
	if err != nil || !found || !row.ExactView || row.ActiveGenerationID != got.GenerationID ||
		row.SelectorKind != string(target.request.SelectorKind) || row.SelectorValue != target.request.SelectorValue ||
		row.ActiveRef != target.want.FullRef || row.ActiveCommit != target.want.CommitOID || row.ActiveTree != target.want.TreeOID {
		b.Fatalf("wrong route for %+v: row=%+v found=%v err=%v", target, row, found, err)
	}
	m := graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: f.leases}
	v, err := m.MaterializeRefView(b.Context(), target.request.GraphID, got.GenerationID)
	if err != nil {
		b.Fatal(err)
	}
	defer v.Close()
	prefix := f.request.RepoPrefix + "/advance.go::"
	_, calls := builderCallTargets(v.Reader, prefix+"Probe")[prefix+target.marker]
	if !calls || v.Reader.GetNode(prefix+target.marker) == nil || v.Reader.GetNode(f.request.RepoPrefix+"/base.go::Committed") == nil {
		b.Fatalf("generation %d missing base or Probe -> %s", got.GenerationID, target.marker)
	}
}

// Count physical rows, not pointers or Built flags. No selector is displaced.
func (f *refAliasBenchmark) generations(b *testing.B) int {
	b.Helper()
	filter := store_sqlite.ViewGenerationFilter{OwnerKind: refViewOwnerKind}
	n := 0
	for {
		rows, err := f.builder.Store.Catalog().ListViewGenerations(b.Context(), filter)
		if err != nil {
			b.Fatal(err)
		}
		if len(rows) == 0 {
			return n
		}
		for _, row := range rows {
			if row.BaseGenerationID != f.base || !strings.HasPrefix(row.DependencyRevision, DependencyRevisionEncodingVersion+":") {
				b.Fatalf("uncertified ref generation over base %d: %+v", f.base, row)
			}
		}
		n += len(rows)
		filter.BeforeGenerationID = rows[len(rows)-1].GenerationID
	}
}
