#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=c2ebfc6d4662286a1f40025b2338bd94e9eeb9ea
pin=c72a0a40c324224660e09672f9520df9c764514d
project=b4617d0b9670ad14039b2739167fd35a60f557c5
work="$RUNNER_TEMP/ref-contract-real"
export REF_CONTRACT_PROJECT="$work/mux"
mkdir -p "$REF_CONTRACT_PROJECT"
git fetch -q origin +refs/pull/3715/head:refs/remotes/pr/3715
test "$(git rev-parse refs/remotes/pr/3715)" = "$pin"
case "$PART" in 1) side=base;; 2) side=trial;; *) exit 2;; esac
git worktree add -q --detach "$work/code" "$base"
if [ "$side" = trial ]; then
  git -C "$work/code" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
  test "$(git -C "$work/code" rev-parse HEAD^{tree})" = 56149e16bdd3fa6f6293f8a4efb4a595f8cff9da
fi
curl -fsSL --retry 2 "https://codeload.github.com/gorilla/mux/tar.gz/$project" -o "$work/source.tgz"
gzip -dc "$work/source.tgz" > "$work/source.tar"
test "$(git get-tar-commit-id < "$work/source.tar")" = "$project"
tar -xf "$work/source.tar" -C "$REF_CONTRACT_PROJECT" --strip-components=1
cd "$work/code"
file=internal/indexer/real_ref_contract_ancestry_test.go
test ! -e "$file"
cat > "$file" <<'GO'
//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
    "context"
    "os"
    "path/filepath"
    "strings"
    "testing"
    "time"

    "github.com/stretchr/testify/require"
    "github.com/zzet/gortex/internal/gitstate"
    "github.com/zzet/gortex/internal/graph"
    "github.com/zzet/gortex/internal/graph/store_sqlite"
    "github.com/zzet/gortex/internal/graphview"
)

func TestRealRefContractAncestryMux(t *testing.T) {
    project := os.Getenv("REF_CONTRACT_PROJECT")
    arm := os.Getenv("REF_CONTRACT_ARM")
    require.NotEmpty(t, project)
    require.Contains(t, []string{"base", "trial"}, arm)
    files,err:=os.ReadDir(project)
    require.NoError(t,err)
    tree:=make(map[string]string)
    for _, file :=range files {
        if !file.Type().IsRegular() || (filepath.Ext(file.Name())!=".go" && file.Name()!="go.mod" && file.Name()!="go.sum") { continue }
        data,err:=os.ReadFile(filepath.Join(project,file.Name()))
        require.NoError(t,err)
        tree[file.Name()]=string(data)
    }
    require.Contains(t,tree["mux.go"],"func (r *Router) Handle(path string, handler http.Handler) *Route")
    require.Contains(t,tree["go.mod"],"module github.com/gorilla/mux")
    ctx,cancel:=context.WithTimeout(t.Context(),2*time.Minute)
    defer cancel()
    b,req,git:=privateDedicatedBuilderFixture(t)
    b.SetContractCoreRuntime(ContractCoreRuntimeHooks{})
    req.Identity.ExtractorVersions=b.extractorVersionsFingerprint()
    builderWriteTree(t,req.RootPath,tree)
    fixture:=dedicatedDeltaFixture{builder:b,request:req,git:git}
    req.Identity.TreeOID=fixture.commit(t)
    req.Identity.ProvenanceCommitOID=git("rev-parse","HEAD")
    fixture.request=req
    indexAsyncCopyPrimary(t,b,req,true)
    original,found,err:=b.Store.ContractInputStateContext(ctx,req.RepoPrefix,"")
    require.NoError(t,err)
    require.True(t,found && original.Accepted)
    db:=b.Store.Catalog()
    authority,err:=db.AcquireDedicatedBaseAuthority(ctx,store_sqlite.AcquireDedicatedBaseAuthorityRequest{
        GraphID:req.Identity.GraphID,Owner:store_sqlite.DedicatedBaseOwner{CheckoutID:req.Identity.CheckoutID,Incarnation:"private-incarnation"},Token:"ref-real-ancestry",
    })
    require.NoError(t,err)
    desire,err:=db.RecordDedicatedBaseDesire(ctx,store_sqlite.RecordDedicatedBaseDesireRequest{Authority:authority,
        Identity:store_sqlite.DedicatedBaseIdentity{TreeOID:req.Identity.TreeOID,ConfigHash:req.Identity.ConfigHash,ExtractorVersions:req.Identity.ExtractorVersions,ResolverVersion:req.Identity.ResolverVersion},
    })
    require.NoError(t,err)
    claim,err:=db.ClaimDedicatedBaseBuild(ctx,store_sqlite.ClaimDedicatedBaseBuildRequest{Desire:desire,AttemptToken:"ref-real-copy",ProvenanceCommitOID:req.Identity.ProvenanceCommitOID,CreatedAt:1})
    require.NoError(t,err)
    copied,_,err:=b.BuildClaimedDedicatedBase(ctx,ClaimedDedicatedBaseRequest{Claim:claim,RootPath:req.RootPath,WorkspaceID:req.WorkspaceID,ProjectID:req.ProjectID})
    require.NoError(t,err)
    _,err=db.AdoptDedicatedBaseGeneration(ctx,store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim:claim})
    require.NoError(t,err)
    copiedHeader,found,err:=b.Store.AtGeneration(copied).ContractInputStateContext(ctx,req.RepoPrefix,"")
    require.NoError(t,err)
    require.True(t,found && copiedHeader.Accepted)
    require.Equal(t,original.InputFingerprint,copiedHeader.InputFingerprint)
    slots:=graphview.NewLeaseManager()
    materializer:=&graphview.Materializer{Store:b.Store,Catalog:db,Leases:slots,Logger:b.Logger}
    lower,err:=materializer.MaterializeRefView(ctx,req.Identity.GraphID,copied)
    require.NoError(t,err)
    defer lower.Close()
    fixture.baseClaim=claim
    fixture.base=commitLayerBase{Reader:lower.Reader,corpus:b.Store.AtGeneration(copied)}

    fixture.write(t,"review_boundary.go",`package mux

import "net/http"

func RegisterReviewRoute(m *http.ServeMux) {
    m.HandleFunc("/review-ancestry", reviewHandler)
}

func reviewHandler(writer http.ResponseWriter, request *http.Request) {
    writer.WriteHeader(http.StatusAccepted)
}
`)
    change:=fixture.reserve(t,fixture.commit(t))
    delta,_,err:=b.BuildClaimedDedicatedDelta(ctx,change)
    require.NoError(t,err)
    _,err=db.AdoptDedicatedBaseGeneration(ctx,store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim:change.Claim})
    require.NoError(t,err)
    deltaHeader,found,err:=b.Store.AtGeneration(delta).ContractInputStateContext(ctx,req.RepoPrefix,req.Identity.CheckoutID)
    require.NoError(t,err)
    require.True(t,found && deltaHeader.Accepted)
    require.Equal(t,req.Identity.CheckoutID,deltaHeader.CheckoutID)
    t.Logf("selected checkout actor differs; input fingerprint changed=%t",copiedHeader.InputFingerprint!=deltaHeader.InputFingerprint)
    row,found,err:=db.GetViewGeneration(ctx,delta)
    require.NoError(t,err)
    require.True(t,found)
    require.Equal(t,copied,row.BaseGenerationID)

    fixture.write(t,"review_route.go","package mux\nimport \"net/http\"\nfunc PublishedRoute(r *Router, path string, handler http.Handler) *Route {\n    return r.Handle(path, handler)\n}\n")
    fixture.commit(t)
    manager,err:=NewRefViewManager(RefViewManagerConfig{Store:b.Store,Builder:b,Config:b.Config,Leases:slots,Logger:b.Logger})
    require.NoError(t,err)
    request:=RefViewRequest{GraphID:req.Identity.GraphID,SelectorKind:gitstate.ViewSelectorCommit,SelectorValue:git("rev-parse","HEAD"),RepoDir:req.RootPath,RepoPrefix:req.RepoPrefix,WorkspaceID:req.WorkspaceID,ProjectID:req.ProjectID}
    result,err:=manager.EnsureRefView(ctx,request)
    if arm=="base" {
        require.ErrorContains(t,err,"catalog guard mismatch")
        t.Logf("REF CONTRACT base copied=%d delta=%d refused guarded write",copied,delta)
        return
    }
    require.NoError(t,err)
    require.Equal(t,store_sqlite.RefViewReady,result.State)
    published,found,err:=db.GetViewGeneration(ctx,result.GenerationID)
    require.NoError(t,err)
    require.True(t,found)
    require.Equal(t,delta,published.BaseGenerationID)
    view,err:=materializer.MaterializeRefView(ctx,req.Identity.GraphID,result.GenerationID)
    require.NoError(t,err)
    defer view.Close()
    caller:=req.RepoPrefix+"/review_route.go::PublishedRoute"
    target:=req.RepoPrefix+"/mux.go::Router.Handle"
    qualified:=false
    for _,edge:=range view.Reader.GetOutEdges(caller) {
        if edge.Kind==graph.EdgeCalls && (edge.To==target || strings.HasPrefix(edge.To,target+"#")) { qualified=true }
    }
    require.True(t,qualified,"selected ref must serve the witness through the existing Router.Handle method")
    again,err:=manager.EnsureRefView(ctx,request)
    require.NoError(t,err)
    require.Equal(t,result.GenerationID,again.GenerationID)
    require.False(t,again.Built)
    t.Logf("REF CONTRACT trial copied=%d delta=%d ref=%d qualifying caller retained",copied,delta,result.GenerationID)
}
GO
gofmt -w "$file"
REF_CONTRACT_ARM="$side" go test -trimpath -race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestRealRefContractAncestryMux$' -count=1 -timeout 8m -v
