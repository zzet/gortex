package citest

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// minJobTests is the fewest results a job directory must report for one
// group before its batch logs count. Smaller sets are the runner's own test
// fixtures, which the CI test-log artifacts also carry.
const minJobTests = 100

var batchLogName = regexp.MustCompile(`^([a-z_]+)-\d+\.log$`)
var slowestLine = regexp.MustCompile(`\s(\d+(?:\.\d+)?)s ([a-z_]+):\d+/\d+ ((?:Test|Example|Fuzz)\S*)\s*$`)

const durationsComment = "Measured seconds per test (median of CI observations), used to split the large packages into shards and batches of equal time. Regenerate with scripts/ci-durations; see docs/ci-testing.md."

// durationSamples collects observed seconds per group and test.
type durationSamples map[string]map[string][]float64

func (s durationSamples) add(group, name string, seconds float64) {
	if s[group] == nil {
		s[group] = map[string][]float64{}
	}
	s[group][name] = append(s[group][name], seconds)
}

// collectDurations reads CI logs under paths. Batch logs (<group>-<n>.log,
// as kept in the test-log artifacts) give every test of a batch; any other
// file is read as a job log, whose "Slowest tests" table gives the slowest
// tests of each job.
func collectDurations(paths []string, groups map[string]bool) (durationSamples, int, error) {
	samples := durationSamples{}
	type jobGroup struct{ dir, group string }
	jobs := map[jobGroup]map[string][]float64{}
	files := 0
	read := func(path string) error {
		files++
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if m := batchLogName.FindStringSubmatch(filepath.Base(path)); m != nil && groups[m[1]] {
			key := jobGroup{filepath.Dir(path), m[1]}
			if jobs[key] == nil {
				jobs[key] = map[string][]float64{}
			}
			for name, result := range parseResults(strings.ReplaceAll(string(data), "\r\n", "\n")) {
				jobs[key][name] = append(jobs[key][name], result.seconds)
			}
			return nil
		}
		scanner := bufio.NewScanner(strings.NewReader(string(data)))
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			m := slowestLine.FindStringSubmatch(scanner.Text())
			if m == nil || !groups[m[2]] {
				continue
			}
			var seconds float64
			if _, err := fmt.Sscanf(m[1], "%g", &seconds); err == nil && validSeconds(seconds) {
				samples.add(m[2], m[3], seconds)
			}
		}
		return scanner.Err()
	}
	for _, root := range paths {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			return read(path)
		})
		if err != nil {
			return nil, 0, err
		}
	}
	for key, tests := range jobs {
		if len(tests) < minJobTests {
			continue
		}
		for name, values := range tests {
			for _, seconds := range values {
				samples.add(key.group, name, seconds)
			}
		}
	}
	return samples, files, nil
}

func median(values []float64) float64 {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func roundSeconds(seconds float64) float64 { return math.Round(seconds*100) / 100 }

// buildDurationTable takes each test's median and gives each group a default
// of its mean, the expected time of a test the table does not know.
func buildDurationTable(samples durationSamples) durationTable {
	table := durationTable{Comment: durationsComment, Groups: map[string]groupDurations{}}
	for group, tests := range samples {
		g := groupDurations{Tests: map[string]float64{}}
		// Sum in name order: float addition is not associative, and map order
		// would let the default differ between identical regenerations.
		total := 0.0
		for _, name := range slices.Sorted(maps.Keys(tests)) {
			seconds := roundSeconds(median(tests[name]))
			g.Tests[name] = seconds
			total += seconds
		}
		g.DefaultSeconds = max(0.01, roundSeconds(total/float64(len(tests))))
		table.Groups[group] = g
	}
	return table
}

// countSplit is the split the runner used before the duration table: tests
// dealt round-robin in census order.
func countSplit(names []string, count int, w testWeights) []int64 {
	loads := make([]int64, count)
	for i, name := range names {
		loads[i%count] += w.of(name)
	}
	return loads
}

// GenerateDurations implements scripts/ci-durations: it reads CI logs and
// writes the duration table.
func GenerateDurations(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("ci-durations", flag.ContinueOnError)
	flags.SetOutput(stderr)
	output := flags.String("o", "", "write the table here instead of standard output")
	only := flags.String("groups", "", "comma-separated large packages to measure (default: the sharded ones)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return fmt.Errorf("usage: ci-durations [-o internal/citest/durations.json] [-groups indexer,mcp] <log file or directory> [...]")
	}
	policy, err := LoadPolicy()
	if err != nil {
		return err
	}
	groups := map[string]bool{}
	if *only == "" {
		for _, spec := range policy.Partitions {
			if group, _, sharded := strings.Cut(spec, ":"); sharded {
				groups[group] = true
			}
		}
	}
	for _, group := range strings.Split(*only, ",") {
		if group == "" {
			continue
		}
		if policy.Groups[group] == "" {
			return fmt.Errorf("unknown large package group %q", group)
		}
		groups[group] = true
	}
	samples, files, err := collectDurations(flags.Args(), groups)
	if err != nil {
		return err
	}
	if len(samples) == 0 {
		return fmt.Errorf("no test durations found in %d files", files)
	}
	table := buildDurationTable(samples)
	data, err := json.MarshalIndent(table, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if _, err := decodeDurations(data); err != nil {
		return err
	}
	for _, group := range slices.Sorted(maps.Keys(table.Groups)) {
		g := table.Groups[group]
		w := testWeights{ms: map[string]int64{}, fallback: millis(g.DefaultSeconds)}
		names := make([]string, 0, len(g.Tests))
		for name, seconds := range g.Tests {
			w.ms[name] = millis(seconds)
			names = append(names, name)
		}
		slices.Sort(names)
		_, byTime := balance(names, 2, w)
		byCount := countSplit(names, 2, w)
		fmt.Fprintf(stderr, "%s: %d tests, default %.2fs; two shards by count %.0fs/%.0fs, by time %.0fs/%.0fs\n",
			group, len(names), g.DefaultSeconds, float64(byCount[0])/1000, float64(byCount[1])/1000, float64(byTime[0])/1000, float64(byTime[1])/1000)
	}
	if *output == "" {
		_, err = stdout.Write(data)
		return err
	}
	return os.WriteFile(*output, data, 0o644)
}
