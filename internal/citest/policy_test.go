package citest

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Each expensive package needs its own finite job budget. The package and
// compiled-test census must still be covered exactly once on every target.
func TestPolicyMCPAndStoreIndependentBudgets(t *testing.T) {
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	census := []string{"TestFast", "TestRecovery", "TestTail"}
	for _, target := range p.Targets {
		seen := map[string]int{}
		for _, row := range p.FullMatrix().Include {
			if row.OS != target.Runner {
				continue
			}
			parts, err := ParsePartition(row.Partition, p)
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range parts {
				if part.Group != "mcp" && part.Group != "store" {
					continue
				}
				if len(parts) != 1 {
					t.Errorf("%s: %s shares its job budget in %q", row.OS, part.Group, row.Partition)
				}
				batches, err := planBatches(census, part.Shard, part.Count, 24, testWeights{fallback: 1000})
				if err != nil {
					t.Fatal(err)
				}
				for _, batch := range batches {
					for _, name := range batch {
						seen[part.Group+"/"+name]++
					}
				}
			}
		}
		for _, group := range []string{"mcp", "store"} {
			for _, name := range census {
				if got := seen[group+"/"+name]; got != 1 {
					t.Errorf("%s: %s/%s covered %d times", target.Runner, group, name, got)
				}
			}
		}
	}
	for _, groups := range [][]string{{"mcp"}, {"store"}, {"mcp", "store"}} {
		selected := map[string][]string{}
		for _, target := range p.Targets {
			for _, group := range groups {
				selected[target.Runner] = append(selected[target.Runner], "example.org/gortex"+p.Groups[group])
			}
		}
		rows := p.SelectedMatrix("example.org/gortex", selected).Include
		for _, row := range rows {
			parts, err := ParsePartition(row.Partition, p)
			if err != nil || len(parts) != 1 || !slices.Contains(groups, parts[0].Group) {
				t.Errorf("selected %v includes unselected or shared job %q", groups, row.Partition)
			}
		}
		for _, target := range p.Targets {
			for _, group := range groups {
				shards := map[int]int{}
				count := 0
				for _, row := range rows {
					parts, _ := ParsePartition(row.Partition, p)
					if row.OS == target.Runner && parts[0].Group == group {
						shards[parts[0].Shard]++
						count = parts[0].Count
					}
				}
				for shard := range max(count, 1) {
					if shards[shard] != 1 {
						t.Errorf("selected %v: %s/%s shard %d of %d covered %d times", groups, target.Runner, group, shard+1, count, shards[shard])
					}
				}
			}
		}
	}
	// Keep the explicit CLI alias available to existing local callers. It is
	// not a matrix row, so it cannot duplicate either package's scheduled job.
	alias, err := ParsePartition("mcp+store", p)
	if err != nil || !slices.Equal(alias, []Partition{{Group: "mcp", Count: 1}, {Group: "store", Count: 1}}) {
		t.Fatalf("legacy combined alias changed: %v %v", alias, err)
	}
}

func TestPolicySplitRetainsExecutionLimits(t *testing.T) {
	if testBudget != 45*time.Minute {
		t.Fatalf("internal job budget changed: %s", testBudget)
	}
	env := []string{"TEST_RACE=false", "TEST_WINDOWS=false"}
	opts, err := runnerOptions(".", env)
	if err != nil || opts.Workers != runtime.NumCPU() {
		t.Fatalf("default worker count changed: %+v %v", opts, err)
	}
	opts, err = runnerOptions(".", append(env, "TEST_WORKERS=3"))
	if err != nil || opts.Workers != 3 {
		t.Fatalf("explicit worker count changed: %+v %v", opts, err)
	}
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, testJob, found := strings.Cut(string(data), "\n  test:\n")
	if !found {
		t.Fatal("test workflow job missing")
	}
	testJob, _, _ = strings.Cut(testJob, "\n  build-native:")
	if !strings.Contains(testJob, "    timeout-minutes: ${{ matrix.os == 'macos-latest' && (startsWith(matrix.partition, 'indexer:') || matrix.partition == 'indexer-race' || matrix.partition == 'mcp') && 65 || 55 }}\n") {
		t.Fatal("only the native macOS indexer and MCP test rows should have a 65-minute outer budget")
	}
}

func TestPartitionBudgetOnlyExtendsNativeMacOSIndexerAndMCPRows(t *testing.T) {
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range p.FullMatrix().Include {
		parts, err := ParsePartition(row.Partition, p)
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range p.Targets {
			if row.OS != target.Runner {
				continue
			}
			opts := RunOptions{
				SelectionFile: "test-selection.json",
				Partition:     row.Partition,
				Target:        target.Runner,
				Race:          target.GOOS == "linux",
				Windows:       target.GOOS == "windows",
			}
			want := testBudget
			if row.OS == "macos-latest" && slices.Contains([]string{"indexer:1/2", "indexer:2/2", darwinRacePartition, "mcp"}, row.Partition) {
				want = 55 * time.Minute
			}
			if got := partitionBudget(opts, parts, target.GOOS); got != want {
				t.Errorf("%s %s budget = %s, want %s", row.OS, row.Partition, got, want)
			}
		}
	}

	for _, tc := range []struct {
		name string
		goos string
		edit func(*RunOptions)
		want time.Duration
	}{
		{"wrong platform", "linux", func(*RunOptions) {}, testBudget},
		{"standalone run", "darwin", func(opts *RunOptions) { opts.Target, opts.SelectionFile = "", "" }, testBudget},
		{"race override", "darwin", func(opts *RunOptions) { opts.Race = true }, testBudget},
		{"Windows override", "darwin", func(opts *RunOptions) { opts.Windows = true }, testBudget},
		{"combined alias", "darwin", func(opts *RunOptions) { opts.Partition += "+rest" }, testBudget},
		{"unsharded", "darwin", func(opts *RunOptions) { opts.Partition = "indexer" }, testBudget},
		{"explicit budget", "darwin", func(opts *RunOptions) { opts.Budget = time.Minute }, time.Minute},
		{"watcher explicit budget", "darwin", func(opts *RunOptions) {
			opts.Partition, opts.Budget = darwinRacePartition, time.Minute
		}, time.Minute},
		{"MCP explicit budget", "darwin", func(opts *RunOptions) {
			opts.Partition, opts.Budget = "mcp", time.Minute
		}, time.Minute},
		{"MCP alone outside selection", "darwin", func(opts *RunOptions) {
			opts.Partition, opts.Target, opts.SelectionFile = "mcp", "", ""
		}, testBudget},
		{"MCP race override", "darwin", func(opts *RunOptions) {
			opts.Partition, opts.Race = "mcp", true
		}, testBudget},
		{"MCP shard", "darwin", func(opts *RunOptions) { opts.Partition = "mcp:1/2" }, testBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := RunOptions{SelectionFile: "test-selection.json", Partition: "indexer:1/2", Target: "macos-latest"}
			tc.edit(&opts)
			parts, err := ParsePartition(opts.Partition, p)
			if err != nil {
				t.Fatal(err)
			}
			if got := partitionBudget(opts, parts, tc.goos); got != tc.want {
				t.Errorf("budget = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestPolicyFullLayoutAndInvalidShards(t *testing.T) {
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	full := p.FullMatrix().Include
	// Linux and Windows run ten test jobs each, macOS seven.
	if len(full) != 27 {
		t.Fatal(full)
	}
	if err := CheckLayout(full, p); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []string{"indexer:0/2", "indexer:3/2", "rest:1/2", "nope", "indexer-1", "", "mcp+store+mcp", "indexer:01/2"} {
		if _, err := ParsePartition(spec, p); err == nil {
			t.Errorf("invalid partition accepted: %q", spec)
		}
	}
	for name, edit := range map[string]func([]MatrixRow) []MatrixRow{
		"missing shard":   func(rows []MatrixRow) []MatrixRow { return rows[1:] },
		"duplicate shard": func(rows []MatrixRow) []MatrixRow { return append(rows, rows[0]) },
		"mixed counts":    func(rows []MatrixRow) []MatrixRow { rows[1].Partition = "indexer:2/5"; return rows },
		"missing group":   func(rows []MatrixRow) []MatrixRow { return append(rows[:6], rows[7:]...) },
		"group that belongs to rest": func(rows []MatrixRow) []MatrixRow {
			return append(rows, MatrixRow{"macos-latest", "tstypes"})
		},
		"group twice": func(rows []MatrixRow) []MatrixRow { rows[4].Partition = "mcp+store+mcp"; return rows },
	} {
		t.Run(name, func(t *testing.T) {
			rows := append([]MatrixRow{}, full...)
			if err := CheckLayout(edit(rows), p); err == nil {
				t.Fatal("invalid layout accepted")
			}
		})
	}
}

// A group without a job on a runner stays in that runner's rest job, in the
// plan and in the job itself, so its tests run exactly once on every target.
func TestPolicyGroupWithoutAJobRunsInRest(t *testing.T) {
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	const module = "example.org/gortex"
	tstypes := module + p.Groups["tstypes"]
	for runner, want := range map[string]string{"ubuntu-24.04": "tstypes", "windows-latest": "tstypes", "macos-latest": "rest"} {
		rows := p.SelectedMatrix(module, map[string][]string{runner: {tstypes}}).Include
		if !slices.Equal(rows, []MatrixRow{{runner, want}}) {
			t.Errorf("%s: a tstypes change selects %v, want only %s", runner, rows, want)
		}
		large := map[string]string{}
		for group, suffix := range p.groupsFor(runner) {
			large[group] = module + suffix
		}
		rest := (restFilter{module: module}).restPackages([]string{tstypes}, large, nil, true)
		if (len(rest) == 1) != (want == "rest") {
			t.Errorf("%s: rest job runs %v", runner, rest)
		}
	}
	// A run without a target, such as a local one, has no job for it either.
	if own := p.groupsFor(""); own["tstypes"] != "" || len(own) != 3 {
		t.Errorf("groups without a target: %v", own)
	}
}

func TestPolicyRunnerMatchesOnlyListedTargets(t *testing.T) {
	// Given the three CI runners, when matching a native host, then both
	// GOOS and GOARCH must match; sharing only one must not borrow a runner.
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		goos, goarch, runner string
	}{
		{"linux", "amd64", "ubuntu-24.04"},
		{"darwin", "arm64", "macos-latest"},
		{"windows", "amd64", "windows-latest"},
		{"linux", "arm64", ""},
		{"windows", "arm64", ""},
		{"darwin", "amd64", ""},
		{"freebsd", "amd64", ""},
	} {
		t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
			got, ok := policyRunner(p, tc.goos, tc.goarch)
			if got != tc.runner || ok != (tc.runner != "") {
				t.Fatalf("runner = %q, %t; want %q, %t", got, ok, tc.runner, tc.runner != "")
			}
		})
	}
}
