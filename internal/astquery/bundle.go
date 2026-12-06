package astquery

import (
	"context"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// BundleOptions configures a file-first bundled detector scan. All selected
// detectors share a single file confinement, bounded disk read, and per-grammar
// tree-sitter parse per target while preserving independent per-detector
// limits, ordering, error attribution, and test-exclusion semantics.
//
// Unlike Options, BundleOptions intentionally omits a per-match Filter callback;
// callers needing pre-limit match filtering or redaction (e.g. search_ast) use Run.
type BundleOptions struct {
	// Detectors is the ordered list of detector names to run. Each entry
	// produces a corresponding DetectorResult at the same index in the
	// returned slice.
	Detectors []string

	// Targets is the indexed file set to scan.
	Targets []Target

	// SymbolLookup optionally resolves the enclosing symbol at (graphPath, line).
	SymbolLookup SymbolLookup

	// Resolver maps language names to tree-sitter grammars.
	// Nil defaults to DefaultLanguageResolver.
	Resolver LanguageResolver

	// Limit caps retained matches per detector. <= 0 defaults to 50.
	Limit int

	// MaxMatchText caps match and capture text length in bytes (UTF-8 rune safe).
	// <= 0 defaults to 200.
	MaxMatchText int

	// ExcludeTests skips test files (per IsTestPath) for every detector when
	// true. Individual detectors with Detector.ExcludeTests == true always
	// skip test files even when this field is false.
	ExcludeTests bool

	// Concurrency caps the target worker pool and per-detector error cap.
	// <= 0 defaults to runtime.GOMAXPROCS(0).
	Concurrency int
}

// DetectorResult holds the outcome for a single detector slot in RunBundle.
type DetectorResult struct {
	Detector string
	Result   Result
	Err      error
}

const bundleBatchSize = 64

type bundleQueryRun struct {
	detIdx   int
	detector *Detector
	query    *parser.PreparedQuery
}

type bundleTask struct {
	target Target
	tsLang *sitter.Language
	runs   []bundleQueryRun
}

type bundlePlan struct {
	tasks   []bundleTask
	queries []*parser.PreparedQuery
}

func (bp *bundlePlan) close() {
	for _, q := range bp.queries {
		q.Close()
	}
	bp.queries = nil
}

// RunBundle executes all named detectors in opts.Detectors over opts.Targets
// using a file-first schedule: each target with at least one executable rule
// is confined, read, and parsed at most once per grammar. Results are returned
// in the exact input order of opts.Detectors.
func RunBundle(ctx context.Context, opts BundleOptions) ([]DetectorResult, error) {
	if len(opts.Detectors) == 0 {
		return nil, nil
	}
	if opts.Resolver == nil {
		opts.Resolver = DefaultLanguageResolver
	}
	if opts.Limit <= 0 {
		opts.Limit = defaultLimit
	}
	if opts.MaxMatchText <= 0 {
		opts.MaxMatchText = defaultMaxMatchText
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = runtime.GOMAXPROCS(0)
	}

	bp, out := buildBundlePlan(opts)
	defer bp.close()

	hasWalked := false
	for di := range out {
		if out[di].Err == nil && out[di].Result.FilesWalked > 0 {
			hasWalked = true
			break
		}
	}

	// Check cancellation before checking len(bp.tasks) == 0 so a pre-canceled
	// run whose targets had FilesWalked > 0 (e.g. unresolved grammars where
	// Resolver(lang) == nil) still reports ctx.Err(), matching Run.
	if ctxErr := ctx.Err(); ctxErr != nil {
		if !hasWalked {
			return out, nil
		}
		for di := range out {
			if out[di].Err == nil && out[di].Result.FilesWalked > 0 {
				out[di].Err = ctxErr
			}
		}
		return out, ctxErr
	}
	if len(bp.tasks) == 0 {
		return out, nil
	}

	accs := make([]detectorAccumulator, len(opts.Detectors))
	for di := range accs {
		accs[di].limit = opts.Limit
		accs[di].errCap = opts.Concurrency
	}

	var nextTask atomic.Int64
	workers := min(opts.Concurrency, len(bp.tasks))

	runWorker := func() {
		var batch []Match
		for {
			if ctx.Err() != nil {
				return
			}
			idx := int(nextTask.Add(1) - 1)
			if idx >= len(bp.tasks) {
				return
			}
			runBundleTask(ctx, &bp.tasks[idx], opts, accs, &batch)
		}
	}

	if workers == 1 {
		runWorker()
	} else {
		var wg sync.WaitGroup
		joined := false
		// Registered after `defer bp.close()`, so LIFO ensures all workers
		// join before C-side PreparedQuery handles are closed even on panic.
		defer func() {
			if !joined {
				wg.Wait()
			}
		}()
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runWorker()
			}()
		}
		wg.Wait()
		joined = true
	}

	for di := range out {
		if out[di].Err != nil {
			continue
		}
		out[di].Result = accs[di].finish(out[di].Result.FilesWalked)
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		for di := range out {
			if out[di].Err == nil && out[di].Result.FilesWalked > 0 {
				out[di].Err = ctxErr
			}
		}
		return out, ctxErr
	}
	return out, nil
}

func buildBundlePlan(opts BundleOptions) (*bundlePlan, []DetectorResult) {
	bp := &bundlePlan{}
	out := make([]DetectorResult, len(opts.Detectors))

	type langCount struct {
		prod int
		test int
	}
	isTest := make([]bool, len(opts.Targets))
	langCounts := make(map[string]langCount)
	for ti, t := range opts.Targets {
		c := langCounts[t.Language]
		if IsTestPath(t.AbsPath) {
			isTest[ti] = true
			c.test++
		} else {
			c.prod++
		}
		langCounts[t.Language] = c
	}

	resolvedLangs := make(map[string]*sitter.Language, len(langCounts))
	resolveLang := func(lang string) *sitter.Language {
		if tsLang, ok := resolvedLangs[lang]; ok {
			return tsLang
		}
		tsLang := opts.Resolver(lang)
		resolvedLangs[lang] = tsLang
		return tsLang
	}

	type langRuns struct {
		prod []bundleQueryRun
		test []bundleQueryRun
	}
	runsByLang := make(map[string]*langRuns, len(langCounts))

	type compiledLang struct {
		lang string
		q    *parser.PreparedQuery
	}

	for di, name := range opts.Detectors {
		out[di].Detector = name
		if name == "" {
			out[di].Err = errNoQuery
			continue
		}
		d, ok := lookupDetector(name)
		if !ok {
			out[di].Err = fmt.Errorf("astquery: unknown detector %q (call ListDetectors to enumerate)", name)
			continue
		}

		excludeTests := opts.ExcludeTests || d.ExcludeTests
		eligibleTotal := 0
		var compiled []compiledLang
		var compileErr error

		for lang, pat := range d.Languages {
			c, hasTargets := langCounts[lang]
			if !hasTargets {
				continue
			}
			n := c.prod
			if !excludeTests {
				n += c.test
			}
			if n == 0 {
				continue
			}
			eligibleTotal += n

			tsLang := resolveLang(lang)
			if tsLang == nil {
				continue
			}
			q, err := parser.NewPreparedQuery(pat, tsLang)
			if err != nil {
				for _, cl := range compiled {
					cl.q.Close()
				}
				compileErr = fmt.Errorf("astquery: detector %q has invalid pattern for language %q: %w", d.Name, lang, err)
				break
			}
			compiled = append(compiled, compiledLang{lang: lang, q: q})
		}

		if compileErr != nil {
			out[di].Err = compileErr
			out[di].Result = Result{}
			continue
		}

		out[di].Result.FilesWalked = eligibleTotal
		for _, cl := range compiled {
			bp.queries = append(bp.queries, cl.q)
			lr := runsByLang[cl.lang]
			if lr == nil {
				lr = &langRuns{}
				runsByLang[cl.lang] = lr
			}
			run := bundleQueryRun{
				detIdx:   di,
				detector: d,
				query:    cl.q,
			}
			lr.prod = append(lr.prod, run)
			if !excludeTests {
				lr.test = append(lr.test, run)
			}
		}
	}

	if len(runsByLang) > 0 {
		bp.tasks = make([]bundleTask, 0, len(opts.Targets))
		for ti, t := range opts.Targets {
			lr := runsByLang[t.Language]
			if lr == nil {
				continue
			}
			runs := lr.prod
			if isTest[ti] {
				runs = lr.test
			}
			if len(runs) == 0 {
				continue
			}
			bp.tasks = append(bp.tasks, bundleTask{
				target: t,
				tsLang: resolvedLangs[t.Language],
				runs:   runs,
			})
		}
	}

	return bp, out
}

func runBundleTask(
	ctx context.Context,
	task *bundleTask,
	opts BundleOptions,
	accs []detectorAccumulator,
	batch *[]Match,
) {
	t := task.target
	reportErr := func(err error) {
		msg := fmt.Sprintf("%s: %v", t.GraphPath, err)
		for _, run := range task.runs {
			accs[run.detIdx].addError(t.GraphPath, msg)
		}
	}

	src, err := readTargetSource(ctx, t)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		reportErr(err)
		return
	}
	if ctx.Err() != nil {
		return
	}
	tree, err := parser.ParseFile(src, task.tsLang)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		reportErr(err)
		return
	}
	defer tree.Close()

	root := tree.RootNode()
	if root.HasError() {
		for _, run := range task.runs {
			accs[run.detIdx].addParseError(t.GraphPath)
		}
	}
	for _, run := range task.runs {
		if ctx.Err() != nil {
			return
		}
		acc := &accs[run.detIdx]
		var dropped int
		root.WithScratch(func() {
			dropped = matchPrepared(
				run.query,
				run.detector,
				root,
				src,
				t,
				opts.MaxMatchText,
				opts.SymbolLookup,
				&acc.cutoff,
				func(m Match) {
					if cap(*batch) == 0 {
						*batch = make([]Match, 0, bundleBatchSize)
					}
					*batch = append(*batch, m)
					if len(*batch) == bundleBatchSize {
						acc.addBatch(*batch, 0)
						clear(*batch)
						*batch = (*batch)[:0]
					}
				},
			)
		})
		if len(*batch) > 0 {
			acc.addBatch(*batch, dropped)
			clear(*batch)
			*batch = (*batch)[:0]
		} else if dropped > 0 {
			acc.addDropped(dropped)
		}
	}
}

// detectorAccumulator retains the smallest `limit` matches by (File, Line)
// using a lazy append fast path that transitions to a max-heap on overflow
// and publishes a lock-free monotonic cutoff for fast-dropping worse hits.
type detectorAccumulator struct {
	mu          sync.Mutex
	limit       int
	total       int
	matches     []Match
	heapified   bool
	cutoff      atomic.Pointer[matchCutoff]
	errors      []string
	errCap      int
	errorPaths  []string
	parseErrors []string
	_           [64]byte // prevent false sharing between adjacent accumulators
}

func matchLess(a, b Match) bool {
	return matchKeyLess(a.File, a.Line, b.File, b.Line)
}

func (a *detectorAccumulator) siftDown(i int) {
	n := len(a.matches)
	for {
		left := 2*i + 1
		if left >= n {
			return
		}
		largest := left
		if right := left + 1; right < n && matchLess(a.matches[largest], a.matches[right]) {
			largest = right
		}
		if !matchLess(a.matches[i], a.matches[largest]) {
			return
		}
		a.matches[i], a.matches[largest] = a.matches[largest], a.matches[i]
		i = largest
	}
}

func (a *detectorAccumulator) heapify() {
	for i := len(a.matches)/2 - 1; i >= 0; i-- {
		a.siftDown(i)
	}
	a.heapified = true
}

func (a *detectorAccumulator) addBatch(batch []Match, dropped int) {
	a.mu.Lock()
	a.total += dropped
	cutoffDirty := false
	for idx, m := range batch {
		a.total++
		if len(a.matches) < a.limit {
			if len(a.matches) == cap(a.matches) {
				remaining := len(batch) - idx
				newCap := min(max(cap(a.matches)*2, len(a.matches)+remaining, 8), a.limit)
				grown := make([]Match, len(a.matches), newCap)
				copy(grown, a.matches)
				a.matches = grown
			}
			a.matches = append(a.matches, m)
			continue
		}
		if !a.heapified {
			a.heapify()
			cutoffDirty = true
		}
		if matchKeyLess(m.File, m.Line, a.matches[0].File, a.matches[0].Line) {
			a.matches[0] = m
			a.siftDown(0)
			cutoffDirty = true
		}
	}
	if cutoffDirty {
		a.cutoff.Store(&matchCutoff{
			file: a.matches[0].File,
			line: a.matches[0].Line,
		})
	}
	a.mu.Unlock()
}

func (a *detectorAccumulator) addDropped(dropped int) {
	if dropped <= 0 {
		return
	}
	a.mu.Lock()
	a.total += dropped
	a.mu.Unlock()
}

func (a *detectorAccumulator) addError(path, msg string) {
	a.mu.Lock()
	if len(a.errors) < a.errCap {
		a.errors = append(a.errors, msg)
	}
	a.errorPaths = append(a.errorPaths, path)
	a.mu.Unlock()
}

func (a *detectorAccumulator) addParseError(path string) {
	a.mu.Lock()
	a.parseErrors = append(a.parseErrors, path)
	a.mu.Unlock()
}

func (a *detectorAccumulator) finish(filesWalked int) Result {
	if len(a.matches) > 0 {
		sort.Slice(a.matches, func(i, j int) bool {
			return matchLess(a.matches[i], a.matches[j])
		})
	}
	return Result{
		Matches:     a.matches,
		Total:       a.total,
		Truncated:   a.total > a.limit,
		FilesWalked: filesWalked,
		Errors:      a.errors,
		ErrorPaths:  sortDedupStrings(a.errorPaths),
		ParseErrors: sortDedupStrings(a.parseErrors),
	}
}
