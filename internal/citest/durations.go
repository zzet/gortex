package citest

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"go/token"
	"math"
	"slices"
	"strings"
	"sync"
)

// durations.json holds the measured seconds of each test in the large
// packages, taken from CI batch logs. The runner uses it to split those
// packages into shards and batches of equal time rather than equal count.
// scripts/ci-durations regenerates it; see docs/ci-testing.md.
//
//go:embed durations.json
var durationsJSON []byte

// groupDurations is one large package's measured test times. DefaultSeconds
// weighs a test the table does not know, such as one added since the table
// was generated.
type groupDurations struct {
	DefaultSeconds float64            `json:"default_seconds"`
	Tests          map[string]float64 `json:"tests"`
}
type durationTable struct {
	Comment string                    `json:"comment,omitempty"`
	Groups  map[string]groupDurations `json:"groups"`
}

// unknownGroupWeight weighs every test of a group the table does not cover.
// Equal weights deal tests evenly by count.
const unknownGroupWeight = 1000

// testWeights gives each test a weight in whole milliseconds. Integer weights
// make the split exact arithmetic, so it is the same on every platform.
type testWeights struct {
	ms       map[string]int64
	fallback int64
}

func (w testWeights) of(name string) int64 {
	if v, ok := w.ms[name]; ok {
		return v
	}
	return w.fallback
}

// millis converts seconds to a weight of at least one millisecond.
func millis(seconds float64) int64 {
	return max(1, int64(math.Round(seconds*1000)))
}

func validSeconds(seconds float64) bool {
	return !math.IsNaN(seconds) && !math.IsInf(seconds, 0) && seconds >= 0 && seconds < 1e6
}

func decodeDurations(data []byte) (durationTable, error) {
	var table durationTable
	if err := json.Unmarshal(data, &table); err != nil {
		return table, err
	}
	for group, g := range table.Groups {
		if !validSeconds(g.DefaultSeconds) || g.DefaultSeconds == 0 {
			return table, fmt.Errorf("duration table: group %s needs a positive default_seconds", group)
		}
		for name, seconds := range g.Tests {
			if !token.IsIdentifier(name) || !validSeconds(seconds) {
				return table, fmt.Errorf("duration table: invalid entry %s %s: %v", group, name, seconds)
			}
		}
	}
	return table, nil
}

var loadDurations = sync.OnceValues(func() (durationTable, error) { return decodeDurations(durationsJSON) })

// weightsFor returns the checked-in weights of a large package's tests.
func weightsFor(group string) (testWeights, error) {
	table, err := loadDurations()
	if err != nil {
		return testWeights{}, err
	}
	g, ok := table.Groups[group]
	if !ok {
		return testWeights{fallback: unknownGroupWeight}, nil
	}
	w := testWeights{ms: make(map[string]int64, len(g.Tests)), fallback: millis(g.DefaultSeconds)}
	for name, seconds := range g.Tests {
		w.ms[name] = millis(seconds)
	}
	return w, nil
}

// balance deals names into n bins, longest first, each to the bin with the
// least weight so far, then the fewest tests, then the lowest index. The
// result depends only on the set of names and their weights, never on their
// order, so every shard of a package computes the same split. Each bin is
// sorted by name.
func balance(names []string, n int, w testWeights) ([][]string, []int64) {
	order := slices.Clone(names)
	slices.SortFunc(order, func(a, b string) int {
		if c := cmp.Compare(w.of(b), w.of(a)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	bins := make([][]string, n)
	loads := make([]int64, n)
	for _, name := range order {
		best := 0
		for i := 1; i < n; i++ {
			if loads[i] < loads[best] || loads[i] == loads[best] && len(bins[i]) < len(bins[best]) {
				best = i
			}
		}
		bins[best] = append(bins[best], name)
		loads[best] += w.of(name)
	}
	for _, bin := range bins {
		slices.Sort(bin)
	}
	return bins, loads
}
