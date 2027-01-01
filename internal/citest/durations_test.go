package citest

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The checked-in table must cover every sharded package, so a sharded
// partition never falls back to a split by count.
func TestCheckedInDurationTableCoversShardedGroups(t *testing.T) {
	table, err := loadDurations()
	if err != nil {
		t.Fatal(err)
	}
	p, err := LoadPolicy()
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range p.Partitions {
		group, _, sharded := strings.Cut(spec, ":")
		if !sharded {
			continue
		}
		g, ok := table.Groups[group]
		if !ok || len(g.Tests) < 100 || g.DefaultSeconds <= 0 {
			t.Errorf("sharded group %s lacks measured durations", group)
		}
	}
	for _, bad := range []string{`{"groups":{"indexer":{"default_seconds":0,"tests":{}}}}`, `{"groups":{"indexer":{"default_seconds":1,"tests":{"Test A":1}}}}`, `{"groups":{"indexer":{"default_seconds":1,"tests":{"TestA":-1}}}}`} {
		if _, err := decodeDurations([]byte(bad)); err == nil {
			t.Errorf("invalid table accepted: %s", bad)
		}
	}
}

// The generator reads every test from the batch logs of the test-log
// artifacts and the slowest tests from job logs. It skips reruns, the darwin
// race job, other groups, and the runner's own small fixture jobs, and writes
// each test's median.
func TestGenerateDurationsFromBatchAndJobLogs(t *testing.T) {
	root := t.TempDir()
	write := func(path, text string) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	batch := func(seconds float64, from, to int) string {
		var b strings.Builder
		for i := from; i < to; i++ {
			fmt.Fprintf(&b, "=== RUN   TestCase%03d\n    --- PASS: TestCase%03d/sub (9.00s)\n--- PASS: TestCase%03d (%.2fs)\r\n", i, i, i, seconds)
		}
		return b.String()
	}
	write("run1/a/logs/indexer-0.log", batch(1, 0, 60)+"--- FAIL: TestSlow (10.00s)\n")
	write("run1/a/logs/indexer-1.log", batch(1, 60, 120))
	write("run1/a/logs/indexer-1-rerun-0.log", "--- PASS: TestSlow (99.00s)\n")
	write("run1/a/logs/indexer-race-0.log", "--- PASS: TestWatchOnly (99.00s)\n")
	write("run1/a/logs/mcp-0.log", batch(5, 0, 150))
	write("run1/a/logs/store-0.log", batch(7, 0, 150))
	write("run1/fixture/logs/indexer-0.log", "--- PASS: TestIndexer (0.00s)\n")
	write("run2/b/logs/indexer-3.log", batch(3, 0, 120)+"--- PASS: TestSlow (20.00s)\n")
	write("job.log", "test (ubuntu-24.04, indexer:2/2)\tTest\t2026-12-09T10:47:32.5205714Z      30.0s indexer:2/2 TestSlow\n"+
		"x      70.0s indexer-race:1/1 TestWatchOnly\nx      5.0s mcp:1/1 TestCase000\n")
	out := filepath.Join(root, "durations.json")
	var stderr bytes.Buffer
	if err := GenerateDurations([]string{"-o", out, root}, io.Discard, &stderr); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	table, err := decodeDurations(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := table.Groups["store"]; ok || len(table.Groups) != 2 || table.Groups["mcp"].Tests["TestCase000"] != 5 {
		t.Fatalf("want the sharded groups, indexer and mcp, measured by default: %v", table.Groups)
	}
	g := table.Groups["indexer"]
	if len(g.Tests) != 121 || g.Tests["TestSlow"] != 20 || g.Tests["TestCase000"] != 2 || g.Tests["TestCase119"] != 2 {
		t.Fatalf("wrong medians: %d tests, TestSlow %v, TestCase000 %v", len(g.Tests), g.Tests["TestSlow"], g.Tests["TestCase000"])
	}
	for _, name := range []string{"TestWatchOnly", "TestIndexer"} {
		if _, ok := g.Tests[name]; ok {
			t.Fatalf("%s leaked into the table from a race or fixture job", name)
		}
	}
	if want := 2.15; g.DefaultSeconds != want { // (120*2 + 20) / 121
		t.Fatalf("default %v, want the mean %v", g.DefaultSeconds, want)
	}
	if !strings.Contains(stderr.String(), "indexer: 121 tests") {
		t.Fatalf("missing summary: %s", stderr.String())
	}
	again := filepath.Join(root, "again.json")
	if err := GenerateDurations([]string{"-o", again, "-groups", "indexer,store", root}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(again)
	if err != nil {
		t.Fatal(err)
	}
	table, err = decodeDurations(second)
	if err != nil || table.Groups["store"].Tests["TestCase000"] != 7 || table.Groups["indexer"].DefaultSeconds != g.DefaultSeconds {
		t.Fatalf("explicit groups: %v %+v", err, table.Groups["store"])
	}
	if err := GenerateDurations([]string{"-groups", "nope", root}, io.Discard, io.Discard); err == nil {
		t.Fatal("unknown group accepted")
	}
}
