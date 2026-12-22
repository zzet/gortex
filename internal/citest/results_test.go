package citest

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestCensusAndExactPatternsIncludeUnicode(t *testing.T) {
	names, err := censusNames("chatter\nTestΓραφή\nTest世界\nTestA\nTestAB\nExample\nFuzzΣ\n")
	if err != nil {
		t.Fatal(err)
	}
	pattern, err := regexp.Compile(exactPattern(names))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if !pattern.MatchString(name) || pattern.MatchString("prefix"+name) || pattern.MatchString(name+"suffix") {
			t.Fatalf("incorrect exact pattern for %s: %s", name, pattern)
		}
	}
	for _, bad := range []string{"no tests\n", "TestA\nTestA\n", "TestA invalid\n", "TestA/sub\n"} {
		if _, err := censusNames(bad); err == nil {
			t.Errorf("bad census accepted: %q", bad)
		}
	}
}

// checkShardCoverage plans every shard of names and checks that each test
// runs exactly once and that each batch's exact pattern selects only its own
// tests. It returns each shard's summed weight.
func checkShardCoverage(t *testing.T, names []string, count int, w testWeights) []int64 {
	t.Helper()
	var seen []string
	loads := make([]int64, count)
	for shard := 0; shard < count; shard++ {
		batches, err := planBatches(names, shard, count, 8, w)
		if err != nil {
			t.Fatal(err)
		}
		for _, batch := range batches {
			pattern := regexp.MustCompile(exactPattern(batch))
			var matched []string
			for _, name := range names {
				if pattern.MatchString(name) {
					matched = append(matched, name)
				}
			}
			slices.Sort(matched)
			want := append([]string{}, batch...)
			slices.Sort(want)
			if !slices.Equal(matched, want) {
				t.Fatalf("wrong batch pattern %v %v", matched, want)
			}
			seen = append(seen, batch...)
			for _, name := range batch {
				loads[shard] += w.of(name)
			}
		}
	}
	slices.Sort(seen)
	want := slices.Clone(names)
	slices.Sort(want)
	if !slices.Equal(seen, want) {
		t.Fatal("missing or duplicate shard work")
	}
	return loads
}
func TestShardBatchesRunEachTestExactlyOnce(t *testing.T) {
	names := []string{"Example", "FuzzRoundTrip"}
	for _, family := range []string{"Chain", "Fold", "Parity"} {
		for i := 0; i < 40; i++ {
			names = append(names, fmt.Sprintf("Test%s%d", family, i))
		}
	}
	slices.Sort(names)
	uniform := testWeights{fallback: 1000}
	for _, count := range []int{1, 2, 3} {
		minSize, maxSize := len(names), 0
		for shard := 0; shard < count; shard++ {
			batches, err := planBatches(names, shard, count, 8, uniform)
			if err != nil {
				t.Fatal(err)
			}
			size := 0
			for _, batch := range batches {
				size += len(batch)
			}
			minSize = min(minSize, size)
			maxSize = max(maxSize, size)
		}
		checkShardCoverage(t, names, count, uniform)
		if maxSize-minSize > 1 {
			t.Fatal("tests of unknown duration are not dealt evenly")
		}
	}
	// The checked-in table, with tests it knows and tests it does not.
	w, err := weightsFor("indexer")
	if err != nil {
		t.Fatal(err)
	}
	known := slices.Sorted(maps.Keys(w.ms))
	checkShardCoverage(t, append(known[:min(len(known), 500)], names...), 2, w)
	if _, err := planBatches([]string{"TestA"}, 1, 2, 8, uniform); err == nil {
		t.Fatal("empty shard accepted")
	}
}

// Census order puts every slow test on the second shard when tests are dealt
// by count. Split by measured duration, both shards carry the same time, the
// split does not depend on the census order, and no batch is much longer than
// its share unless one test alone is.
func TestShardsSplitSkewedDurationsEvenly(t *testing.T) {
	ms := map[string]int64{"TestZColdIndex": 200_000}
	names := []string{"TestZColdIndex"}
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("TestCase%02d", i)
		names = append(names, name)
		ms[name] = 500
		if i%2 == 1 {
			ms[name] = 40_000 + int64(i)*100
		}
	}
	slices.Sort(names)
	w := testWeights{ms: ms, fallback: 500}
	var total, largest int64
	for _, name := range names {
		total += w.of(name)
		largest = max(largest, w.of(name))
	}
	loads := checkShardCoverage(t, names, 2, w)
	if diff := max(loads[0], loads[1]) - min(loads[0], loads[1]); diff*50 > total {
		t.Fatalf("shards carry %v ms of a %d ms total: more than 2%% apart", loads, total)
	}
	shuffled := slices.Clone(names)
	slices.Reverse(shuffled)
	for shard := 0; shard < 2; shard++ {
		a, err := planBatches(names, shard, 2, 8, w)
		if err != nil {
			t.Fatal(err)
		}
		b, err := planBatches(shuffled, shard, 2, 8, w)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.EqualFunc(a, b, slices.Equal) {
			t.Fatal("the split depends on census order")
		}
		share := loads[shard] / int64(len(a))
		var previous int64 = 1 << 62
		for _, batch := range a {
			var load int64
			for _, name := range batch {
				load += w.of(name)
			}
			if load > max(largest, share*5/4) {
				t.Fatalf("batch of %d ms exceeds its %d ms share", load, share)
			}
			if load > previous {
				t.Fatal("batches are not handed out longest first")
			}
			previous = load
		}
	}
}
func TestResultParsingKeepsTopLevelFailuresAndPanicTail(t *testing.T) {
	output := "=== RUN   TestA\n--- PASS: TestA (1.50s)\n=== RUN   TestB\n=== RUN   TestB/sub\n    --- FAIL: TestB/sub (0.00s)\n--- FAIL: TestB (0.20s)\npanic: boom\ngoroutine 1\n=== RUN   TestC\n--- SKIP: TestC (0.00s)\n"
	r := parseResults(output)
	if len(r) != 3 || r["TestA"].seconds != 1.5 || r["TestB"].status != "FAIL" || r["TestC"].status != "SKIP" {
		t.Fatal(r)
	}
	part := testOutput(output, "TestB")
	if !strings.HasSuffix(part, "goroutine 1") || strings.Contains(part, "TestC") {
		t.Fatal(part)
	}
	if parseResults("--- FAIL: TestA (0s)\n--- PASS: TestA (0s)\n")["TestA"].status != "FAIL" {
		t.Fatal("contradictory failure hidden")
	}
	for _, text := range []string{raceReport, "panic: boom", "fatal error: concurrent map writes", "SIGSEGV: bad", "Exception 0xc0000005 at pc", timeoutReport, "signal arrived during cgo"} {
		if !hardFailure(text) {
			t.Errorf("hard failure missed: %s", text)
		}
	}
}
func TestJSONEventsRetainBuildAndTestFailureEvidence(t *testing.T) {
	out := `non-json build chatter
{"Action":"output","Package":"example.org/p","Test":"TestA","Output":"details\n"}
{"Action":"fail","Package":"example.org/p","Test":"TestA","Elapsed":0.2}
{"Action":"pass","Package":"example.org/p"}
{"Action":"build-output","ImportPath":"example.org/broken","Output":"compile error\n"}
`
	e := parseEvents(out)
	if e.tests[testKey{"example.org/p", "TestA"}].status != "fail" || e.packages["example.org/p"].status != "pass" || e.output[testKey{"example.org/p", "TestA"}] != "details\n" || e.packageOutput["example.org/broken"] != "compile error\n" {
		t.Fatal(e)
	}
}
func TestCoverageSumsAttemptsAndPreservesZeroBlocks(t *testing.T) {
	root := t.TempDir()
	a, b, dest := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "merged")
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(a, "mode: atomic\nf.go:1.1,2.2 1 3\nf.go:3.1,4.2 1 0\n")
	write(b, "mode: atomic\nf.go:1.1,2.2 1 2\n")
	ok, err := mergeCoverage([]string{a, b, filepath.Join(root, "missing")}, dest)
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "mode: atomic\nf.go:1.1,2.2 1 5\nf.go:3.1,4.2 1 0\n" {
		t.Fatal(string(data))
	}
	write(b, "mode: set\nf.go:1.1,2.2 1 2\n")
	if _, err := mergeCoverage([]string{a, b}, dest); err == nil {
		t.Fatal("mixed modes accepted")
	}
	absent := filepath.Join(root, "absent")
	if ok, err := mergeCoverage(nil, absent); ok || err != nil {
		t.Fatal("fabricated coverage")
	}
	if _, err := os.Stat(absent); !os.IsNotExist(err) {
		t.Fatal("coverage created without any profiles")
	}
}
