package citest

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func prebuildFixture(t *testing.T, f *fixture, partition string, peer peerFetcher) (PrebuildResult, string) {
	t.Helper()
	var out bytes.Buffer
	result, err := prebuild(t.Context(), PrebuildOptions{
		Root: f.root, Partition: partition, Target: "fixture-target", Dir: filepath.Join(t.TempDir(), "prebuilt"),
		Windows: runtime.GOOS == "windows", Env: fixtureEnv(), Output: &out,
	}, peer, 10*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	return result, out.String()
}

func runShard(t *testing.T, f *fixture, partition, prebuilt string, race bool) (Report, string) {
	t.Helper()
	var out bytes.Buffer
	report, err := RunPartition(t.Context(), RunOptions{Root: f.root, Partition: partition, Race: race, Windows: runtime.GOOS == "windows", Workers: 2, Env: fixtureEnv(), Output: &out, PrebuiltDir: prebuilt})
	if err != nil {
		t.Fatalf("%s: %v\n%s", partition, err, &out)
	}
	return report, out.String()
}

func compiled(t *testing.T, report Report) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(report.Scratch, "logs", "indexer-build.log"))
	return err == nil
}

// One shard's prebuild compiles the indexer test binary; both shards run it
// without compiling, and together still run every census test once.
func TestPrebuildCompilesOnceAndBothShardsRunTheSharedBinary(t *testing.T) {
	f := newFixture(t)
	result, out := prebuildFixture(t, f, "indexer:1/2", nil)
	if result.Source != "built" || result.Artifact != "test-binary-indexer-fixture-target" || result.Dir == "" {
		t.Fatalf("prebuild did not build the shard binary: %+v\n%s", result, out)
	}
	entries, err := os.ReadDir(result.Dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("the shared directory must hold just the binary and its recipe: %v %v", entries, err)
	}
	seen := map[string]int{}
	for _, partition := range []string{"indexer:1/2", "indexer:2/2"} {
		report, out := runShard(t, f, partition, result.Dir, false)
		if compiled(t, report) || !strings.Contains(out, "shared test binary") {
			t.Fatalf("%s compiled its own binary:\n%s", partition, out)
		}
		for name := range report.Durations {
			fields := strings.Fields(name)
			seen[fields[len(fields)-1]]++
		}
	}
	for _, name := range []string{"TestIndexer", "TestOtherIndexer", "TestWatchFixture"} {
		if seen[name] != 1 {
			t.Fatalf("%s ran %d times across the shards: %v", name, seen[name], seen)
		}
	}
}

// A shared binary that is missing, built for another recipe or damaged in
// transit is never run: the shard compiles its own.
func TestRunnerCompilesWhenTheSharedBinaryDoesNotMatch(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		name string
		race bool
		edit func(t *testing.T, dir string)
	}{
		{name: "missing", edit: func(t *testing.T, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "other commit", edit: func(t *testing.T, dir string) {
			editMeta(t, dir, func(m *binaryMeta) { m.Recipe.Commit = strings.Repeat("0", 40) })
		}},
		{name: "other runner image", edit: func(t *testing.T, dir string) {
			editMeta(t, dir, func(m *binaryMeta) { m.Recipe.Env["ImageVersion"] = "older-image" })
		}},
		{name: "damaged binary", edit: func(t *testing.T, dir string) {
			name := filepath.Join(dir, testBinaryName("indexer", "", runtime.GOOS == "windows"))
			file, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = file.Write([]byte{0})
			if err := errors.Join(err, file.Close()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "other race mode", race: runtime.GOOS != "windows", edit: func(*testing.T, string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "other race mode" && !tc.race {
				t.Skip("Windows runs no race mode")
			}
			result, _ := prebuildFixture(t, f, "indexer:1/2", nil)
			tc.edit(t, result.Dir)
			report, out := runShard(t, f, "indexer:1/2", result.Dir, tc.race)
			if !compiled(t, report) || strings.Contains(out, "using the shared test binary") {
				t.Fatalf("a mismatched shared binary ran:\n%s", out)
			}
			if !strings.Contains(out, "compiling instead") {
				t.Fatalf("the shard does not say why it compiled:\n%s", out)
			}
		})
	}
}

func editMeta(t *testing.T, dir string, edit func(*binaryMeta)) {
	t.Helper()
	path := filepath.Join(dir, testBinaryName("indexer", "", runtime.GOOS == "windows")+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var meta binaryMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	edit(&meta)
	if data, err = json.Marshal(meta); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

// copyPeer shares a directory another prebuild produced, once ready says so.
type copyPeer struct {
	dir   string
	ready func(call int) bool
	calls atomic.Int32
}

func (p *copyPeer) fetch(_ context.Context, artifact, dst string) (bool, error) {
	call := int(p.calls.Add(1))
	if !p.ready(call) {
		return false, nil
	}
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(p.dir, entry.Name()))
		if err != nil {
			return false, err
		}
		if err := os.WriteFile(filepath.Join(dst, entry.Name()), data, 0600); err != nil {
			return false, err
		}
	}
	return true, nil
}

// A shard that starts after the other has shared its binary adopts it
// without compiling.
func TestPrebuildAdoptsABinaryTheOtherShardAlreadyShared(t *testing.T) {
	f := newFixture(t)
	first, _ := prebuildFixture(t, f, "indexer:1/2", nil)
	peer := &copyPeer{dir: first.Dir, ready: func(int) bool { return true }}
	var out bytes.Buffer
	compiles := 0
	result, err := prebuild(t.Context(), PrebuildOptions{
		Root: f.root, Partition: "indexer:2/2", Target: "fixture-target", Dir: filepath.Join(t.TempDir(), "prebuilt"),
		Windows: runtime.GOOS == "windows", Env: fixtureEnv(), Output: &out,
	}, peer, 10*time.Millisecond, func(context.Context, []string) (string, error) { compiles++; return "", nil })
	if err != nil || result.Source != "peer" || compiles != 0 {
		t.Fatalf("a shared binary was not adopted at once: %+v compiles=%d %v\n%s", result, compiles, err, &out)
	}
	report, shard := runShard(t, f, "indexer:2/2", result.Dir, false)
	if compiled(t, report) || !strings.Contains(shard, "using the shared test binary") {
		t.Fatalf("the adopted binary did not run:\n%s", shard)
	}
}

// While a shard compiles, it keeps polling; when the other shard shares
// first, the shard stops its own compile and adopts that binary.
func TestPrebuildStopsItsCompileWhenTheOtherShardSharesFirst(t *testing.T) {
	f := newFixture(t)
	first, _ := prebuildFixture(t, f, "indexer:1/2", nil)
	peer := &copyPeer{dir: first.Dir, ready: func(call int) bool { return call >= 3 }}
	stopped := make(chan struct{})
	var out bytes.Buffer
	result, err := prebuild(t.Context(), PrebuildOptions{
		Root: f.root, Partition: "indexer:2/2", Target: "fixture-target", Dir: filepath.Join(t.TempDir(), "prebuilt"),
		Windows: runtime.GOOS == "windows", Env: fixtureEnv(), Output: &out,
	}, peer, 10*time.Millisecond, func(ctx context.Context, _ []string) (string, error) {
		<-ctx.Done()
		close(stopped)
		return "", ctx.Err()
	})
	if err != nil || result.Source != "peer" {
		t.Fatalf("the shared binary was not adopted: %+v %v\n%s", result, err, &out)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("the shard's own compile kept running after it adopted the shared binary")
	}
}

// A shared binary for another recipe is refused once; the shard stops
// polling and finishes its own compile.
func TestPrebuildRefusesASharedBinaryForAnotherRecipe(t *testing.T) {
	f := newFixture(t)
	first, _ := prebuildFixture(t, f, "indexer:1/2", nil)
	editMeta(t, first.Dir, func(m *binaryMeta) { m.Recipe.Flags = append(m.Recipe.Flags, "-race") })
	peer := &copyPeer{dir: first.Dir, ready: func(int) bool { return true }}
	result, out := prebuildFixture(t, f, "indexer:2/2", peer)
	if result.Source != "built" || peer.calls.Load() != 1 || !strings.Contains(out, "does not match") {
		t.Fatalf("a binary for another recipe was adopted or polled again: %+v calls=%d\n%s", result, peer.calls.Load(), out)
	}
}

// Only a sharded large group shares a binary; other rows prepare nothing.
func TestPrebuildCLIWritesStepOutputs(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		partition string
		want      []string
	}{
		{"indexer:1/2", []string{"upload=true", "artifact=test-binary-indexer-fixture-target", "source=built"}},
		{"mcp", []string{"dir=\n", "upload=false"}},
	} {
		t.Run(tc.partition, func(t *testing.T) {
			outputs := filepath.Join(t.TempDir(), "outputs")
			dir := filepath.Join(t.TempDir(), "prebuilt")
			env := withEnv(fixtureEnv(), map[string]string{"GITHUB_OUTPUT": outputs, "TEST_RACE": "false", "GITHUB_TOKEN": ""})
			var out bytes.Buffer
			if err := RunTests(t.Context(), f.root, []string{"--partition", tc.partition, "--target", "fixture-target", "--prebuild", dir}, env, &out, &out); err != nil {
				t.Fatalf("%v\n%s", err, &out)
			}
			data, err := os.ReadFile(outputs)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(string(data), want) {
					t.Fatalf("step outputs miss %q:\n%s", want, data)
				}
			}
			if tc.partition == "indexer:1/2" && !strings.Contains(string(data), "dir="+dir+"\n") {
				t.Fatalf("step outputs miss the binary directory:\n%s", data)
			}
		})
	}
}

// A prebuild that cannot compile leaves no binary and does not fail the
// step: the test step compiles and reports the failure with its evidence.
func TestPrebuildCLICompileFailureLeavesTheTestStepToCompile(t *testing.T) {
	f := newFixture(t)
	f.write("internal/indexer/broken_test.go", "package indexer\nfunc broken() { undefined() }\n")
	outputs := filepath.Join(t.TempDir(), "outputs")
	env := withEnv(fixtureEnv(), map[string]string{"GITHUB_OUTPUT": outputs, "TEST_RACE": "false", "GITHUB_TOKEN": ""})
	var out bytes.Buffer
	if err := RunTests(t.Context(), f.root, []string{"--partition", "indexer:1/2", "--target", "fixture-target", "--prebuild", filepath.Join(t.TempDir(), "p")}, env, &out, &out); err != nil {
		t.Fatalf("a failed compile failed the prebuild step: %v\n%s", err, &out)
	}
	data, err := os.ReadFile(outputs)
	if err != nil || !strings.Contains(string(data), "dir=\n") || !strings.Contains(string(data), "upload=false") || !strings.Contains(out.String(), "undefined") {
		t.Fatalf("a failed compile left a binary or hid its output: %v\n%s\n%s", err, data, &out)
	}
	if err := RunTests(t.Context(), f.root, []string{"--partition", "indexer:1/2", "--prebuild", "p"}, withEnv(env, map[string]string{"TEST_TARGET": ""}), &out, &out); err == nil {
		t.Fatal("a prebuild without a target was accepted")
	}
}

// The time the prebuild step spent comes out of the test step's budget, as
// it did when the compile ran inside the test step.
func TestPartitionBudgetDeductsThePrebuildStep(t *testing.T) {
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	parts, err := ParsePartition("indexer:1/2", p)
	if err != nil {
		t.Fatal(err)
	}
	opts := RunOptions{SelectionFile: "test-selection.json", Partition: "indexer:1/2", Target: "macos-latest", PrebuildSpent: 10 * time.Minute}
	if got := partitionBudget(opts, parts, "darwin"); got != 45*time.Minute {
		t.Fatalf("budget = %s, want 45m", got)
	}
	opts.PrebuildSpent = 2 * time.Hour
	if got := partitionBudget(opts, parts, "darwin"); got != 0 {
		t.Fatalf("an overspent budget = %s, want 0", got)
	}
	runner, err := runnerOptions(".", []string{"TEST_RACE=false", "TEST_WINDOWS=false", "TEST_PREBUILT=/tmp/p", "TEST_PREBUILD_SECONDS=61.5"})
	if err != nil || runner.PrebuiltDir != "/tmp/p" || runner.PrebuildSpent != 61500*time.Millisecond {
		t.Fatalf("prebuild settings not read: %+v %v", runner, err)
	}
	if _, err := runnerOptions(".", []string{"TEST_RACE=false", "TEST_PREBUILD_SECONDS=soon"}); err == nil {
		t.Fatal("a malformed prebuild duration was accepted")
	}
}

func artifactZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The GitHub peer lists this run's artifacts by name and downloads the newest
// live one, sending the token only to the API.
func TestGitHubPeerDownloadsTheNamedArtifact(t *testing.T) {
	var archive []byte
	listStatus := http.StatusOK
	artifacts := `[]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/actions/runs/7/artifacts":
			if r.Header.Get("Authorization") != "Bearer secret" || r.URL.Query().Get("name") != "test-binary-indexer-x" {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			w.WriteHeader(listStatus)
			_, _ = w.Write([]byte(`{"artifacts":` + strings.ReplaceAll(artifacts, "API", "http://"+r.Host) + `}`))
		case "/zip/2":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	env := []string{"GITHUB_API_URL=" + server.URL, "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_TOKEN=secret"}
	peer := githubPeerFromEnv(env)
	if peer == nil || githubPeerFromEnv(env[:3]) != nil {
		t.Fatal("the peer needs every GitHub setting and only those")
	}
	dir := t.TempDir()
	if ok, err := peer.fetch(t.Context(), "test-binary-indexer-x", dir); ok || err != nil {
		t.Fatalf("no artifact yet must not be an error: %v %v", ok, err)
	}
	artifacts = `[{"id":1,"name":"test-binary-indexer-x","expired":true,"archive_download_url":"API/zip/1"},{"id":2,"name":"test-binary-indexer-x","expired":false,"archive_download_url":"API/zip/2"}]`
	archive = artifactZip(t, map[string]string{"indexer.test": "binary", "indexer.test.json": "{}"})
	if ok, err := peer.fetch(t.Context(), "test-binary-indexer-x", dir); !ok || err != nil {
		t.Fatalf("the live artifact was not downloaded: %v %v", ok, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "indexer.test")); err != nil || string(data) != "binary" {
		t.Fatalf("artifact not extracted: %q %v", data, err)
	}
	archive = artifactZip(t, map[string]string{"../escape": "x"})
	if ok, err := peer.fetch(t.Context(), "test-binary-indexer-x", t.TempDir()); ok || err == nil {
		t.Fatal("an artifact entry outside the directory was extracted")
	}
	listStatus = http.StatusForbidden
	if _, err := peer.fetch(t.Context(), "test-binary-indexer-x", t.TempDir()); !errors.Is(err, errPeerUnavailable) {
		t.Fatalf("a forbidden listing must stop polling: %v", err)
	}
}
