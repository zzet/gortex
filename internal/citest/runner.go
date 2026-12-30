package citest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var raceFlags = []string{"-race", "-gcflags=modernc.org/sqlite/lib=-race=false", "-gcflags=modernc.org/libc/...=-race=false"}
var coverFlags = []string{"-cover", "-covermode=atomic"}
var darwinRaceTests = regexp.MustCompile(`Watch|Storm|Realtime|Poller`)

const (
	testBudget               = 45 * time.Minute
	darwinExtendedTestBudget = 55 * time.Minute
)

var ErrTestsFailed = errors.New("CI tests failed")

type Evidence struct{ Title, Output string }
type Report struct {
	Scratch         string
	Failures, Flaky []Evidence
	Durations       map[string]float64
}
type RunOptions struct {
	Root, Partition, Target, SelectionFile string
	Race, Windows                          bool
	Workers                                int
	Env                                    []string
	Output                                 io.Writer
	Budget                                 time.Duration
}
type processResult struct {
	code   int
	output string
}
type job struct {
	ctx             context.Context
	root, scratch   string
	env             []string
	race, windows   bool
	workers         int
	cliPackage      string
	partition       string
	retries         []retryAttempt
	deadline        time.Time
	stdout          io.Writer
	mu, outputMu    sync.Mutex
	durations       map[string]float64
	failures, flaky []Evidence
	coverage        []string
	batchTags       int // batches started, so each batch log gets its own name
	runOverride     func([]string, int, string, string) (processResult, error)
}

func (j *job) printf(format string, args ...any) {
	j.outputMu.Lock()
	defer j.outputMu.Unlock()
	fmt.Fprintf(j.stdout, format, args...)
}
func (j *job) remaining() (time.Duration, error) {
	if err := j.ctx.Err(); err != nil {
		return 0, err
	}
	left := time.Until(j.deadline)
	if left <= 0 {
		return 0, fmt.Errorf("test execution budget exhausted")
	}
	return left, nil
}
func (j *job) fail(title, output string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.failures = append(j.failures, Evidence{title, output})
}
func (j *job) markFlaky(title, output string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.flaky = append(j.flaky, Evidence{title, output})
}
func (j *job) record(label string, results map[string]testResult) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for name, r := range results {
		j.durations[label+" "+name] = r.seconds
	}
}
func (j *job) profile(tag string) string {
	path := filepath.Join(j.scratch, "coverage", tag+".out")
	j.mu.Lock()
	j.coverage = append(j.coverage, path)
	j.mu.Unlock()
	return path
}
func (j *job) workerEnv(slot int) ([]string, error) {
	root := filepath.Join(j.scratch, fmt.Sprintf("w%d", slot))
	home, temp := filepath.Join(root, "h"), filepath.Join(root, "t")
	for _, path := range []string{home, temp} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return nil, err
		}
	}
	values := map[string]string{"HOME": home, "TMPDIR": temp, "TMP": temp, "TEMP": temp}
	if j.windows {
		values["USERPROFILE"] = home
		values["APPDATA"] = filepath.Join(home, "AppData", "Roaming")
		values["LOCALAPPDATA"] = filepath.Join(home, "AppData", "Local")
	} else {
		values["XDG_CONFIG_HOME"] = filepath.Join(home, ".config")
		values["XDG_CACHE_HOME"] = filepath.Join(home, ".cache")
		values["XDG_DATA_HOME"] = filepath.Join(home, ".local", "share")
		values["XDG_STATE_HOME"] = filepath.Join(home, ".local", "state")
	}
	return withEnv(j.env, values), nil
}
func (j *job) run(args []string, slot int, tag, dir string, attempt *retryAttempt) (processResult, error) {
	if j.runOverride != nil {
		if attempt != nil {
			defer attempt.finish(time.Now(), j.deadline)
		}
		return j.runOverride(args, slot, tag, dir)
	}
	path := filepath.Join(j.scratch, "logs", tag+".log")
	log, err := os.Create(path)
	if err != nil {
		return processResult{}, err
	}
	left, budgetErr := j.remaining()
	env, envErr := j.workerEnv(slot)
	if budgetErr != nil || envErr != nil {
		message := fmt.Sprintf("\n%s: %v %v\n", timeoutReport, budgetErr, envErr)
		_, writeErr := io.WriteString(log, message)
		closeErr := log.Close()
		return processResult{-1, message}, errors.Join(writeErr, closeErr)
	}
	ctx, cancel := context.WithTimeout(j.ctx, left+120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	configureProcess(cmd)
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdout = log
	cmd.Stderr = log
	var start time.Time
	if attempt != nil {
		start = time.Now()
	}
	runErr := cmd.Run()
	if attempt != nil && cmd.Process != nil {
		attempt.finish(start, j.deadline)
	}
	code := 0
	if runErr != nil {
		code = -1
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			code = exit.ExitCode()
		}
		if ctx.Err() != nil {
			_, _ = fmt.Fprintf(log, "\n%s: test process outlived or cancelled its job budget: %v\n", timeoutReport, ctx.Err())
		} else {
			_, _ = fmt.Fprintf(log, "\ncommand exit: %v\n", runErr)
		}
	}
	closeErr := log.Close()
	data, readErr := os.ReadFile(path)
	return processResult{code, strings.ToValidUTF8(string(data), "\uFFFD")}, errors.Join(closeErr, readErr)
}
func (j *job) execute(binary, dir string, names []string, slot int, tag string, attempt *retryAttempt) (processResult, map[string]testResult, error) {
	left, err := j.remaining()
	if err != nil {
		out := timeoutReport + ": " + err.Error()
		return processResult{-1, out}, parseResults(out), nil
	}
	args := []string{binary, "-test.run", exactPattern(names), "-test.v", "-test.paniconexit0", fmt.Sprintf("-test.timeout=%.0fs", max(left.Seconds(), 1))}
	if j.race {
		args = append(args, "-test.coverprofile", j.profile(tag))
	}
	r, err := j.run(args, slot, tag, dir, attempt)
	return r, parseResults(r.output), err
}

// retryBatch is a batch that failed without a hard failure. failed names the
// tests that account for the whole failure; it is empty when the failure
// cannot be attributed to named tests, and then the whole batch reruns.
type retryBatch struct {
	names, failed []string
	tag, first    string
}

func completeResults(names []string, results map[string]testResult) bool {
	for _, name := range names {
		if _, ok := results[name]; !ok {
			return false
		}
	}
	return true
}
func anyFailed(results map[string]testResult) bool {
	for _, result := range results {
		if result.status == "FAIL" {
			return true
		}
	}
	return false
}

// clean reports whether a run passed every named test without a hard failure.
func clean(r processResult, names []string, results map[string]testResult) bool {
	return r.code == 0 && completeResults(names, results) && !anyFailed(results) && !hardFailure(r.output)
}

// attributedFailures names the failed tests when they account for the whole
// failure: every test reported a result and at least one of them failed.
func attributedFailures(names []string, results map[string]testResult) []string {
	if !completeResults(names, results) {
		return nil
	}
	failed := []string{}
	for _, name := range names {
		if results[name].status == "FAIL" {
			failed = append(failed, name)
		}
	}
	slices.Sort(failed)
	return failed
}
func (j *job) batchFailure(label, tag string, names []string, results map[string]testResult, r processResult) {
	missing, failed := 0, 0
	for _, name := range names {
		result, ok := results[name]
		if !ok {
			missing++
		} else if result.status == "FAIL" {
			failed++
			j.fail(label+" "+name, testOutput(r.output, name))
		}
	}
	if missing > 0 {
		j.fail(fmt.Sprintf("%s [%s]: %d tests never reported a result", label, tag, missing), r.output)
	} else if failed == 0 {
		j.fail(fmt.Sprintf("%s [%s]: exit %d outside any test or hard failure", label, tag, r.code), r.output)
	}
}
func (j *job) runBatch(label, binary, dir string, names []string, slot int, tag string) (*retryBatch, error) {
	started := time.Now()
	r, results, err := j.execute(binary, dir, names, slot, tag, nil)
	if err != nil {
		return nil, err
	}
	j.record(label, results)
	j.printf("%s [%s] %d tests, exit %d, %.0fs\n", label, tag, len(names), r.code, time.Since(started).Seconds())
	if clean(r, names, results) {
		return nil, nil
	}
	if r.code == 0 || hardFailure(r.output) {
		j.batchFailure(label, tag, names, results, r)
		return nil, nil
	}
	return &retryBatch{names, attributedFailures(names, results), tag, r.output}, nil
}

// maxSoloReruns caps how many failed tests of one batch rerun one by one.
const maxSoloReruns = 5

// rerunBatches retries each failed batch once, serially, after the worker
// pool has drained. When named tests account for the failure, each of them
// reruns alone; a test that passes alone is reported as flaky with the first
// attempt's output. Otherwise the whole batch reruns alone.
func (j *job) rerunBatches(label, pkg, binary, dir string, retries []*retryBatch) error {
	for _, retry := range retries {
		if retry == nil {
			continue
		}
		// Many failures in one batch point at a broken change, not flakes:
		// per-test reruns would only add process startups, so the whole
		// batch reruns once instead.
		if len(retry.failed) > 0 && len(retry.failed) <= maxSoloReruns {
			passed := []string{}
			for i, name := range retry.failed {
				tag := fmt.Sprintf("%s-rerun-%d", retry.tag, i)
				names := []string{name}
				attempt := retryAttempt{scope: "test", pkg: pkg, target: name}
				r, results, err := j.execute(binary, dir, names, 0, tag, &attempt)
				ok := err == nil && clean(r, names, results)
				j.recordRetry(attempt, ok)
				if err != nil {
					return err
				}
				if ok {
					passed = append(passed, name)
				} else {
					j.batchFailure(label, tag, names, results, r)
				}
			}
			if len(passed) > 0 {
				j.markFlaky(label+" "+strings.Join(passed, " "), retry.first)
			}
			continue
		}
		attempt := retryAttempt{scope: "batch", pkg: pkg, target: retry.tag}
		r, results, err := j.execute(binary, dir, retry.names, 0, retry.tag+"-rerun", &attempt)
		ok := err == nil && clean(r, retry.names, results)
		j.recordRetry(attempt, ok)
		if err != nil {
			return err
		}
		if ok {
			failed := []string{}
			for name, result := range parseResults(retry.first) {
				if result.status == "FAIL" {
					failed = append(failed, name)
				}
			}
			slices.Sort(failed)
			title := strings.Join(failed, " ")
			if title == "" {
				title = retry.tag
			}
			j.markFlaky(label+" "+title, retry.first)
		} else {
			j.batchFailure(label, retry.tag, retry.names, results, r)
		}
	}
	return nil
}

// A large package can split its in-package test files into file shards: a
// file for shard k of group g carries
// //go:build !gortex_<g>_sharded || gortex_<g>_shard<k>. A shard build sets
// the first tag and its own shard tag, so it compiles only the untagged test
// files and its own; a build without tags compiles them all.
func shardTags(group string) (sharded, prefix string) {
	return "gortex_" + group + "_sharded", "gortex_" + group + "_shard"
}

// fileShards is what a cheap scan of a package's test files finds.
type fileShards struct {
	count    int             // file shards, 0 when the package has none
	untagged int             // untagged test files compiled into every shard here
	names    map[string]bool // top-level funcs of the untagged test files
}

// readFileShards scans dir's test files for group's shard constraint. The
// shards must be numbered from 1 without gaps.
func readFileShards(dir, group string) (fileShards, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return fileShards{}, err
	}
	shardedTag, shardTagPrefix := shardTags(group)
	layout := fileShards{names: map[string]bool{}}
	found := map[int]bool{}
	sharded := false
	fset := token.NewFileSet()
	for _, path := range paths {
		header, err := parser.ParseFile(fset, path, nil, parser.PackageClauseOnly|parser.ParseComments)
		if err != nil {
			return fileShards{}, err
		}
		tags := []string{}
		for _, comments := range header.Comments {
			for _, c := range comments.List {
				if expr, err := constraint.Parse(c.Text); err == nil && c.Pos() < header.Package {
					tags = append(tags, buildTags(expr)...)
				}
			}
		}
		if slices.Contains(tags, shardedTag) {
			sharded = true
			for _, tag := range tags {
				rest, ok := strings.CutPrefix(tag, shardTagPrefix)
				if k, err := strconv.Atoi(rest); ok && err == nil {
					found[k] = true
				}
			}
			continue
		}
		if match, err := build.Default.MatchFile(dir, filepath.Base(path)); err == nil && match {
			layout.untagged++
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return fileShards{}, err
		}
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				layout.names[fn.Name.Name] = true
			}
		}
	}
	shards := slices.Sorted(maps.Keys(found))
	if sharded && (len(shards) == 0 || shards[0] != 1 || shards[len(shards)-1] != len(shards)) {
		return fileShards{}, fmt.Errorf("%s: test files are split for shards %v, not 1..N", dir, shards)
	}
	layout.count = len(shards)
	return layout, nil
}

// buildTags lists the tags a build constraint names.
func buildTags(expr constraint.Expr) []string {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		return []string{e.Tag}
	case *constraint.NotExpr:
		return buildTags(e.X)
	case *constraint.AndExpr:
		return append(buildTags(e.X), buildTags(e.Y)...)
	case *constraint.OrExpr:
		return append(buildTags(e.X), buildTags(e.Y)...)
	}
	return nil
}

// runPackage builds and runs one partition of a large package. A package
// split into file shards builds each shard from its own files and runs every
// test the binary has, except that shards after the first skip the tests of
// the untagged files, which the first shard runs. A partition whose count is a
// multiple of the file shards builds one file shard and runs its share of that
// shard's tests; a single-shard partition builds and runs every file shard in
// turn. Packages without file shards
// build every test and split the tests by name.
func (j *job) runPackage(group, pkg string, part Partition, dir string, race bool, selectNames *regexp.Regexp) error {
	layout, err := readFileShards(dir, group)
	if err == nil && layout.count > 0 && part.Count > 1 && part.Count%layout.count != 0 {
		err = fmt.Errorf("%s: test files are split into %d shards, which a %d-way partition cannot share evenly", dir, layout.count, part.Count)
	}
	if err != nil {
		j.fail("file shards "+pkg, err.Error())
		return err
	}
	if layout.count == 0 || part.Count > 1 {
		return j.runShard(group, pkg, part, dir, race, selectNames, layout)
	}
	for shard := range layout.count {
		if err := j.runShard(group, pkg, Partition{Group: part.Group, Shard: shard, Count: layout.count}, dir, race, selectNames, layout); err != nil {
			return err
		}
	}
	return nil
}

// aloneTests names, by group, tests that fail when other test processes share
// the runner's CPUs. They run in one last batch with nothing beside it.
var aloneTests = map[string]*regexp.Regexp{"gortex": regexp.MustCompile(`^TestFailedRepoRetry`)}

// runShard builds and runs part's shard: its share of the tests by name, taken
// from its file shard when layout has them. With more jobs than file shards,
// job k builds file shard k modulo their count, and the jobs that build the
// same file shard divide its tests by measured time.
func (j *job) runShard(group, pkg string, part Partition, dir string, race bool, selectNames *regexp.Regexp, layout fileShards) error {
	started := time.Now()
	suffix := ""
	if race && !j.race {
		suffix = "-race"
	}
	ext := ".test"
	if j.windows {
		ext += ".exe"
	}
	sharded := layout.count > 0
	name := group + suffix
	file := 0
	if sharded {
		file = part.Shard % layout.count
		name += fmt.Sprintf("-shard%d", file+1)
	}
	binary := filepath.Join(j.scratch, name+ext)
	args := []string{"go", "test", "-c", "-o", binary}
	if sharded {
		shardedTag, shardTagPrefix := shardTags(group)
		args = append(args, fmt.Sprintf("-tags=%s,%s%d", shardedTag, shardTagPrefix, file+1))
	}
	if race {
		args = append(args, raceFlags...)
	}
	if j.race {
		args = append(args, coverFlags...)
	}
	args = append(args, pkg)
	r, err := j.run(args, 0, name+"-build", j.root, nil)
	if err != nil {
		return err
	}
	if r.code != 0 {
		j.fail("compile "+pkg, r.output)
		return fmt.Errorf("compile %s failed", pkg)
	}
	r, err = j.run([]string{binary, "-test.list", "."}, 0, name+"-census", dir, nil)
	if err != nil {
		return err
	}
	if r.code != 0 {
		j.fail("census "+pkg, r.output)
		return fmt.Errorf("test census failed: %s", pkg)
	}
	names, err := censusNames(r.output)
	if err != nil {
		j.fail("census "+pkg, r.output)
		return err
	}
	if selectNames != nil {
		filtered := []string{}
		for _, name := range names {
			if selectNames.MatchString(name) {
				filtered = append(filtered, name)
			}
		}
		names = filtered
	}
	weights, err := weightsFor(group)
	if err != nil {
		return err
	}
	shard, count, files := part.Shard, part.Count, ""
	if sharded {
		if file > 0 {
			names = slices.DeleteFunc(names, func(test string) bool { return layout.names[test] })
		}
		shard, count = part.Shard/layout.count, part.Count/layout.count
		files = fmt.Sprintf("; file shard %d, %d untagged test files in every shard", file+1, layout.untagged)
	}
	alone := []string{}
	if only := aloneTests[group]; only != nil && count == 1 {
		names = slices.DeleteFunc(names, func(test string) bool {
			if only.MatchString(test) {
				alone = append(alone, test)
				return true
			}
			return false
		})
	}
	batches, err := planBatches(names, shard, count, 8*j.workers, weights)
	if err != nil {
		return err
	}
	beside := len(batches)
	if len(alone) > 0 {
		batches = append(batches, alone)
		files += fmt.Sprintf("; the last batch, %d tests, runs alone", len(alone))
	}
	label := fmt.Sprintf("%s%s:%d/%d", group, suffix, part.Shard+1, part.Count)
	total, measured, unknown := 0, int64(0), 0
	for _, batch := range batches {
		total += len(batch)
		for _, name := range batch {
			measured += weights.of(name)
			if _, ok := weights.ms[name]; !ok {
				unknown++
			}
		}
	}
	planned := ""
	if weights.ms != nil {
		planned = fmt.Sprintf(" (%.0fs by the duration table", float64(measured)/1000)
		if unknown > 0 {
			// A stale table weighs new tests at the default; say how many.
			planned += fmt.Sprintf("; %d tests not in it", unknown)
		}
		planned += ")"
	}
	j.printf("%s: %s runs %d tests%s in %d batches on %d workers (built in %.0fs%s)\n", label, pkg, total, planned, len(batches), j.workers, time.Since(started).Seconds(), files)
	// Batch log names stay unique when one job runs several file shards.
	first := j.batchTags
	j.batchTags += len(batches)
	retries := make([]*retryBatch, len(batches))
	errs := make([]error, len(batches))
	indices := make(chan int)
	run := func(index, slot int) {
		retries[index], errs[index] = j.runBatch(label, binary, dir, batches[index], slot, fmt.Sprintf("%s%s-%d", group, suffix, first+index))
	}
	var workers sync.WaitGroup
	for slot := 0; slot < j.workers; slot++ {
		workers.Add(1)
		go func(slot int) {
			defer workers.Done()
			for index := range indices {
				run(index, slot)
			}
		}(slot)
	}
	for index := range beside {
		indices <- index
	}
	close(indices)
	workers.Wait()
	for index := beside; index < len(batches); index++ {
		run(index, 0)
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	if err := j.rerunBatches(label, pkg, binary, dir, retries); err != nil {
		return err
	}
	j.printf("%s: done in %.0fs\n", label, time.Since(started).Seconds())
	return nil
}
func (j *job) goTest(packages []string, parallel int, tag string, slot int, attempt *retryAttempt) (processResult, testEvents, error) {
	left, err := j.remaining()
	if err != nil {
		return processResult{}, testEvents{}, err
	}
	args := []string{"go", "test", "-json", "-count=1", fmt.Sprintf("-p=%d", parallel), fmt.Sprintf("-timeout=%.0fs", max(left.Seconds(), 1))}
	if j.race {
		args = append(args, raceFlags...)
		args = append(args, coverFlags...)
		args = append(args, "-coverprofile", j.profile(tag))
	}
	r, err := j.run(append(args, packages...), slot, tag, j.root, attempt)
	return r, parseEvents(r.output), err
}
func failedTests(events testEvents, pkg string) []string {
	names := []string{}
	for key, result := range events.tests {
		if key.pkg == pkg && result.status == "fail" {
			names = append(names, key.name)
		}
	}
	slices.Sort(names)
	return names
}
func (j *job) packageFailure(pkg string, events testEvents, text string) {
	failed := failedTests(events, pkg)
	for _, name := range failed {
		out := events.output[testKey{pkg, name}]
		if out == "" {
			out = text
		}
		j.fail("rest "+pkg+" "+name, out)
	}
	if len(failed) == 0 || events.packages[pkg].status != "fail" || hardFailure(text) {
		j.fail("rest "+pkg, text)
	}
}
func unattributedHardEvidence(events testEvents, packages []string) string {
	var out strings.Builder
	if hardFailure(events.unattributed) {
		out.WriteString(events.unattributed)
	}
	for pkg, text := range events.packageOutput {
		if !slices.Contains(packages, pkg) && hardFailure(text) {
			out.WriteString(text)
		}
	}
	return out.String()
}
func eventEvidence(events testEvents, pkg, raw string) string {
	if text := events.packageOutput[pkg]; text != "" {
		return text
	}
	return raw
}

// restBatched are rest packages whose tests run serially for longer than the
// rest of the job takes on its workers: one test process spends most of the
// budget alone. They run after the other rest packages, split into batches
// across the workers like the large packages. Where tstypes has a job of its
// own, the rest job does not list it.
var restBatched = []string{"/internal/semantic/tstypes"}

// cliBenchBatched are the packages of the CLI-and-bench job that take nearly
// all of its time, each in one serial test process. They run in batches across
// the workers too. Every batch is a process of its own, with the home and temp
// directories of its worker, so the CLI's TestMain still guards an ambient home
// that nothing else writes to while it runs.
var cliBenchBatched = []string{"/bench/load", cliPackageSuffix}

// splitBatched separates the packages named in batch from the others, keeping
// the order of each.
func splitBatched(packages, batch []string, module string) (rest, batched []string) {
	for _, pkg := range packages {
		if slices.ContainsFunc(batch, func(suffix string) bool { return pkg == module+suffix }) {
			batched = append(batched, pkg)
		} else {
			rest = append(rest, pkg)
		}
	}
	return rest, batched
}

// runBatched runs each package on its own, split into batches across the workers.
func (j *job) runBatched(ctx context.Context, planner *Planner, packages []string) error {
	for _, pkg := range packages {
		dir, err := planner.exec(ctx, planner.Env, "go", "list", "-f", "{{.Dir}}", pkg)
		if err != nil {
			return err
		}
		name := path.Base(pkg)
		if err := j.runPackage(name, pkg, Partition{Group: name, Count: 1}, dir, j.race, nil); err != nil {
			return err
		}
	}
	return nil
}

func (j *job) runRest(packages []string) error {
	if j.cliPackage == "" || !slices.Contains(packages, j.cliPackage) {
		return j.runRestGroup(packages, 0, "rest")
	}
	others := make([]string, 0, len(packages)-1)
	for _, pkg := range packages {
		if pkg != j.cliPackage {
			others = append(others, pkg)
		}
	}
	// TestMain guards the CLI's ambient home before installing its own
	// process sandbox. Other packages must not share that guarded namespace.
	// Groups are serial: retain the worker ceiling and the existing deadline.
	if len(others) > 0 {
		if err := j.runRestGroup(others, 0, "rest"); err != nil {
			return err
		}
	}
	return j.runRestGroup([]string{j.cliPackage}, 1, "rest-cli")
}

func (j *job) runRestGroup(packages []string, slot int, tag string) error {
	started := time.Now()
	r, events, err := j.goTest(packages, j.workers, tag, slot, nil)
	if err != nil {
		return err
	}
	for key, result := range events.tests {
		j.durations["rest "+key.pkg+" "+key.name] = result.seconds
	}
	type retry struct {
		pkg    string
		failed []string
		first  string
	}
	retries := []retry{}
	globalHard := unattributedHardEvidence(events, packages)
	if globalHard != "" {
		j.fail("rest unattributed hard failure", globalHard)
	}
	for _, pkg := range packages {
		action := events.packages[pkg]
		failed := failedTests(events, pkg)
		j.printf("%-7s %s %.1fs\n", action.status, pkg, action.seconds)
		attributed := events.packageOutput[pkg]
		if (action.status == "pass" || action.status == "skip") && len(failed) == 0 && !hardFailure(attributed) {
			continue
		}
		text := eventEvidence(events, pkg, r.output)
		if action.status == "fail" && !hardFailure(attributed) && (attributed != "" || globalHard == "") {
			retries = append(retries, retry{pkg, failed, text})
		} else {
			j.packageFailure(pkg, events, text)
		}
	}
	if r.code != 0 && len(retries) == 0 && len(j.failures) == 0 {
		j.fail("rest", r.output)
	}
	for i, retry := range retries {
		retryTag := fmt.Sprintf("rerun-%d-%s", i, filepath.Base(retry.pkg))
		if tag != "rest" {
			retryTag = tag + "-" + retryTag
		}
		attempt := retryAttempt{scope: "package", pkg: retry.pkg, target: retryTag}
		r, events, err := j.goTest([]string{retry.pkg}, 1, retryTag, slot, &attempt)
		if err != nil {
			j.recordRetry(attempt, false)
			return err
		}
		text := eventEvidence(events, retry.pkg, r.output)
		unattributed := unattributedHardEvidence(events, []string{retry.pkg})
		if unattributed != "" {
			j.fail("rest unattributed hard failure", unattributed)
		}
		ok := r.code == 0 && events.packages[retry.pkg].status == "pass" && len(failedTests(events, retry.pkg)) == 0 && !hardFailure(events.packageOutput[retry.pkg]) && unattributed == ""
		j.recordRetry(attempt, ok)
		if ok {
			j.markFlaky(strings.TrimSpace("rest "+retry.pkg+" "+strings.Join(retry.failed, " ")), retry.first)
		} else {
			j.packageFailure(retry.pkg, events, text)
		}
	}
	j.printf("%s: done in %.0fs\n", tag, time.Since(started).Seconds())
	return nil
}
func partitionBudget(opts RunOptions, parts []Partition, goos string) time.Duration {
	if opts.Budget != 0 {
		return opts.Budget
	}
	if opts.SelectionFile != "" && opts.Target == "macos-latest" && goos == "darwin" && !opts.Race && !opts.Windows &&
		len(parts) == 1 &&
		(opts.Partition == "mcp" || parts[0].Group == darwinRacePartition || parts[0].Group == "indexer" && parts[0].Count > 1) {
		return darwinExtendedTestBudget
	}
	return testBudget
}

func newJob(ctx context.Context, opts RunOptions, planner *Planner) (*job, error) {
	base := envValue(opts.Env, "RUNNER_TEMP")
	if base == "" {
		base = os.TempDir()
		if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
			base = "/tmp"
		}
	}
	root := filepath.Join(base, "gt")
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	scratch, err := os.MkdirTemp(root, "j")
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"logs", "coverage"} {
		if err := os.MkdirAll(filepath.Join(scratch, name), 0700); err != nil {
			return nil, err
		}
	}
	env := baseEnv(opts.Env)
	out, err := planner.exec(ctx, env, "go", "env", "-json", "GOCACHE", "GOMODCACHE", "GOPATH", "GOENV")
	if err != nil {
		return nil, err
	}
	var cache map[string]string
	if err := json.Unmarshal([]byte(out), &cache); err != nil {
		return nil, err
	}
	env = withEnv(env, cache)
	if opts.Windows {
		env = withEnv(env, map[string]string{"GOTMPDIR": root})
	}
	output := opts.Output
	if output == nil {
		output = os.Stdout
	}
	return &job{ctx: ctx, root: planner.Root, scratch: scratch, env: env, race: opts.Race, windows: opts.Windows, workers: opts.Workers, deadline: time.Now().Add(opts.Budget), stdout: output, durations: map[string]float64{}}, nil
}
func RunPartition(ctx context.Context, opts RunOptions) (report Report, err error) {
	policy, err := LoadPolicy()
	if err != nil {
		return report, err
	}
	parts, err := ParsePartition(opts.Partition, policy)
	if err != nil {
		return report, err
	}
	if opts.Workers < 1 || opts.Windows && opts.Race {
		return report, fmt.Errorf("invalid worker count or Windows race setting")
	}
	if opts.Partition == darwinRacePartition && (runtime.GOOS != "darwin" || opts.Windows) {
		return report, fmt.Errorf("indexer-race requires native macOS")
	}
	splitGOOS := policy.targetGOOS(opts.Target)
	split := opts.SelectionFile != "" && splitGOOS != ""
	if split && (opts.Partition == "rest" || opts.Partition == restCLIBenchPartition) &&
		(runtime.GOOS != splitGOOS || opts.Windows != (splitGOOS == "windows")) {
		return report, fmt.Errorf("selected %s rest job requires native %s", opts.Target, splitGOOS)
	}
	if opts.Partition == restCLIBenchPartition && !split {
		return report, fmt.Errorf("%s requires a selection for a known target", restCLIBenchPartition)
	}
	planner := NewPlanner(opts.Root)
	planner.Env = baseEnv(opts.Env)
	module, err := planner.exec(ctx, planner.Env, "go", "list", "-m")
	if err != nil {
		return report, err
	}
	out, err := planner.exec(ctx, planner.Env, "go", "list", "./...")
	if err != nil {
		return report, err
	}
	packages := strings.Fields(out)
	if len(packages) == 0 || len(newSet(packages)) != len(packages) {
		return report, fmt.Errorf("package census must be nonempty and unique")
	}
	large := map[string]string{}
	all := newSet(packages)
	for group, suffix := range policy.groupsFor(opts.Target) {
		large[group] = module + suffix
		if !all.has(large[group]) {
			return report, fmt.Errorf("missing large package %s", large[group])
		}
	}
	var selected set
	// Under a selection, a full plan that is not deep (a plain push to main)
	// skips the bench harness packages, and the Linux rest job skips the
	// packages the plan job has already tested.
	filter := restFilter{module: module}
	if opts.SelectionFile != "" {
		path := opts.SelectionFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(planner.Root, path)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return report, readErr
		}
		manifest, decodeErr := DecodeManifest(data)
		if decodeErr != nil {
			return report, decodeErr
		}
		names, validateErr := planner.Validate(ctx, manifest, opts.Target, packages)
		if validateErr != nil {
			return report, validateErr
		}
		if !slices.Contains(manifest.Matrix.Include, MatrixRow{opts.Target, opts.Partition}) {
			return report, fmt.Errorf("this job is absent from the validated selection matrix")
		}
		if manifest.Mode == "affected" {
			selected = newSet(names)
		}
		filter.skipBench = manifest.Mode == "full" && !manifest.Deep
		filter.skipPlanJob = policy.targetGOOS(opts.Target) == "linux" && !manifest.Deep
	} else if opts.Target != "" {
		return report, fmt.Errorf("a selection target requires --selection")
	}
	opts.Budget = partitionBudget(opts, parts, runtime.GOOS)
	j, err := newJob(ctx, opts, planner)
	if err != nil {
		return report, err
	}
	j.cliPackage = module + cliPackageSuffix
	j.partition = opts.Partition
	defer func() {
		report = Report{j.scratch, j.failures, j.flaky, j.durations}
		err = errors.Join(err, j.report())
		if j.race {
			_, coverageErr := mergeCoverage(j.coverage, filepath.Join(planner.Root, "coverage.out"))
			err = errors.Join(err, coverageErr)
		}
		j.printf("\nlogs: %s\n", filepath.Join(j.scratch, "logs"))
		if len(j.failures) > 0 {
			err = errors.Join(err, ErrTestsFailed)
		}
		err = errors.Join(err, ctx.Err())
	}()
	j.printf("partition %s: race=%t workers=%d scratch=%s\n", opts.Partition, opts.Race, opts.Workers, j.scratch)
	for _, part := range parts {
		if part.Group == "rest" {
			rest, batched := splitBatched(filter.restPackages(packages, large, selected, split), restBatched, module)
			j.printSkipped(filter, packages, selected, func(pkg string) bool { return !split || !restCLIBenchOwns(module, pkg) })
			if len(rest) > 0 {
				if err := j.runRest(rest); err != nil {
					return report, err
				}
			}
			if err := j.runBatched(ctx, planner, batched); err != nil {
				return report, err
			}
		} else if part.Group == restCLIBenchPartition {
			owned := filter.cliBenchPackages(packages, selected)
			j.printSkipped(filter, packages, selected, func(pkg string) bool { return restCLIBenchOwns(module, pkg) })
			if len(owned) == 0 {
				return report, fmt.Errorf("selected job has none of its CLI or bench packages")
			}
			small, batched := splitBatched(owned, cliBenchBatched, module)
			if len(small) > 0 {
				if err := j.runRest(small); err != nil {
					return report, err
				}
			}
			if err := j.runBatched(ctx, planner, batched); err != nil {
				return report, err
			}
		} else if part.Group == darwinRacePartition {
			// Preserve the all-race override: its normal indexer shards already
			// execute these roots under the race detector.
			if !opts.Race && (selected == nil || selected.has(large["indexer"])) {
				dir, err := planner.exec(ctx, planner.Env, "go", "list", "-f", "{{.Dir}}", large["indexer"])
				if err != nil {
					return report, err
				}
				// One file shard after the other: a race build of all test files
				// together does not fit in a macOS runner's memory.
				if err := j.runPackage("indexer", large["indexer"], Partition{Group: "indexer", Count: 1}, dir, true, darwinRaceTests); err != nil {
					return report, err
				}
			}
		} else if selected == nil || selected.has(large[part.Group]) {
			dir, err := planner.exec(ctx, planner.Env, "go", "list", "-f", "{{.Dir}}", large[part.Group])
			if err != nil {
				return report, err
			}
			if err := j.runPackage(part.Group, large[part.Group], part, dir, opts.Race, nil); err != nil {
				return report, err
			}
		}
	}
	return report, nil
}

// restFilter decides which packages the rest and CLI-and-bench jobs run.
type restFilter struct {
	module      string
	skipBench   bool // a full plan that is not deep: bench harness tests run in deep runs
	skipPlanJob bool // a non-deep Linux run: the plan job already ran these packages; deep runs keep them for race and coverage
}

func (f restFilter) skips(pkg string) bool {
	return f.skipBench && benchHarnessPackage(f.module, pkg) || f.skipPlanJob && planJobPackage(f.module, pkg)
}

// restPackages lists the rest group's packages: every package outside the
// large groups (and outside the CLI-and-bench job where it is split off).
func (f restFilter) restPackages(packages []string, large map[string]string, selected set, split bool) []string {
	rest, grouped := []string{}, newSet(slices.Collect(maps.Values(large)))
	for _, pkg := range packages {
		if split && restCLIBenchOwns(f.module, pkg) || f.skips(pkg) {
			continue
		}
		if !grouped.has(pkg) && (selected == nil || selected.has(pkg)) {
			rest = append(rest, pkg)
		}
	}
	return rest
}

// cliBenchPackages lists the CLI-and-bench job's packages.
func (f restFilter) cliBenchPackages(packages []string, selected set) []string {
	owned := []string{}
	for _, pkg := range packages {
		if restCLIBenchOwns(f.module, pkg) && !f.skips(pkg) && (selected == nil || selected.has(pkg)) {
			owned = append(owned, pkg)
		}
	}
	return owned
}

// printSkipped names the packages a filter leaves out, so a job log shows
// what ran elsewhere.
func (j *job) printSkipped(f restFilter, packages []string, selected set, owns func(string) bool) {
	var skipped []string
	for _, pkg := range packages {
		if owns(pkg) && f.skips(pkg) && (selected == nil || selected.has(pkg)) {
			skipped = append(skipped, pkg)
		}
	}
	if len(skipped) > 0 {
		j.printf("skipped here (bench harness: deep runs only; plan-job packages: tested in the plan job): %s\n", strings.Join(skipped, " "))
	}
}
