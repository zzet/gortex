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
cat > "$work/schema.sh" <<'SHSCHEMA'
#!/bin/bash
set -euo pipefail
base=c2ebfc6d4662286a1f40025b2338bd94e9eeb9ea
share=f231f8d2ce13eb8cff52d073f3c302fd51a49714
release=618929fb7f33b1ddd976281ada2fe757ac535b0e
schema_tree=17be027d9028b80e6f24519abb8421d190929b5d
git fetch -q origin +refs/pull/2645/head:refs/remotes/pr/2645 +refs/pull/2656/head:refs/remotes/pr/2656
test "$(git rev-parse refs/remotes/pr/2645)" = "$share"
test "$(git rev-parse refs/remotes/pr/2656)" = "$release"

compose_schema() {
  local status
  status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$share" || status=$?
  test "$status" = 1 || return 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/ref_views.go || return 1
  test "$(git rev-parse :3:internal/indexer/ref_views.go)" = 25e4487e1470796ef089b08e0e6477b1e6584e82 || return 1
  git checkout --theirs -- internal/indexer/ref_views.go || return 1
  git add internal/indexer/ref_views.go || return 1
  git apply --index --unidiff-zero <<'PATCH_share' || return 1
diff --git a/internal/indexer/ref_views.go b/internal/indexer/ref_views.go
index 25e4487e1..9f317616d 100644
--- a/internal/indexer/ref_views.go
+++ b/internal/indexer/ref_views.go
@@ -22,0 +23 @@ import (
+	"github.com/zzet/gortex/internal/parser/tsalias"
@@ -490 +491 @@ func (m *RefViewManager) EnsureRefView(ctx context.Context, req RefViewRequest)
-	identity := m.identity(ctx, req, viewID, base, resolved.TreeOID)
+	identity, generatedConfigs := m.identityWithGenerated(ctx, req, viewID, base, resolved.TreeOID)
@@ -518 +519 @@ func (m *RefViewManager) EnsureRefView(ctx context.Context, req RefViewRequest)
-	return m.startBuild(ctx, req, view, base, resolved, identity, fingerprint)
+	return m.startBuild(ctx, req, view, base, resolved, identity, generatedConfigs, fingerprint)
@@ -805,0 +807 @@ func (m *RefViewManager) startBuild(
+	generatedConfigs *tsalias.GeneratedInputs,
@@ -843 +845 @@ func (m *RefViewManager) startBuild(
-	return m.runDetached(ctx, req, view, claimed, base, resolved, identity, flight)
+	return m.runDetached(ctx, req, view, claimed, base, resolved, identity, generatedConfigs, flight)
@@ -853 +855 @@ func (m *RefViewManager) followBuild(
-			return m.runDetached(ctx, req, view, build, base, resolved, identity, flight)
+			return m.runDetached(ctx, req, view, build, base, resolved, identity, nil, flight)
@@ -881,0 +884 @@ func (m *RefViewManager) runDetached(
+	generatedConfigs *tsalias.GeneratedInputs,
@@ -977 +980 @@ func (m *RefViewManager) runDetached(
-		finished.result, finished.err = m.runBuild(buildCtx, req, view, build, base, resolved, identity, flight)
+		finished.result, finished.err = m.runBuild(buildCtx, req, view, build, base, resolved, identity, generatedConfigs, flight)
@@ -1121,0 +1125 @@ func (m *RefViewManager) runBuild(
+	generatedConfigs *tsalias.GeneratedInputs,
@@ -1147,9 +1151,10 @@ func (m *RefViewManager) runBuild(
-			Identity:      identity,
-			Base:          baseReader,
-			RepoDir:       req.RepoDir,
-			BaseTreeOID:   base.treeOID,
-			TargetTreeOID: resolved.TreeOID,
-			RootPath:      req.RepoDir,
-			RepoPrefix:    req.RepoPrefix,
-			WorkspaceID:   req.WorkspaceID,
-			ProjectID:     req.ProjectID,
+			Identity:         identity,
+			generatedConfigs: generatedConfigs,
+			Base:             baseReader,
+			RepoDir:          req.RepoDir,
+			BaseTreeOID:      base.treeOID,
+			TargetTreeOID:    resolved.TreeOID,
+			RootPath:         req.RepoDir,
+			RepoPrefix:       req.RepoPrefix,
+			WorkspaceID:      req.WorkspaceID,
+			ProjectID:        req.ProjectID,
@@ -1426,0 +1432,7 @@ func (m *RefViewManager) identity(
+	identity, _ := m.identityWithGenerated(ctx, req, viewID, base, targetTree)
+	return identity
+}
+
+func (m *RefViewManager) identityWithGenerated(
+	ctx context.Context, req RefViewRequest, viewID string, base primaryBase, targetTree string,
+) (GenerationIdentity, *tsalias.GeneratedInputs) {
@@ -1427,0 +1440,13 @@ func (m *RefViewManager) identity(
+	// The memoized digest covers the configuration. The generated configs a
+	// committed tree names are a property of THAT tree, so they widen the
+	// digest here, per tree, the way a checkout's commit layer does. A tree
+	// that names none keeps the memoized digest and is not rebuilt.
+	generated := readGeneratedConfigInputs(ctx, req.RepoDir, targetTree)
+	if generated != nil {
+		if digest := generated.Identity(); digest != "" {
+			_, fingerprint, err := snapshotDedicatedBaseConfig(m.config, req.RepoPrefix, req.WorkspaceID, req.ProjectID)
+			if err == nil {
+				keys.configHash = checkoutConfigHashWithGenerated(fingerprint, m.sectionsFor(req.RepoPrefix), digest)
+			}
+		}
+	}
@@ -1445 +1470 @@ func (m *RefViewManager) identity(
-		return identity
+		return identity, generated
@@ -1452 +1477 @@ func (m *RefViewManager) identity(
-	return identity
+	return identity, generated
PATCH_share
  test "$(git rev-parse :internal/indexer/ref_views.go)" = 9f317616d29a3154460e7f0a3e9de9cc8ff5a87c || return 1
  git diff --cached --check || return 1
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge shared ref payloads with generated config identity' || return 1
  status=0
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false -c rerere.enabled=false merge -q --no-ff --no-commit "$release" || status=$?
  test "$status" = 1 || return 1
  test "$(git diff --name-only --diff-filter=U)" = internal/indexer/ref_view_retention.go || return 1
  test "$(git rev-parse :3:internal/indexer/ref_view_retention.go)" = c4db8ca9e8dc31f0a812bd06299112c00e868866 || return 1
  git checkout --theirs -- internal/indexer/ref_view_retention.go || return 1
  git add internal/indexer/ref_view_retention.go || return 1
  git apply --index --unidiff-zero <<'PATCH_release' || return 1
diff --git a/internal/indexer/ref_view_retention.go b/internal/indexer/ref_view_retention.go
index c4db8ca9e..714e41088 100644
--- a/internal/indexer/ref_view_retention.go
+++ b/internal/indexer/ref_view_retention.go
@@ -3,0 +4 @@ import (
+	"cmp"
@@ -35,2 +36,2 @@ type RefViewRetention struct {
-	// RetainInactive is how long to keep an inactive selector and its
-	// generation, including selectors that never resolved.
+	// RetainInactive protects each selector after its last selection.
+	// Any protected selector keeps the shared generation.
@@ -86,3 +87 @@ type refViewInventoryEntry struct {
-	refViewID        string
-	routeEpoch       int64
-	lastSelected     int64
+	selectors        []store_sqlite.RefViewPointer // oldest first; the newest protects the payload
@@ -99 +98 @@ type refViewGraphInventory struct {
-// refViewCandidate is one ref-view generation the sweep is deciding about.
+// refViewCandidate offers a guarded selector release or an unpointed payload.
@@ -103,6 +102 @@ type refViewCandidate struct {
-	detachOnly   bool // forget a stale selector, not its child-pinned payload
-	// refViewID is the view still pointing at this generation, empty when
-	// nothing does. The pointer is a reference the guarded retire refuses on,
-	// so evicting the payload means forgetting the view first — which is
-	// exactly what eviction means: the next selection of that selector
-	// resolves it again and rebuilds.
+	detachOnly   bool // a child or another fresh selector protects this payload
@@ -134 +128 @@ func (e refViewInventoryEntry) needsRecovery() bool {
-	return e.refViewID == "" && (e.state == store_sqlite.ViewGenerationReady || e.state == store_sqlite.ViewGenerationSuperseded)
+	return len(e.selectors) == 0 && (e.state == store_sqlite.ViewGenerationReady || e.state == store_sqlite.ViewGenerationSuperseded)
@@ -186 +180 @@ func (l *CheckoutLifecycle) collectRefViewInventoryWith(
-	listPointers func(context.Context, []int64) (map[int64]store_sqlite.RefViewPointer, error),
+	listPointers func(context.Context, []int64) ([]store_sqlite.RefViewPointer, error),
@@ -241 +235,13 @@ func (l *CheckoutLifecycle) collectRefViewInventoryWith(
-				p := pointers[r.GenerationID]
+				// Both streams descend by generation ID. Keep each selector
+				// snapshot on exactly one physical inventory entry.
+				n := 0
+				for n < len(pointers) && pointers[n].GenerationID == r.GenerationID {
+					n++
+				}
+				selectors := pointers[:n:n]
+				pointers = pointers[n:]
+				if n > 1 {
+					slices.SortFunc(selectors, func(a, b store_sqlite.RefViewPointer) int {
+						return cmp.Or(cmp.Compare(a.LastSelected, b.LastSelected), cmp.Compare(a.RefViewID, b.RefViewID))
+					})
+				}
@@ -245 +251 @@ func (l *CheckoutLifecycle) collectRefViewInventoryWith(
-					createdAt: r.CreatedAt, publishedAt: r.PublishedAt, refViewID: p.RefViewID, routeEpoch: p.RouteEpoch, lastSelected: p.LastSelected,
+					createdAt: r.CreatedAt, publishedAt: r.PublishedAt, selectors: selectors,
@@ -280,8 +286,3 @@ func (l *CheckoutLifecycle) collectRefViewInventoryWith(
-// dedupRefViewPointers ensures each ref_view_id appears on at most one
-// generation across multi-page pointer lookups. Because ref_view_id is the
-// primary key of ref_views (unique within one page query) and pages run
-// sequentially on SQLite WAL, a duplicate can only occur when a view moved to
-// an older generation between pages (including delete-and-recreate where
-// route_epoch resets to 0). The later page entry is unconditionally the newer
-// observation, so the displaced earlier entry becomes unpointed and the view
-// is not counted as kept twice.
+// A selector may move to an older generation between page reads. Keep the
+// last observation even if a delete/recreate reset its epoch. Only the moved
+// selector leaves its earlier generation; its siblings keep their own recency.
@@ -289,5 +290,14 @@ func dedupRefViewPointers(entries []refViewInventoryEntry) {
-	var seen map[string]int
-	for i := range entries {
-		id := entries[i].refViewID
-		if id == "" {
-			continue
+	seen := map[string]bool{}
+	for i := len(entries) - 1; i >= 0; i-- {
+		selectors := entries[i].selectors
+		n := 0
+		for j := range selectors {
+			id := selectors[j].RefViewID
+			if seen[id] {
+				continue
+			}
+			seen[id] = true
+			if n != j {
+				selectors[n] = selectors[j]
+			}
+			n++
@@ -295,9 +305 @@ func dedupRefViewPointers(entries []refViewInventoryEntry) {
-		if seen == nil {
-			seen = make(map[string]int)
-		}
-		if prevIdx, dup := seen[id]; dup {
-			entries[prevIdx].refViewID = ""
-			entries[prevIdx].routeEpoch = 0
-			entries[prevIdx].lastSelected = 0
-		}
-		seen[id] = i
+		entries[i].selectors = selectors[:n]
@@ -540,4 +542 @@ func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refV
-		prev := byID[e.generationID]
-		if prev == nil || e.refViewID != "" && (prev.refViewID == "" || e.lastSelected > prev.lastSelected || e.lastSelected == prev.lastSelected && e.refViewID < prev.refViewID) {
-			byID[e.generationID] = e
-		}
+		byID[e.generationID] = e
@@ -561,2 +560 @@ func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refV
-	// Only ancestors need a pin set: each selector's own recency is on
-	// the entry. This avoids separate protected, eligible and survivor maps.
+	// A fresh selector protects its generation and all in-scope ancestors.
@@ -565 +563 @@ func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refV
-		if e := byID[id]; e.refViewID != "" && e.lastSelected >= cutoff {
+		if byID[id].hasFreshSelector(cutoff) {
@@ -572 +570 @@ func (l *CheckoutLifecycle) refViewEvictions(ctx context.Context, inventory refV
-		return e.refViewID != "" && e.lastSelected >= cutoff || pinned[e.generationID]
+		return e.hasFreshSelector(cutoff) || pinned[e.generationID]
@@ -615 +613 @@ evict:
-		if !evict(e.candidate(reason)) {
+		if !e.offer(ctx, cutoff, reason, false, evict) {
@@ -636 +634 @@ evict:
-	// Only a surviving child can still pin a stale selector's payload.
+	// A surviving child or a fresh sibling may still pin a stale selector's payload.
@@ -641 +639 @@ evict:
-		if children[id] > 0 && !blocked[id] && e.refViewID != "" && e.lastSelected < cutoff {
+		if !blocked[id] && len(e.selectors) > 0 && e.selectors[0].LastSelected < cutoff {
@@ -652,3 +650 @@ evict:
-		candidate := e.candidate(viewmetrics.EvictedStale)
-		candidate.detachOnly = true
-		evict(candidate)
+		e.offer(ctx, cutoff, viewmetrics.EvictedStale, true, evict)
@@ -659,4 +655,7 @@ evict:
-func (e *refViewInventoryEntry) candidate(reason string) refViewCandidate {
-	return refViewCandidate{
-		generationID: e.generationID, state: e.state, refViewID: e.refViewID,
-		routeEpoch: e.routeEpoch, lastSelected: e.lastSelected, reason: reason,
+// Release stale selectors independently. A refused release (including a
+// concurrent touch) must not prevent another stale alias from detaching.
+// Only the catalog's last-consumer guard can authorize a payload handoff.
+func (e *refViewInventoryEntry) offer(ctx context.Context, cutoff int64, reason string, detachOnly bool, evict func(refViewCandidate) bool) bool {
+	c := refViewCandidate{generationID: e.generationID, state: e.state, reason: reason, detachOnly: detachOnly}
+	if len(e.selectors) == 0 {
+		return evict(c)
@@ -663,0 +663,14 @@ func (e *refViewInventoryEntry) candidate(reason string) refViewCandidate {
+	for _, p := range e.selectors {
+		if p.LastSelected >= cutoff || ctx.Err() != nil {
+			break
+		}
+		c.refViewID, c.routeEpoch, c.lastSelected = p.RefViewID, p.RouteEpoch, p.LastSelected
+		if evict(c) && !detachOnly {
+			return true
+		}
+	}
+	return false
+}
+
+func (e *refViewInventoryEntry) hasFreshSelector(cutoff int64) bool {
+	return len(e.selectors) > 0 && e.selected() >= cutoff
@@ -667,2 +680,2 @@ func (e *refViewInventoryEntry) selected() int64 {
-	if e.refViewID != "" {
-		return e.lastSelected
+	if n := len(e.selectors); n > 0 {
+		return e.selectors[n-1].LastSelected
PATCH_release
  test "$(git rev-parse :internal/indexer/ref_view_retention.go)" = 714e410887654dfd937267b9595408116b37c72b || return 1
  git diff --cached --check || return 1
  git -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false commit -qm 'Merge dedicated storage retirement with shared ref retention' || return 1
  test "$(git rev-parse HEAD^{tree})" = 17be027d9028b80e6f24519abb8421d190929b5d || return 1
  git merge-base --is-ancestor "$share" HEAD || return 1
  git merge-base --is-ancestor "$release" HEAD || return 1
}

test "$(git rev-parse HEAD)" = "$base"
compose_schema

SHSCHEMA
(cd "$work/code" && bash "$work/schema.sh")
if [ "$side" = trial ]; then
  git -C "$work/code" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
  test "$(git -C "$work/code" rev-parse HEAD^{tree})" = 979d16e8d85305a6c01c32c8942f3d0ffdd1ebcc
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
