#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
root="$RUNNER_TEMP/real-caddy-binding-coverage"
mkdir -p "$root/corpus"
export GO_BINDING_CORPUS="$root/corpus"
case "$PART" in 1) GO_BINDING_MODE=workspace;; 2) GO_BINDING_MODE=module;; *) exit 2;; esac
export GO_BINDING_MODE
base=e1f63ca0a838efb87492e85659c3ad9c10ac4234
pin=39961bf4d789c39adfbaa2a7af85a1cc36303bd0
git fetch -q origin +refs/pull/3724/head:refs/remotes/pr/3724
test "$(git rev-parse refs/remotes/pr/3724)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$root/$arm" "$base"; done
git -C "$root/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$root/trial" rev-parse HEAD^{tree})" = 837a917d9c00b4f5f140db17390a0a5deb597457
fixture() {
  local name=$1 origin=$2 commit=$3
  local dest="$GO_BINDING_CORPUS/$name"
  mkdir -p "$dest"
  curl -fsSL --retry 2 "https://codeload.github.com/$origin/tar.gz/$commit" -o "$root/source.tgz"
  gzip -dc "$root/source.tgz" > "$root/source.tar"
  test "$(git get-tar-commit-id < "$root/source.tar")" = "$commit"
  tar -xf "$root/source.tar" -C "$dest" --strip-components=1
}
fixture caddy caddyserver/caddy 0d98caea58f794f88e709b1bef2880996a471bca
fixture provider-a/zap uber-go/zap fcf8ee58669e358bbd6460bef5c2ee7a53c0803a
fixture provider-b/zap uber-go/zap 7b755a3910491932656b01f2013b8bf41e74d4e8
grep -q 'zap.String(' "$GO_BINDING_CORPUS/caddy/admin.go"
grep -q '^module go.uber.org/zap$' "$GO_BINDING_CORPUS/provider-a/zap/go.mod" "$GO_BINDING_CORPUS/provider-b/zap/go.mod"
cat > "$root/real_caddy_manifest_layers_test.go" <<'GO'
//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

func TestRealCaddyGoManifestBinding(t *testing.T) {
	arm, mode, corpus := os.Getenv("GO_BINDING_ARM"), os.Getenv("GO_BINDING_MODE"), os.Getenv("GO_BINDING_CORPUS")
	if corpus == "" || (mode != "workspace" && mode != "module") || (arm != "base" && arm != "trial") {
		t.Fatal("set the fixture, exact build arm, and manifest mode")
	}
	builderIsolateGit(t)
	dir := builderTempDir(t, "real-caddy-go-binding")
	if err := os.CopyFS(dir, os.DirFS(corpus)); err != nil {
		t.Fatal(err)
	}
	read := func(relative string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, relative))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write := func(relative, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, relative), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const caller = "caddy/admin.go"
    if !strings.Contains(read("caddy/cmd/main.go"), `"go.uber.org/zap/exp/zapslog"`) {
        t.Fatal("missing Caddy's nested zapslog import")
    }
	if project := read(caller); !strings.Contains(project, `"go.uber.org/zap"`) || !strings.Contains(project, "zap.String(") {
		t.Fatal("the source fixture no longer supplies the actual Caddy zap.String caller")
	}
	module := read("caddy/go.mod")
	var work string
	for _, line := range strings.Split(module, "\n") {
		if strings.HasPrefix(line, "go ") {
			work = line + "\n\nuse ./caddy\n"
			break
		}
	}
	if work == "" || strings.Contains(module, "replace go.uber.org/zap") {
		t.Fatal("expected the original Go directive and no upstream Zap replacement")
	}
	const dependency = "\nreplace go.uber.org/zap => "
	setFolder := func(folder string, commentOnly bool) {
		t.Helper()
		text, relative := work, "go.work"
		if mode == "module" {
			write("go.work", work)
			text, relative = module, "caddy/go.mod"
		}
		if folder != "" {
			path := "./" + folder
			if mode == "module" {
				path = "../" + folder
			}
			text += dependency + path + "\n"
		}
		if commentOnly {
			text += "\n// Unrelated manifest note.\n"
		}
		write(relative, text)
	}
	checkCompilerFolder := func(label, expected string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "go", "list", "-m", "-json", "go.uber.org/zap")
		cmd.Dir = filepath.Join(dir, "caddy")
		cmd.Env = append(os.Environ(), "GOWORK="+filepath.Join(dir, "go.work"), "GOTOOLCHAIN=local")
		reply, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s go list: %v", label, err)
		}
		var module struct {
			Replace *struct{ Dir string }
		}
		if err := json.Unmarshal(reply, &module); err != nil {
			t.Fatal(err)
		}
		if module.Replace == nil || !strings.HasSuffix(filepath.ToSlash(module.Replace.Dir), "/"+expected) {
			t.Fatalf("%s go list chose %s", label, reply)
		}
	}
	commit := func(label string) string {
		t.Helper()
		builderGit(t, dir, "add", "-f", "-A")
		builderGit(t, dir, "commit", "-q", "-m", label)
		return builderGit(t, dir, "rev-parse", "HEAD^{tree}")
	}
	builderGit(t, dir, "init", "--initial-branch=main")
	setFolder("provider-a/zap", false)
	baseTree := commit("first provider")
	checkCompilerFolder("base", "provider-a/zap")
	mgr := goTypesManager(t)
	index := semanticIndexOver(mgr, builderGoRegistry)
	store := builderOpenStore(t, "caddy-go-layers")
	index(t, store, dir)
	var current graph.Reader = store.AtGeneration(0)
	callerTargets := func(reader graph.Reader) (imports, calls []string) {
		for _, edge := range reader.AllEdges() {
			if edge.FilePath != builderRepoPrefix+"/"+caller {
				continue
			}
			if strings.Contains(edge.To, "/provider-") {
				if edge.Kind == graph.EdgeImports {
					imports = append(imports, edge.To)
				}
				if edge.Kind == graph.EdgeCalls && strings.HasSuffix(edge.To, "::String") {
					calls = append(calls, edge.To)
				}
			}
		}
		slices.Sort(imports)
		slices.Sort(calls)
		return slices.Compact(imports), slices.Compact(calls)
	}
	inFolder := func(rows []string, name string) bool {
		return len(rows) > 0 && !slices.ContainsFunc(rows, func(row string) bool { return !strings.Contains(row, "/"+name+"/") })
	}
    type sourceSite struct {
      file string
      from string
      kind graph.EdgeKind
      line int
    }
    sourceTargets := func(reader graph.Reader) map[sourceSite]map[string]bool {
      hits := make(map[sourceSite]map[string]bool)
      for _, e := range reader.AllEdges() {
        if e == nil || !strings.Contains(e.To, "/provider-") || !strings.HasSuffix(e.FilePath, ".go") {
          continue
        }
        site := sourceSite{e.FilePath, e.From, e.Kind, e.Line}
        if hits[site] == nil {
          hits[site] = make(map[string]bool)
        }
        hits[site][e.To] = true
      }
      return hits
    }
    reportCoverage := func(label string, view, fresh graph.Reader, report BuildReport) bool {
      current, want := sourceTargets(view), sourceTargets(fresh)
      derived := make(map[string]bool)
      for _, file := range report.ClosureDependentPaths {
        derived[strings.TrimPrefix(file, builderRepoPrefix+"/")] = true
      }
      visited, missing, stale := map[string]int{}, map[string]int{}, map[string]int{}
      var comparison []string
      sites := make(map[sourceSite]bool)
      for site := range current { sites[site] = true }
      for site := range want { sites[site] = true }
      targeted, wrong, nested := 0, 0, 0
      for site := range sites {
        wanted := want[site]
        path := strings.TrimPrefix(site.file,builderRepoPrefix+"/")
        group := "provider"
        if strings.HasPrefix(path,"caddy/") {
          group = "caddy"
        }
        if derived[path] {
          group += "/derived"
        } else {
          group += "/outside-derived"
        }
        visited[group]++
        strict := path == "caddy/cmd/main.go" && (site.kind == graph.EdgeCalls || site.kind == graph.EdgeImports) ||
          path == "caddy/modules/caddyhttp/marshalers.go" && site.kind == graph.EdgeImplements
        if strict { targeted += len(wanted) }
        for to := range wanted {
          if path == "caddy/cmd/main.go" && strings.Contains(to, "zapslog") { nested++ }
          if !current[site][to] {
            missing[group]++
            if strict { wrong++ }
            comparison=append(comparison, fmt.Sprintf("%s missing %s:%d %s %s",group,path,site.line,site.kind,to))
          }
        }
        for to := range current[site] {
          if !wanted[to] {
            stale[group]++
            if strict { wrong++ }
            comparison=append(comparison, fmt.Sprintf("%s extra %s:%d %s %s",group,path,site.line,site.kind,to))
          }
        }
      }
      t.Logf("CADDY COVERAGE %s %s %s truncated=%t derived=%d sites=%v missing=%v extra=%v",arm,mode,label,report.ClosureDependentsTruncated,len(derived),visited,missing,stale)
      slices.Sort(comparison)
      for _, record := range comparison[:min(len(comparison),20)] {
        t.Logf("CADDY COVERAGE DIFFERENCE %s %s %s %s",arm,mode,label,record)
      }
  t.Logf("CADDY SCOPED WITNESS %s %s %s rows=%d differences=%d nested=%d",arm,mode,label,targeted,wrong,nested)
      return targeted >= 5 && wrong == 0
    }
	startImports, startCalls := callerTargets(current)
	if !inFolder(startImports, "provider-a/zap") || !inFolder(startCalls, "provider-a/zap") {
		t.Fatalf("fresh baseline missing actual Zap edges: import=%v call=%v", startImports, startCalls)
	}
	layerBuilder := builderNewBuilderOver(store, builderGoRegistry)
	layerBuilder.Semantic = mgr
	failures := 0
	check := func(label, want string, generation int64, report BuildReport, elapsed time.Duration) graph.Reader {
		t.Helper()
		checkCompilerFolder(label, want)
		layer, err := graphview.NewGenerationLayer(store.AtGeneration(generation))
		if err != nil {
			t.Fatal(err)
		}
		view := graph.NewOverlaidViewWithLayer(current, layer)
		fresh := builderOpenStore(t, "caddy-go-fresh")
		index(t, fresh, dir)
		covered := reportCoverage(label, view, fresh, report)
		gotImports, gotCalls := callerTargets(view)
		wantImports, wantCalls := callerTargets(fresh)
		if !inFolder(wantImports, want) || !inFolder(wantCalls, want) {
			t.Fatalf("%s clean reference differs from go list: %v %v", label, wantImports, wantCalls)
		}
		ok := slices.Equal(gotImports, wantImports) && slices.Equal(gotCalls, wantCalls)
		t.Logf("CADDY GO BINDING %s %s %s elapsed=%v derived=%d equal=%t imports=%v calls=%v", arm, mode, label, elapsed, len(report.ClosureDependentPaths), ok, gotImports, gotCalls)
		if !ok || !covered || (label == "comment-only" && len(report.ClosureDependentPaths) != 0) {
			failures++
		}
		return view
	}
	committed := func(label, folder string, harmless bool) {
		t.Helper()
		setFolder(folder, harmless)
		destination := commit(label)
		identity := builderDirtyIdentity()
		identity.LayerID = "binding-" + label
		start := time.Now()
		id, report, err := layerBuilder.BuildCommitLayer(t.Context(), CommitLayerRequest{
			Identity: identity, Base: commitLayerBase{Reader: current}, RepoDir: dir,
			BaseTreeOID: baseTree, TargetTreeOID: destination, RepoPrefix: builderRepoPrefix,
			WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		})
		if err != nil {
			t.Fatal(err)
		}
		current, baseTree = check(label, folder, id, report, time.Since(start)), destination
	}
	dirty := func(label, folder string) {
		t.Helper()
		setFolder(folder, false)
		start := time.Now()
		id, report, err := layerBuilder.BuildDirtyLayer(t.Context(), DirtyLayerRequest{
			Identity: builderDirtyIdentity(), Base: commitLayerBase{Reader: current}, CheckoutRoot: dir,
			RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		})
		if err != nil {
			t.Fatal(err)
		}
		check(label, folder, id, report, time.Since(start))
	}
	committed("comment-only", "provider-a/zap", true)
	committed("replacement", "provider-b/zap", false)
	dirty("restore-dirty", "provider-a/zap")
	committed("restore-commit", "provider-a/zap", false)
	dirty("move-dirty", "provider-b/zap")
	if arm == "trial" && failures > 0 {
		t.Fatalf("%d real source comparisons failed", failures)
	}
}
GO
status=0
for arm in base trial; do
  cd "$root/$arm"
  test ! -e internal/indexer/real_caddy_manifest_layers_test.go
  cp "$root/real_caddy_manifest_layers_test.go" internal/indexer/
  gofmt -w internal/indexer/real_caddy_manifest_layers_test.go
  if GO_BINDING_ARM="$arm" go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 ./internal/indexer -run '^TestRealCaddyGoManifestBinding$' -timeout 45m -count=1 -v; then
    printf 'RESULT Caddy exact Go manifest layer %s %s\n' "$GO_BINDING_MODE" "$arm"
  else
    status=1
  fi
done
exit "$status"
