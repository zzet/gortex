package hooks

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/daemon"
)

// worktreeFixture lays out a primary checkout with a linked worktree nested
// under it, the shape `git worktree add .claude/worktrees/x` produces, and
// returns (primary root, worktree root).
func worktreeFixture(t *testing.T) (string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(base, "primary")
	worktree := filepath.Join(primary, ".claude", "worktrees", "x")
	admin := filepath.Join(primary, ".git", "worktrees", "x")
	for _, dir := range []string{
		admin,
		filepath.Join(primary, "src"),
		filepath.Join(worktree, "src"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(worktree, ".git")
	writeFixtureFile(t, marker, "gitdir: "+admin+"\n")
	writeFixtureFile(t, filepath.Join(admin, "commondir"), "../..\n")
	writeFixtureFile(t, filepath.Join(admin, "gitdir"), marker+"\n")
	writeFixtureFile(t, filepath.Join(primary, "src", "app.py"), "def app():\n    pass\n")
	writeFixtureFile(t, filepath.Join(worktree, "src", "new.py"), "def new():\n    pass\n")
	return primary, worktree
}

func writeFixtureFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// standardReadRemedy is the header of the unconditional read-side remedy —
// advice that resolves against the session's checkout.
const standardReadRemedy = "Call `explore` first, then use `read` instead:\n"

func TestReadDenyInForeignWorktreeNamesItsView(t *testing.T) {
	primary, worktree := worktreeFixture(t)
	stubTrackedRepos(t, primary)
	stubIndexedFile(t, true, 2)
	stubFileOutline(t, nil, false)

	file := filepath.Join(worktree, "src", "new.py")
	result := enrich(HookInput{ToolName: "Read", CWD: primary, ToolInput: map[string]any{"file_path": file}}, 0)
	if !result.deny {
		t.Fatalf("indexed worktree Read was not denied: %#v", result)
	}
	if strings.Contains(result.reason, standardReadRemedy) {
		t.Fatalf("worktree deny prescribes the session-view remedy: %q", result.reason)
	}
	sel := worktreeViewSelector(worktree)
	if !strings.Contains(result.reason, sel) {
		t.Fatalf("worktree deny does not name the worktree view %s: %q", sel, result.reason)
	}
	if strings.Count(result.reason, sel) < 4 {
		t.Fatalf("every redirected call should carry the view selector: %q", result.reason)
	}
}

func TestNativeReadSummaryUsesEmbeddedWorktreeView(t *testing.T) {
	primary, worktree := worktreeFixture(t)
	stubTrackedRepos(t, primary)
	stubIndexedFile(t, true, 1)
	want := hookFileQuery{root: worktree, path: filepath.Join("src", "new.py")}
	prev := fileSummaryFn
	t.Cleanup(func() { fileSummaryFn = prev })
	fileSummaryFn = func(_, _ string, query *hookFileQuery) (*hookFileSummary, bool) {
		if *query != want {
			t.Errorf("summary query = %+v, want %+v", *query, want)
			return nil, false
		}
		return &hookFileSummary{Symbols: []summaryNode{{Name: "new", StartLine: 1}}}, true
	}

	args := map[string]any{"file_path": filepath.Join(worktree, "src", "new.py")}
	pre := enrich(HookInput{ToolName: "Read", CWD: primary, ToolInput: args}, 0)
	post := postToolContext(postHookInput{ToolName: "Read", CWD: primary, ToolInput: args})
	if !pre.deny || !strings.Contains(pre.reason, readOutlineHeader) || !strings.Contains(post, "1 indexed symbol(s)") {
		t.Fatalf("missing worktree outline or footprint: pre=%q post=%q", pre.reason, post)
	}
}

func TestReadAdvisoryForBranchNewWorktreeFileNamesItsView(t *testing.T) {
	primary, worktree := worktreeFixture(t)
	// Tracked, indexable, not in the graph: a file the branch just added.
	stubIndexedFile(t, false, 0)

	file := filepath.Join(worktree, "src", "new.py")
	result := enrichRead(map[string]any{"file_path": file}, primary)
	if result.deny {
		t.Fatalf("not-yet-indexed worktree Read was denied: %#v", result)
	}
	if strings.Contains(result.context, "Use `explore` first") {
		t.Fatalf("branch-new worktree file got the session-view advisory: %q", result.context)
	}
	if !strings.Contains(result.context, worktreeViewSelector(worktree)) {
		t.Fatalf("advisory does not name the worktree view: %q", result.context)
	}
}

func TestReadDenyInForeignWorktreeReportsFallbackView(t *testing.T) {
	primary, worktree := worktreeFixture(t)
	st := indexedStatus(2)
	st.View = &daemon.ProbeView{Kind: daemon.ProbeViewBase, FallbackReason: "unavailable"}
	stubFileIndexScope(t, st)
	stubFileOutline(t, nil, false)

	result := enrichRead(map[string]any{"file_path": filepath.Join(worktree, "src", "new.py")}, primary)
	if !result.deny {
		t.Fatalf("indexed worktree Read was not denied: %#v", result)
	}
	if !strings.Contains(result.reason, "(unavailable)") || !strings.Contains(result.reason, "require_exact:true") {
		t.Fatalf("fallback view is not surfaced in the deny: %q", result.reason)
	}
}

func TestReadDenyKeepsStandardRemedyOutsideForeignWorktrees(t *testing.T) {
	primary, worktree := worktreeFixture(t)
	stubTrackedRepos(t, primary)
	stubIndexedFile(t, true, 7)
	stubFileOutline(t, nil, false)

	cases := []struct {
		name, file, cwd string
	}{
		{"primary file from primary", filepath.Join(primary, "src", "app.py"), primary},
		{"worktree file from inside that worktree", filepath.Join(worktree, "src", "new.py"), worktree},
		{"relative primary file", "src/app.py", primary},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := enrichRead(map[string]any{"file_path": tc.file}, tc.cwd)
			if want := baselineReadDeny(tc.file, 7); result.reason != want {
				t.Fatalf("deny = %q, want exactly %q", result.reason, want)
			}
		})
	}
	t.Run("embedded worktree with a stale backlink", func(t *testing.T) {
		writeFixtureFile(t, filepath.Join(primary, ".git", "worktrees", "x", "gitdir"), "missing/.git\n")
		file := filepath.Join(worktree, "src", "new.py")
		result := enrich(HookInput{ToolName: "Read", CWD: primary, ToolInput: map[string]any{"file_path": file}}, 0)
		if !result.deny || result.reason != baselineReadDeny(file, 7) {
			t.Fatalf("stale marker should keep the standard Read deny, got %#v", result)
		}
	})
}

// A session that was already running when Gortex was installed never loaded
// its MCP tools: the Read deny must not leave it with only tools it cannot
// call (#2405).
func TestReadDenyTellsSessionWithoutGortexToolsToRestart(t *testing.T) {
	primary, worktree := worktreeFixture(t)
	stubTrackedRepos(t, primary)
	stubIndexedFile(t, true, 3)
	stubFileOutline(t, nil, false)

	for name, file := range map[string]string{
		"session checkout": filepath.Join(primary, "src", "app.py"),
		"linked worktree":  filepath.Join(worktree, "src", "new.py"),
	} {
		t.Run(name, func(t *testing.T) {
			result := enrichRead(map[string]any{"file_path": file}, primary)
			if !result.deny {
				t.Fatalf("indexed Read was not denied: %#v", result)
			}
			for _, want := range []string{"no Gortex tools are available in this session", "restart"} {
				if !strings.Contains(result.reason, want) {
					t.Fatalf("Read deny does not tell a session without Gortex tools to restart (missing %q): %q", want, result.reason)
				}
			}
		})
	}
}

func TestNativeReadSummaryPreservesLeadingSpace(t *testing.T) {
	root := newLinkedCheckoutFixture(t).primary // a.go defines Target.
	writeFixtureFile(t, filepath.Join(root, " a.go"), "package fixture\nfunc Other() {}\nfunc Extra() {}\n")
	stubTrackedRepos(t, root)
	summaries := map[string]*hookFileSummary{
		" a.go": {Symbols: []summaryNode{{Name: "Other", StartLine: 2}, {Name: "Extra", StartLine: 3}}},
		"a.go":  {Symbols: []summaryNode{{Name: "Target", StartLine: 2}}},
	}

	for _, tc := range []struct{ name, path, rel, symbol, count string }{
		{"relative", " a.go", " a.go", "Other", "2"},
		{"absolute", filepath.Join(root, " a.go"), " a.go", "Other", "2"},
		{"dot", "./ a.go", " a.go", "Other", "2"},
		{"plain", "a.go", "a.go", "Target", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var queries []hookFileQuery
			prev := fileSummaryFn
			t.Cleanup(func() { fileSummaryFn = prev })
			fileSummaryFn = func(_, _ string, query *hookFileQuery) (*hookFileSummary, bool) {
				queries = append(queries, *query)
				summary, ok := summaries[query.path]
				return summary, ok
			}

			args := map[string]any{"file_path": tc.path}
			probes := 0
			pre := ModeDeny.enrichWithProbe(HookInput{ToolName: "Read", CWD: root, ToolInput: args}, 0, func(cwd, path string) fileIndexStatus {
				probes++
				if cwd != root || path != tc.path {
					t.Errorf("coverage key = (%q, %q), want (%q, %q)", cwd, path, root, tc.path)
				}
				return indexedStatus(len(summaries[tc.rel].Symbols))
			})
			if probes != 1 || !pre.deny || !strings.Contains(pre.reason, readOutlineHeader) {
				t.Fatalf("want one probe and a deny with outline, got %d probes and %+v", probes, pre)
			}
			post := postToolContext(postHookInput{ToolName: "Read", CWD: root, ToolInput: args})
			want := hookFileQuery{root: root, path: tc.rel}
			if !slices.Equal(queries, []hookFileQuery{want, want}) {
				t.Errorf("Pre/Post queries = %+v, want %+v twice", queries, want)
			}
			if !strings.Contains(pre.reason, tc.symbol) || !strings.Contains(post, tc.count+" indexed symbol(s)") {
				t.Errorf("want %s in outline and %s symbols in Post, got %q and %q", tc.symbol, tc.count, pre.reason, post)
			}
		})
	}
}

func TestReadOutlinePreservesOrdinarySymlinkPath(t *testing.T) {
	f := newLinkedCheckoutFixture(t)
	stubTrackedRepos(t, f.primary)
	stubIndexedFile(t, true, 2)

	nonGit := filepath.Join(t.TempDir(), "real.go")
	writeFixtureFile(t, nonGit, "package fixture\n")
	for _, tc := range []struct{ name, target string }{
		{"within repo", filepath.Join(f.primary, "a.go")},
		{"outside repo", nonGit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(f.primary, "link.go")
			if err := os.Symlink(tc.target, link); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("file symlinks unavailable: %v", err)
				}
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Remove(link); err != nil {
					t.Error(err)
				}
			})

			var got *hookFileQuery
			previous := fileSummaryFn
			fileSummaryFn = func(_, _ string, query *hookFileQuery) (*hookFileSummary, bool) {
				got = query
				return nil, false
			}
			t.Cleanup(func() { fileSummaryFn = previous })

			result := enrich(HookInput{ToolName: "Read", CWD: f.primary, ToolInput: map[string]any{"file_path": "link.go"}}, 0)
			if want := (hookFileQuery{root: f.primary, path: "link.go"}); !result.deny || got == nil || *got != want {
				t.Fatalf("Read deny = %t, outline query = %+v, want deny with %+v", result.deny, got, want)
			}
		})
	}
}

func TestGrepDenyScopedIntoForeignWorktreeNamesItsView(t *testing.T) {
	primary, worktree := worktreeFixture(t)
	stubTrackedRepos(t, primary)
	stubIndexedFile(t, true, 2)

	file := filepath.Join(worktree, "src", "new.py")
	result := enrichGrep(map[string]any{"pattern": "new", "path": file}, 0, primary)
	if !result.deny {
		t.Fatalf("indexed worktree Grep was not denied: %#v", result)
	}
	if !strings.Contains(result.reason, worktreeViewSelector(worktree)) {
		t.Fatalf("worktree Grep deny does not name the worktree view: %q", result.reason)
	}

	primaryFile := filepath.Join(primary, "src", "app.py")
	result = enrichGrep(map[string]any{"pattern": "app", "path": primaryFile}, 0, primary)
	if want := formatTrackedSearchDeny("Grep", "app"); result.reason != want {
		t.Fatalf("primary Grep deny = %q, want exactly %q", result.reason, want)
	}

	t.Run("embedded worktree symbol fallback", func(t *testing.T) {
		stubTrackedScope(t, false)
		probe := stubProbe(t, []grepSymbolHit{{Name: "new", FilePath: "src/new.py", Line: 1}}, nil)
		result := enrich(HookInput{ToolName: "Grep", CWD: primary, ToolInput: map[string]any{"pattern": "new", "path": worktree}}, 0)
		if !slices.Equal(probe.scopes, []string{worktree}) {
			t.Fatalf("symbol probe scopes = %v, want %q once", probe.scopes, worktree)
		}
		if !result.deny || !strings.Contains(result.reason, worktreeViewSelector(worktree)) {
			t.Fatalf("symbol fallback did not deny with the embedded checkout's view: %#v", result)
		}
	})
}

func TestLinkedWorktreeRootIgnoresCheckoutsAndSubmodules(t *testing.T) {
	primary, worktree := worktreeFixture(t)
	if got := linkedWorktreeRoot(filepath.Join(worktree, "src", "new.py")); got != worktree {
		t.Fatalf("linkedWorktreeRoot(worktree file) = %q, want %q", got, worktree)
	}
	if got := linkedWorktreeRoot(filepath.Join(primary, "src", "app.py")); got != "" {
		t.Fatalf("linkedWorktreeRoot(primary file) = %q, want \"\"", got)
	}
	sub := filepath.Join(primary, "vendor", "lib")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(sub, ".git"), "gitdir: ../../.git/modules/lib\n")
	if got := linkedWorktreeRoot(filepath.Join(sub, "lib.go")); got != "" {
		t.Fatalf("linkedWorktreeRoot(submodule file) = %q, want \"\"", got)
	}
	lookup := newHookRepoLookup()
	for _, dir := range []string{primary, worktree, sub} {
		got := lookup.linkedCheckout(filepath.Join(dir, "file.go"))
		var want string
		if dir == worktree {
			want = filepath.Join(primary, ".git")
		}
		if got.root != dir || got.commonDir != want {
			t.Errorf("linkedCheckout in %q = %+v, want common dir %q", dir, got, want)
		}
	}
}

func TestBashSearchKeepsConfiguredScope(t *testing.T) {
	f := newLinkedCheckoutFixture(t)
	stubTrackedRepos(t, f.primary)
	for _, tc := range []struct{ cwd, command string }{
		{f.primary, "rg Target ../target/a.go"},
		{f.target, "rg Target ../primary/a.go"},
	} {
		t.Run(filepath.Base(tc.cwd), func(t *testing.T) {
			probe := stubProbe(t, []grepSymbolHit{{Name: "Target", FilePath: "a.go", Line: 2}}, nil)
			result := enrich(HookInput{ToolName: "Bash", CWD: tc.cwd, ToolInput: map[string]any{"command": tc.command}}, 0)
			if result != (enrichResult{}) || len(probe.calls) != 0 {
				t.Fatalf("got %+v, symbol queries %v, want silent with no probe", result, probe.calls)
			}
		})
	}
}

func TestExternalLinkedWorktreeHookPosture(t *testing.T) {
	f := newLinkedCheckoutFixture(t)
	stubTrackedRepos(t, f.primary)
	var outline *hookFileQuery
	previousSummary := fileSummaryFn
	fileSummaryFn = func(_, _ string, query *hookFileQuery) (*hookFileSummary, bool) {
		outline = query
		return nil, false
	}
	t.Cleanup(func() { fileSummaryFn = previousSummary })
	stubFileIndexScopeBy(t, func(cwd, path string) fileIndexStatus {
		if abs, ok := hookAbsScopePath(path, cwd); !ok || abs != filepath.Join(f.target, "a.go") {
			t.Errorf("file probe used cwd %q and path %q, want the linked checkout file", cwd, path)
		}
		return indexedStatus(2)
	})
	oldScope := scopeTrackedFn
	scopeTrackedFn = func(cwd, scope string) (bool, bool) {
		if scope == "" {
			scope = cwd
		}
		if abs, ok := hookAbsScopePath(scope, cwd); !ok || abs != f.target {
			t.Errorf("scope probe used cwd %q and scope %q, want the linked checkout root", cwd, scope)
		}
		return true, true
	}
	t.Cleanup(func() { scopeTrackedFn = oldScope })

	for _, tc := range []struct {
		name string
		call HookInput
	}{
		{"relative Read", HookInput{ToolName: "Read", CWD: f.target, ToolInput: map[string]any{"file_path": "a.go"}}},
		{"foreign Read", HookInput{ToolName: "Read", CWD: f.primary, ToolInput: map[string]any{"file_path": filepath.Join(f.target, "a.go")}}},
		{"explicit Grep", HookInput{ToolName: "Grep", CWD: f.target, ToolInput: map[string]any{"pattern": "Target", "path": f.target}}},
		{"implicit Grep", HookInput{ToolName: "Grep", CWD: f.target, ToolInput: map[string]any{"pattern": "Target"}}},
		{"foreign Grep", HookInput{ToolName: "Grep", CWD: f.primary, ToolInput: map[string]any{"pattern": "Target", "path": f.target}}},
		{"implicit Glob", HookInput{ToolName: "Glob", CWD: f.target, ToolInput: map[string]any{"pattern": "*.go"}}},
		{"foreign Glob", HookInput{ToolName: "Glob", CWD: f.primary, ToolInput: map[string]any{"pattern": "*.go", "path": f.target}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outline = nil
			result := enrich(tc.call, 0)
			if !result.deny {
				t.Fatalf("indexed call was not denied: %#v", result)
			}
			if !strings.Contains(result.reason, worktreeViewSelector(f.target)) {
				t.Fatalf("deny does not name the linked checkout's view: %q", result.reason)
			}
			if tc.call.ToolName == "Read" {
				if want := (hookFileQuery{root: f.target, path: "a.go"}); outline == nil || *outline != want {
					t.Fatalf("Read outline query = %+v, want %+v", outline, want)
				}
			}
			advisory := applyMode(tc.call, false, ModeEnrich, result)
			if advisory.deny || strings.Contains(advisory.context, "BLOCKED") || !strings.Contains(advisory.context, worktreeViewSelector(f.target)) {
				t.Fatalf("enrich posture did not advise using the linked checkout's view: %#v", advisory)
			}
		})
	}
	t.Run("Grep symbol fallback", func(t *testing.T) {
		stubTrackedScope(t, false)
		probe := stubProbe(t, []grepSymbolHit{{Name: "Target", FilePath: "a.go", Line: 2}}, nil)
		result := enrich(HookInput{ToolName: "Grep", CWD: f.primary, ToolInput: map[string]any{"pattern": "Target", "path": f.target}}, 0)
		if len(probe.scopes) != 1 || probe.scopes[0] != f.target {
			t.Fatalf("symbol probe scopes = %v, want %q once", probe.scopes, f.target)
		}
		if !result.deny || !strings.Contains(result.reason, worktreeViewSelector(f.target)) {
			t.Fatalf("symbol fallback did not deny with the linked checkout's view: %#v", result)
		}
		advice := applyMode(HookInput{ToolName: "Grep"}, false, ModeEnrich, result)
		if advice.deny || strings.Contains(advice.context, "BLOCKED") || !strings.Contains(advice.context, worktreeViewSelector(f.target)) || !strings.Contains(advice.context, "Target — a.go:2") {
			t.Fatalf("symbol advice lost the hit or its worktree view: %#v", advice)
		}
	})
	t.Run("read-only checkout", func(t *testing.T) {
		status := indexedStatus(2)
		status.ReadOnly, status.MutationKnown = true, true
		stubFileIndexScope(t, status)
		result := enrich(HookInput{ToolName: "Read", CWD: f.target, ToolInput: map[string]any{"file_path": "a.go"}}, 0)
		if result.deny || !result.readOnlyAllowance {
			t.Fatalf("read-only checkout did not allow native access: %#v", result)
		}
	})
}

func TestExternalWorktreeEditAndWriteRedirects(t *testing.T) {
	f := newLinkedCheckoutFixture(t)
	stubTrackedRepos(t, f.primary)
	st := indexedStatus(1)
	st.MutationKnown = true
	stubFileIndexScope(t, st)
	sel := worktreeViewSelector(f.target)
	writePath := filepath.Join(f.target, "a.go")
	for _, tc := range []struct {
		tool, cwd, path, firstLine string
	}{
		{"Edit", f.target, "a.go", "Edit of a.go (indexed source). Edits require an exact worktree view."},
		{"Write", f.primary, writePath, "Write of " + hookLabel(writePath) + " (indexed source). Writes require an exact worktree view."},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			call := HookInput{ToolName: tc.tool, CWD: tc.cwd, ToolInput: map[string]any{"file_path": tc.path}}
			withEditBlocking(t, false)
			advice := enrich(call, 0)
			if got, _, _ := strings.Cut(advice.context, "\n"); got != "[Gortex] "+tc.firstLine {
				t.Errorf("advisory first line = %q, want %q", got, "[Gortex] "+tc.firstLine)
			}
			if advice.deny || !strings.Contains(advice.context, sel) {
				t.Errorf("want advisory with the worktree view, got %+v", advice)
			}
			withEditBlocking(t, true)
			block := enrich(call, 0)
			if got, _, _ := strings.Cut(block.reason, "\n"); got != "[Gortex] BLOCKED: "+tc.firstLine {
				t.Errorf("block first line = %q, want %q", got, "[Gortex] BLOCKED: "+tc.firstLine)
			}
			if !block.deny || !strings.Contains(block.reason, sel) || block.context != advice.context {
				t.Errorf("want block with the same worktree advice, got %+v", block)
			}
			if strings.Contains(block.reason, "outside the tracked repos") || !strings.Contains(block.reason, editBlockingEnvVar) {
				t.Errorf("misleading bypass hint for an automatic worktree: %q", block.reason)
			}
		})
	}
}

func TestExternalWorktreeReadAdapters(t *testing.T) {
	f := newLinkedCheckoutFixture(t)
	stubTrackedRepos(t, f.primary)
	stubIndexedFile(t, true, 1)
	sel := worktreeViewSelector(f.target)
	t.Run("Hermes", func(t *testing.T) {
		data := mustJSON(t, hermesPreToolInput{
			HookEventName: "pre_tool_call", ToolName: "read_file", CWD: f.target,
			ToolInput: map[string]any{"path": "a.go"},
		})
		out := captureStdout(t, func() { runHermesPreToolCall(data, 0, ModeDeny) })
		if d := decodeHermes(t, out); d.Action != "block" || !strings.Contains(d.Message, sel) {
			t.Fatalf("want read_file redirected to the worktree view, got %+v", d)
		}
	})
	t.Run("pi", func(t *testing.T) {
		data := mustJSON(t, PiEvent{
			Event: "tool_call", ToolName: "Read", CWD: f.target,
			ToolInput: map[string]any{"file_path": "a.go"},
		})
		if d := handlePi(data, 0, ModeDeny); !d.Block || !strings.Contains(d.Reason, sel) {
			t.Fatalf("want Read redirected to the worktree view, got %+v", d)
		}
	})
}

func TestExternalWorktreeSymlinkedAdminDirectory(t *testing.T) {
	for _, dir := range []string{filepath.Join(".git", "worktrees"), ".git"} {
		t.Run(dir, func(t *testing.T) {
			f := newLinkedCheckoutFixture(t)
			admin := filepath.Join(f.primary, dir)
			if err := os.Rename(admin, admin+"-real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Base(admin)+"-real", admin); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("directory symlinks unavailable: %v", err)
				}
				t.Fatal(err)
			}
			stubTrackedRepos(t, f.primary)
			stubIndexedFile(t, true, 2)
			stubTrackedScope(t, true)
			for _, call := range []HookInput{
				{ToolName: "Read", ToolInput: map[string]any{"file_path": "a.go"}},
				{ToolName: "Grep", ToolInput: map[string]any{"pattern": "Target"}},
				{ToolName: "Glob", ToolInput: map[string]any{"pattern": "*.go"}},
			} {
				call.CWD = f.target
				result := enrich(call, 0)
				if !result.deny || !strings.Contains(result.reason, worktreeViewSelector(f.target)) {
					t.Errorf("%s with symlinked %s: want deny with linked view, got %#v", call.ToolName, dir, result)
				}
			}
		})
	}
}

func TestPostToolUseWorktreeLookupPerEvent(t *testing.T) {
	for _, input := range []postHookInput{
		{ToolName: "Glob", ToolResponse: "a.go\nb.go\n../sibling/a.go"},
		{ToolName: "Grep", ToolResponse: "a.go:1:func A\nb.go:1:func B\n../sibling/a.go:1:func C"},
	} {
		t.Run(input.ToolName, func(t *testing.T) {
			for _, tc := range []struct {
				name          string
				markerPresent bool
			}{{"checkout", true}, {"no checkout", false}} {
				t.Run(tc.name, func(t *testing.T) {
					f := newLinkedCheckoutFixture(t)
					stubTrackedRepos(t, f.primary)
					input.CWD = f.target
					writeFixtureFile(t, filepath.Join(f.target, "b.go"), "package fixture\n")
					marker := filepath.Join(f.target, ".git")
					saved := marker + ".saved"
					from, to := marker, saved
					if !tc.markerPresent {
						if err := os.Rename(marker, saved); err != nil {
							t.Fatal(err)
						}
						from, to = saved, marker
					}
					var queries []hookFileQuery
					prev := fileSummaryFn
					t.Cleanup(func() { fileSummaryFn = prev })
					fileSummaryFn = func(_, _ string, query *hookFileQuery) (*hookFileSummary, bool) {
						if query == nil {
							t.Fatal("multi-file summary is missing its event's lookup")
						}
						queries = append(queries, *query)
						if len(queries) == 1 {
							// Change the result of a fresh directory walk after the first file.
							if err := os.Rename(from, to); err != nil {
								t.Fatal(err)
							}
						}
						return nil, false
					}
					postToolContext(input)
					postToolContext(input)
					hits := []hookFileQuery{{f.target, "a.go"}, {f.target, "b.go"}, {f.sibling, "a.go"}}
					misses := []hookFileQuery{{}, {}, {f.sibling, "a.go"}}
					want := append(slices.Clone(hits), misses...)
					if !tc.markerPresent {
						want = append(slices.Clone(misses), hits...)
					}
					if !slices.Equal(queries, want) {
						t.Errorf("summary queries across two events = %+v, want %+v", queries, want)
					}
				})
			}
		})
	}
}

func TestExternalWorktreeGrepReusesFamilyLookup(t *testing.T) {
	f := newLinkedCheckoutFixture(t)
	stubTrackedRepos(t, f.primary)
	oldScope := scopeTrackedFn
	scopeTrackedFn = func(_, _ string) (bool, bool) {
		// Scope has already admitted the target. Make a second marker read
		// fail so the remedy can only use the lookup that admitted it.
		marker := filepath.Join(f.target, ".git")
		if err := os.Rename(marker, marker+".saved"); err != nil {
			t.Fatal(err)
		}
		return true, true
	}
	t.Cleanup(func() { scopeTrackedFn = oldScope })
	result := enrich(HookInput{ToolName: "Grep", CWD: f.target, ToolInput: map[string]any{"pattern": "Target"}}, 0)
	if !result.deny || !strings.Contains(result.reason, worktreeViewSelector(f.target)) {
		t.Fatalf("want denial with the resolved worktree view, got %#v", result)
	}
}

func TestExternalLinkedWorktreeRootMatching(t *testing.T) {
	f := newLinkedCheckoutFixture(t)
	nested := filepath.Join(f.primary, ".claude", "worktrees", "nested")
	sessionGuidanceGit(t, f.primary, "worktree", "add", "--detach", nested)
	// The lookup returns physical roots, and the macOS temp folder is a symlink.
	bareBase, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(bareBase, "bare.git")
	bareWorktree := filepath.Join(bareBase, "linked")
	sessionGuidanceGit(t, f.primary, "clone", "--bare", f.primary, bare)
	sessionGuidanceGit(t, bare, "worktree", "add", "--detach", bareWorktree, "HEAD")

	// The scope gate and file lookup can run even when Git is unavailable.
	t.Setenv("PATH", t.TempDir())
	stubTrackedRepos(t, f.primary)
	if !hookCallTargetsTrackedRepo("Grep", nil, f.target) {
		t.Error("external worktree fell outside scope without Git on PATH")
	}
	check := func(path, owner, root string) {
		t.Helper()
		repo, got := newHookRepoLookup().resolve(path)
		if repo.Path != owner || got != root {
			t.Errorf("resolve(%q) = (%q, %q), want (%q, %q)", path, repo.Path, got, owner, root)
		}
	}
	for _, path := range []string{f.target, filepath.Join(f.target, "a.go"), filepath.Join(f.target, "new", "file.go")} {
		check(path, f.primary, f.target)
		if _, ok := trackedRepoForPath(path); ok || repoRootForFile(path) != "" {
			t.Errorf("configured-root lookup unexpectedly admitted %q", path)
		}
	}
	t.Run("configured subtree", func(t *testing.T) {
		stubTrackedRepos(t, filepath.Join(f.primary, "src"))
		check(f.target, "", "")
	})
	t.Run("nested checkout", func(t *testing.T) {
		if !hookCallTargetsTrackedRepo("Grep", nil, nested) {
			t.Fatal("nested worktree did not match the configured primary")
		}
	})
	t.Run("outside Git", func(t *testing.T) {
		cwd := t.TempDir()
		for _, tool := range []string{"Read", "Grep", "Glob"} {
			if hookCallTargetsTrackedRepo(tool, nil, cwd) {
				t.Errorf("%s in a non-Git directory matched a tracked repo", tool)
			}
		}
	})
	t.Run("tracked sibling", func(t *testing.T) {
		stubTrackedRepos(t, f.sibling)
		check(f.target, f.sibling, f.target)
	})
	t.Run("copied marker", func(t *testing.T) {
		marker, err := os.ReadFile(filepath.Join(f.target, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		copied := t.TempDir()
		writeFixtureFile(t, filepath.Join(copied, ".git"), string(marker))
		check(copied, "", "")
	})
	t.Run("bare family", func(t *testing.T) {
		stubTrackedRepos(t, bare)
		check(bareWorktree, bare, bareWorktree)
	})

	// The longest configured containment match still wins over a family match.
	configured := filepath.Join(f.target, "nested")
	stubTrackedRepos(t, f.primary, configured, f.target)
	check(filepath.Join(configured, "a.go"), configured, configured)
}
