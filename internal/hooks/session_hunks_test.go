package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/gitcmd"
)

func hunkDigest(s string) string { return batchDigest([]byte(s)) }

func hunkCheckout(t *testing.T, name, head string) (primary, linked string) {
	t.Helper()
	withSessionDir(t)
	withTrackedRepos(t)
	t.Setenv(StopDiagnosticsEnvVar, "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	primary, linked = t.TempDir(), filepath.Join(t.TempDir(), "linked")
	sessionGuidanceGit(t, primary, "init", "-q", "-b", "main")
	path := filepath.Join(primary, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, path, head)
	sessionGuidanceGit(t, primary, "add", ".")
	sessionGuidanceGit(t, primary, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	sessionGuidanceGit(t, primary, "worktree", "add", "-q", "-b", "feature", linked)
	return primary, linked
}

func hunkServer(t *testing.T, changes changeSet) int {
	t.Helper()
	answer := string(mustJSON(t, changes))
	srv := newScriptedFakeServer(t, func(tool string, _ int) string {
		switch tool {
		case "detect_changes":
			return answer
		case "get_test_targets":
			return stopTests
		}
		return ""
	})
	return srv.port(t)
}

func TestStopSessionHunksLinkedCheckout(t *testing.T) {
	const (
		name   = "docs/notes [1].txt"
		head   = "a\nb\nc\nd\ne\nf\ng\nh\n"
		before = "a\nb\nc\nd\ne\nf\ng\nuser-only\n"
		mid    = "a\nb\nc\nΔΔ\ne\nFF\ng\nuser-only\n"
		after  = "new\na\nc\nΔΔ\ne\nFF\ng\nuser-only\n"
	)
	primary, linked := hunkCheckout(t, name, head)
	path := filepath.Join(linked, name)
	writeFixtureFile(t, path, before)
	sessionGuidanceGit(t, linked, "add", ".")
	writeFixtureFile(t, path, after)
	// The second occurrence is measured after the UTF-8 replacement. A
	// later batch shifts both ranges and leaves a zero-width deletion.
	state := sessionState{WrittenPaths: []string{path}, VerifiedEdits: []verifiedBatchFile{
		{Path: path, BeforeSHA256: hunkDigest(before), AfterSHA256: hunkDigest(mid), TransactionID: "one",
			Edits: []verifiedSplice{{Offset: 6, Removed: 1, Inserted: 4}, {Offset: 13, Removed: 1, Inserted: 2}}},
		{Path: path, BeforeSHA256: hunkDigest(mid), AfterSHA256: hunkDigest(after), TransactionID: "two",
			Edits: []verifiedSplice{{Offset: 0, Inserted: 4}, {Offset: 6, Removed: 2}}},
	}}
	saveSessionState("edits", state)
	changes := changeSet{RepoRoot: linked, ChangedFiles: []string{name, "elsewhere.md"}}
	port := hunkServer(t, changes)
	got := stopHook(t, port, "edits", primary)
	for _, want := range []string{name, "verified session: L1, deletion (old L2), L4, L6", "other/unverified: L8", "elsewhere.md", "No reply is needed"} {
		if !strings.Contains(got, want) {
			t.Errorf("no-symbol Stop missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "user-only") || strings.Contains(got, "ΔΔ") || strings.Contains(got, "TestFoo") {
		t.Errorf("source or unrelated symbol checks in report: %s", got)
	}
	index, err := gitcmd.Run(t.Context(), linked, "show", ":"+name)
	if err != nil || string(index) != before {
		t.Fatalf("index changed: %q, %v", index, err)
	}
	// Exhaust the budget after detection, without a wall-clock race.
	scope := sessionScope{SessionID: "edits", CWD: primary}
	late := buildPostTaskReport(port, scope)
	attr := attributeChanges(scope, &changes)
	end := beginStopDeadline(time.Now().Add(-stopHookBudget))
	late.Hunks = renderSessionHunks(linked, attr)
	end()
	if again := gateStopReport("edits", late); again != "" {
		t.Errorf("hunk timeout repeated an unchanged report: %s", again)
	}
	if again := stopHook(t, port, "edits", primary); again != "" {
		t.Errorf("recovery repeated an unchanged report: %s", again)
	}

	changes.GraphStatus = "pending"
	if got := stopHook(t, hunkServer(t, changes), "edits", primary); !strings.Contains(got, "relations: pending") || !strings.Contains(got, "other/unverified: L8") {
		t.Errorf("graph lag hid Git evidence: %s", got)
	}
	state.VerifiedEdits[1].BeforeSHA256 = hunkDigest("intervening edit")
	saveSessionState("broken", state)
	if got := stopHook(t, port, "broken", primary); !strings.Contains(got, "broken evidence chain") || strings.Contains(got, "verified session:") {
		t.Errorf("broken chain was trusted: %s", got)
	}
	writeFixtureFile(t, path, after+"external change\n")
	if got := stopHook(t, port, "edits", primary); !strings.Contains(got, "stale evidence") || strings.Contains(got, "verified session:") {
		t.Errorf("wrong disk digest was trusted: %s", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := stopHook(t, port, "edits", primary); !strings.Contains(got, "unverified (file deleted)") {
		t.Errorf("missing file was credited as a verified deletion: %s", got)
	}
}

func TestStopSessionHunksMixedLineAndNativePath(t *testing.T) {
	const name, before, after = "shared.go", "user X\n", "user Y\n"
	_, linked := hunkCheckout(t, name, "base X\n")
	path := filepath.Join(linked, name)
	writeFixtureFile(t, path, after)
	changes := changeSet{RepoRoot: linked, ChangedFiles: []string{name, "other.go"}, ChangedSymbols: []changedSymbol{{ID: name + "::Foo"}}}
	port := hunkServer(t, changes)
	state := sessionState{WrittenPaths: []string{path}}
	saveSessionState("native", state)
	if got := stopHook(t, port, "native", linked); !strings.Contains(got, "Your edits this session") || strings.Contains(got, "Batch hunks") {
		t.Errorf("native path attribution changed: %s", got)
	}
	state.VerifiedEdits = []verifiedBatchFile{{Path: path, BeforeSHA256: hunkDigest(before), AfterSHA256: hunkDigest(after),
		TransactionID: "one", Edits: []verifiedSplice{{Offset: 5, Removed: 1, Inserted: 1}}}}
	saveSessionState("batch", state)
	got := stopHook(t, port, "batch", linked)
	files, checks, found := strings.Cut(got, "mixed/unverified): L1")
	if !found || !strings.Contains(files, "other.go") || !strings.Contains(checks, "TestFoo") ||
		strings.Contains(got, "Your edits this session") || strings.Contains(got, "verified session:") {
		t.Errorf("expected a shared hunk between the file list and symbol checks: %s", got)
	}
	changes.ChangedSymbols = nil
	if got := stopHook(t, hunkServer(t, changes), "native", linked); got != "" {
		t.Errorf("native file without symbols should stay quiet: %s", got)
	}
}

func TestStopSessionHunksSymlinkedParent(t *testing.T) {
	const before, after = "before\n", "after\n"
	_, linked := hunkCheckout(t, "file.txt", before)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(linked), alias); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	root := filepath.Join(alias, filepath.Base(linked))
	writeFixtureFile(t, filepath.Join(linked, "file.txt"), after)

	// The committing server and detect_changes both name the checkout via
	// the alias. Resolving only the stored path loses the dirty-file match.
	input, proof, file := batchFixture(t, before, after)
	input.CWD = root
	file["path"] = filepath.Join(root, "file.txt")
	proof["checkout_root"], proof["checkout_id"], proof["checkout_incarnation"] = root, "linked", "one"
	recordFixture(t, input, proof)
	port := hunkServer(t, changeSet{RepoRoot: root, ChangedFiles: []string{"file.txt"}})
	if got := stopHook(t, port, input.SessionID, root); !strings.Contains(got, "verified session: L1") {
		t.Errorf("verified edit disappeared under a symlinked parent: %s", got)
	}
}

func TestStopSessionHunksRejectCheckoutAliases(t *testing.T) {
	withSessionDir(t)
	withTrackedRepos(t)
	root := t.TempDir()
	for _, path := range []string{filepath.Join(t.TempDir(), "shared.go"), filepath.Join(root, "repo", "shared.go")} {
		saveSessionState("other", sessionState{WrittenPaths: []string{path}, VerifiedEdits: []verifiedBatchFile{{Path: path}}})
		changes := changeSet{RepoRoot: root, Repo: "repo", ChangedFiles: []string{"shared.go"}, ChangedSymbols: []changedSymbol{{ID: "repo/shared.go::Foo"}}}
		if got := stopHook(t, hunkServer(t, changes), "other", root); got != "" {
			t.Errorf("%q was credited for a different file: %s", path, got)
		}
	}
}
