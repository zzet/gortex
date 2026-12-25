package indexer

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// projectionLanguages are the languages whose single-file projection equals a
// full index of the same bytes: node IDs, kinds and line ranges. The golden
// parity test pins the list; a language that drifts leaves it.
var projectionLanguages = map[string]bool{
	"go":         true,
	"typescript": true,
	"vue":        true, // ParseChecked/ParseErrors verdict covers carved <script>/<script setup> blocks only (not <template>/<style>)
	"python":     true,
	"c":          true,
	"java":       true,
	"rust":       true,
}

// projectionBuildDeadline bounds one build, including the wait for a parse
// slot. A projection that cannot be built in time is not worth an edit's ack.
const projectionBuildDeadline = 200 * time.Millisecond

// lateProjectionLimit bounds the extraction of a write that a caller waits
// for past projectionBuildDeadline.
const lateProjectionLimit = 10 * time.Second

// projectionParseAdmission is reserved for projection builds, apart from the
// shared budget bulk indexing fills, so an edit's projection never queues
// behind a cold index. It admits two maximum-size sources at once.
var projectionParseAdmission = newParseAdmissionBudget(2 * maxAdHocExtractSourceBytes)

// Reasons a source is not projected. Callers fall back to the store.
var (
	ErrProjectionLanguage  = errors.New("projection: language not projected")
	ErrProjectionTransform = errors.New("projection: source transform does not preserve coordinates")
	ErrProjectionTooLarge  = errors.New("projection: source over the size limit")
	ErrProjectionNoSlot    = errors.New("projection: no parse slot before the deadline")
	ErrProjectionDeadline  = errors.New("projection: build past the deadline")
	ErrProjectionRefused   = errors.New("projection: extraction refused")
)

// Projection is the graph content one file contributes to the index, built
// from caller-owned bytes without reading the store: the file's nodes and the
// edges they record, stamped as the indexer would stamp them. Edges keep their
// unresolved targets; resolution is cross-file work the projection skips.
type Projection struct {
	GraphPath string
	Language  string
	// ContentHash is computed over the transformed bytes with the same
	// function as FileMetaRow.ContentHash, so the two are equal once the
	// index holds these bytes.
	ContentHash  string
	ContentSize  int
	Nodes        []*graph.Node
	Edges        []*graph.Edge
	ParseErrors  int
	ParseChecked bool // zero errors are trustworthy only with the explicit full-parse proof
	BuildTime    time.Duration
}

// CanProjectPath reports whether path's filename maps to a language eligible
// for single-file source projection without reading file bytes from disk.
func (idx *Indexer) CanProjectPath(path string) bool {
	if idx == nil || idx.registry == nil {
		return false
	}
	lang, ok := idx.registry.DetectLanguage(path)
	return ok && projectionLanguages[lang]
}

// ProjectSource builds the projection of src, the bytes a tool just wrote to
// absPath. It runs the indexer's own transforms, extraction and coverage
// passes, so the nodes equal what a full index stores for the file. Sources
// the indexer would treat differently from a plain parse, and builds that
// cannot finish within projectionBuildDeadline, return one of the
// ErrProjection errors.
func (idx *Indexer) ProjectSource(ctx context.Context, absPath string, src []byte) (*Projection, error) {
	projection, _, err := idx.projectSource(ctx, absPath, src, false, false)
	return projection, err
}

// ProjectWrite is ProjectSource for bytes a tool is about to write to
// absPath. It also hands its extraction to the graph patch that follows the
// write, which then does not parse the same bytes again; the patch parses as
// before when the file holds other bytes by then.
func (idx *Indexer) ProjectWrite(ctx context.Context, absPath string, src []byte) (*Projection, error) {
	projection, _, err := idx.projectSource(ctx, absPath, src, true, false)
	return projection, err
}

// ProjectWriteLate is ProjectWrite for a caller that can still use the
// projection after the deadline. With ErrProjectionDeadline it also returns a
// channel that delivers the projection once it is built and is then closed. It
// is closed without one when the build fails or takes longer than
// lateProjectionLimit. A late extraction is not handed to the graph patch: it
// could push out that of a newer write.
func (idx *Indexer) ProjectWriteLate(ctx context.Context, absPath string, src []byte) (*Projection, <-chan *Projection, error) {
	return idx.projectSource(ctx, absPath, src, true, true)
}

func (idx *Indexer) projectSource(ctx context.Context, absPath string, src []byte, handoff, keepLate bool) (*Projection, <-chan *Projection, error) {
	started := time.Now()
	if idx == nil || idx.registry == nil {
		return nil, nil, fmt.Errorf("indexer source projection is unavailable")
	}
	limit := int64(maxAdHocExtractSourceBytes)
	if idx.config.MaxFileSize > 0 && idx.config.MaxFileSize < limit {
		limit = idx.config.MaxFileSize
	}
	if int64(len(src)) > limit {
		return nil, nil, ErrProjectionTooLarge
	}
	language, ok := idx.effectiveLanguage(absPath, src)
	if !ok || !projectionLanguages[language] {
		return nil, nil, ErrProjectionLanguage
	}
	extractor, ok := idx.registry.GetByLanguage(language)
	if !ok {
		return nil, nil, ErrProjectionLanguage
	}
	if _, err := idx.transforms.prepareCoordinateStable(absPath, src); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrProjectionTransform, err)
	}

	ctx, cancel := context.WithTimeout(ctx, projectionBuildDeadline)
	defer cancel()
	relPath := idx.relKey(absPath)
	// No command transform matches this path, so run only applies the
	// built-in passes the index applies; hashing its output reproduces
	// the stored content hash.
	transformed := idx.transforms.run(relPath, src)
	opts, isolated := idx.extractionOptions.Load(), idx.crashIsolationEnabled()
	rawLease, err := acquireParseAdmission(ctx, int64(len(transformed)), 0, nil, projectionParseAdmission)
	if err != nil {
		return nil, nil, ErrProjectionNoSlot
	}
	// A parse cannot be cancelled, so a build still running at the deadline
	// is left to finish in the background. It keeps its lease until then,
	// which bounds how many abandoned builds can pile up.
	type extraction struct {
		result *parser.ExtractionResult
		err    error
	}
	buildCtx, stopBuild := ctx, func() {}
	if keepLate {
		// The deadline then ends only the wait below. Under the caller's
		// context the finished extraction would be refused.
		buildCtx, stopBuild = context.WithTimeout(context.WithoutCancel(ctx), lateProjectionLimit)
	}
	done := make(chan extraction, 1)
	go func() {
		defer stopBuild()
		defer rawLease.Release()
		result, err := idx.extractSourceWith(
			buildCtx, rawLease, nil,
			absPath, relPath, language, extractor, transformed,
		)
		done <- extraction{result, err}
	}()
	// project turns the extraction into the projection and releases it.
	project := func(result *parser.ExtractionResult, offer bool) *Projection {
		if !extractionDispositionFor(result).omitSecondarySourceScans() {
			idx.applyCoverageDomains(relPath, language, transformed, result)
		}
		if offer {
			// The patch takes the extraction, tree included; the projection
			// continues on a copy.
			result = idx.offerProjectedExtraction(absPath, relPath, language, extractor, opts, isolated, transformed, result)
		}
		defer result.ReleaseTree()
		idx.applyRepoPrefix(result.Nodes, result.Edges)
		parseErrors := 0
		for _, n := range result.Nodes {
			if n != nil && n.Kind == graph.KindFile {
				parseErrors, _ = n.Meta["parse_errors"].(int)
				break
			}
		}
		if result.ParseChecked && result.ParseErrors >= 0 {
			parseErrors = result.ParseErrors
		}
		return &Projection{
			GraphPath:    idx.prefixPath(relPath),
			Language:     language,
			ContentHash:  contentHashForSource(transformed),
			ContentSize:  len(transformed),
			Nodes:        result.Nodes,
			Edges:        result.Edges,
			ParseErrors:  parseErrors,
			ParseChecked: result.ParseChecked && result.ParseErrors >= 0,
			BuildTime:    time.Since(started),
		}
	}
	var built extraction
	select {
	case built = <-done:
	case <-ctx.Done():
		var late chan *Projection
		if keepLate {
			late = make(chan *Projection, 1)
		}
		go func() {
			if late != nil {
				defer close(late)
			}
			switch finished := <-done; {
			case finished.result == nil:
			case late == nil:
				finished.result.ReleaseTree()
			default:
				late <- project(finished.result, false)
			}
		}()
		return nil, late, ErrProjectionDeadline
	}
	switch {
	case built.err != nil && ctx.Err() != nil:
		return nil, nil, ErrProjectionDeadline
	case built.err != nil:
		return nil, nil, fmt.Errorf("%w: %v", ErrProjectionRefused, built.err)
	}
	projection := project(built.result, handoff)
	if projection.BuildTime > projectionBuildDeadline {
		if !keepLate {
			return nil, nil, ErrProjectionDeadline
		}
		late := make(chan *Projection, 1)
		late <- projection
		close(late)
		return nil, late, ErrProjectionDeadline
	}
	return projection, nil, nil
}

// DiffProjectedNodes lists how a projection's nodes differ from the nodes the
// store holds for the same file, compared by ID, kind and line range. It is
// empty when they agree.
func DiffProjectedNodes(projected, stored []*graph.Node) []string {
	type span struct {
		kind       graph.NodeKind
		start, end int
	}
	want := make(map[string]span, len(stored))
	for _, n := range stored {
		if n != nil {
			want[n.ID] = span{n.Kind, n.StartLine, n.EndLine}
		}
	}
	var diffs []string
	seen := make(map[string]bool, len(projected))
	for _, n := range projected {
		// The store keeps one node per ID, and so does a layer.
		if n == nil || seen[n.ID] {
			continue
		}
		seen[n.ID] = true
		got := span{n.Kind, n.StartLine, n.EndLine}
		have, ok := want[n.ID]
		switch {
		case !ok:
			diffs = append(diffs, fmt.Sprintf("only projected: %s %s %d-%d", n.ID, n.Kind, n.StartLine, n.EndLine))
		case have != got:
			diffs = append(diffs, fmt.Sprintf("differs: %s projected %s %d-%d, stored %s %d-%d",
				n.ID, got.kind, got.start, got.end, have.kind, have.start, have.end))
		}
		delete(want, n.ID)
	}
	for id, s := range want {
		diffs = append(diffs, fmt.Sprintf("only stored: %s %s %d-%d", id, s.kind, s.start, s.end))
	}
	sort.Strings(diffs)
	return diffs
}
