package mcp

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/graph"
)

// Bound expansion before any path lookups. Each distinct file gets its own
// impact score, but all walks share the request's one analysis deadline.
const maxImpactFiles = 32

func impactFilesSchema() map[string]any {
	return map[string]any{
		"type": "array", "minItems": 1, "maxItems": maxImpactFiles,
		"items":       map[string]any{"type": "string", "minLength": 1},
		"description": "impact only: one relations wait, per-file risk and shared dependents and tests.",
	}
}

// Keep file groupings in the request context. The legacy tool receives only
// its declared ids field, never an extra caller-controlled argument.
type impactFileBatchKey struct{}

func impactFilesFromContext(ctx context.Context) *impactFileBatch {
	batch, _ := ctx.Value(impactFileBatchKey{}).(*impactFileBatch)
	return batch
}

type impactFileBatch struct {
	files         []fileSymbols
	paths         []string
	ids           []string
	label         relationFreshness
	freshness     requestFreshness
	deadline      time.Time
	revision      uint64
	revisionKnown bool
}

func (s *Server) lowerImpactFiles(ctx context.Context, raw any, batch *impactFileBatch, args map[string]any) *mcp.CallToolResult {
	var paths []any
	switch values := raw.(type) {
	case []any:
		paths = values
	case []string:
		for _, path := range values {
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 || len(paths) > maxImpactFiles {
		return NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeInvalidArgument,
			Message:   fmt.Sprintf("target.files must be an array of 1 to %d file paths", maxImpactFiles),
			Data:      map[string]any{"field": "target.files"},
		})
	}
	batch.files = make([]fileSymbols, 0, len(paths))
	batch.paths = make([]string, 0, len(paths))
	batch.ids = nil
	seen := make(map[string]bool, len(paths))
	for i, path := range paths {
		name, err := s.resolveChangeFile(ctx, path)
		if err != nil {
			field := fmt.Sprintf("target.files[%d]", i)
			return NewStructuredErrorResult(StructuredError{
				ErrorCode: ErrCodeInvalidArgument,
				Message:   field + " must name a file inside the selected repository",
				Data:      map[string]any{"field": field},
			})
		}
		if !seen[name] {
			seen[name] = true
			batch.paths = append(batch.paths, name)
		}
	}
	// Use only the selected reader's own batch capability. An overlay or
	// scoped reader without one must still perform its own path lookups.
	batch.revision, batch.revisionKnown = readerSearchMutationRevision(s.unboundReaderFor(ctx))
	reader := s.readerFor(ctx)
	multi, canBatch := contractCoreSelectedReader(reader).(fileNodesBatchReader)
	var byFile map[string][]*graph.Node
	if canBatch {
		byFile = multi.GetFileNodesByPaths(batch.paths)
	}
	for _, path := range batch.paths {
		nodes := byFile[path]
		if !canBatch && reader != nil {
			nodes = reader.GetFileNodes(path)
		}
		file := s.indexedFileSymbols(ctx, path, nodes)
		if file.Partial && len(file.IDs) == 0 {
			file.IDs = []string{file.File}
		}
		batch.files = append(batch.files, file)
		batch.ids = append(batch.ids, file.IDs...)
	}
	args["ids"] = encodeSymbolIDField(batch.ids)
	return nil
}

func (batch *impactFileBatch) changed(reader graph.Reader) bool {
	revision, known := readerSearchMutationRevision(reader)
	return batch.revisionKnown && (!known || revision != batch.revision)
}

// The watched require_fresh gate may already have settled this scope. For
// receipt-backed views and optional waits, settle it here too, before the
// response snapshot. Re-expand after a publication, or on an unversioned
// reader where only a second inventory can establish that the IDs agree.
func (s *Server) settleImpactFiles(ctx context.Context, batch *impactFileBatch) (bool, *mcp.CallToolResult) {
	if label := s.freshnessFor(ctx, "relations", batch.ids, batch.paths); label.state == "" {
		return !batch.revisionKnown || batch.changed(s.unboundReaderFor(ctx)), nil
	}
	label := s.awaitScopedFreshnessMode(ctx, "relations", batch.ids, batch.paths, batch.deadline, !batch.freshness.requireFresh)
	label.waited += batch.label.waited
	batch.label = label
	if batch.freshness.requireFresh && label.state != "" {
		return false, label.requireFreshError()
	}
	return label.state == "", nil
}

// Recheck the selected inventory in one projection. Only a genuinely
// missing node can need the edge-aware check for a removed definition.
func splitImpactFileIDs(ctx context.Context, reader graph.Reader, ids []string) (known, missing []string) {
	kinds, err := graph.GetNodeKindsByIDsContext(ctx, reader, ids)
	// Projection failure is not proof of absence. Retain the canonical
	// inventory and let the bounded walk report any failed reads.
	if ctx.Err() != nil || err != nil {
		return ids, nil
	}
	if len(kinds) == len(ids) {
		return ids, nil
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ids, nil
		}
		if _, ok := kinds[id]; !ok {
			if _, absent := splitUnresolvedImpactIDs(reader, []string{id}); len(absent) > 0 {
				missing = append(missing, id)
				continue
			}
		}
		known = append(known, id)
	}
	return known, missing
}

// Keep the expensive evidence (dependents, tests, contracts) at the top
// level. Rows always describe the full walk, not just the requested page.
type impactFileRow struct {
	File            string             `json:"file"`
	State           string             `json:"file_state"`
	Risk            analysis.RiskLevel `json:"risk"`
	Total           int                `json:"total_affected"`
	Complete        bool               `json:"complete"`
	PossibleNewFile bool               `json:"possible_new_file,omitempty"`
}

func analyzeImpactTarget(ctx context.Context, reader graph.Reader, ids []string, file string, communities *analysis.CommunityResult, processes *analysis.ProcessResult) *analysis.ImpactResult {
	impact := analysis.AnalyzeImpactContext(ctx, reader, ids, communities, processes)
	includeImpactFileTests(ctx, reader, impact, file)
	return impact
}

func includeImpactFileTests(ctx context.Context, reader graph.Reader, impact *analysis.ImpactResult, file string) {
	if strings.HasSuffix(strings.ToLower(file), ".vue") {
		analysis.IncludeFileImporterTestsContext(ctx, reader, impact, file)
	}
}

func (batch *impactFileBatch) analyze(ctx context.Context, reader graph.Reader, unresolved []string, communities *analysis.CommunityResult, processes *analysis.ProcessResult) (*analysis.ImpactResult, []impactFileRow) {
	missing := setOfStrings(unresolved)
	rows := make([]impactFileRow, len(batch.files))
	groups := make([][]string, len(batch.files))
	active := 0
	for i, file := range batch.files {
		row := &rows[i]
		row.File, row.State, row.Risk = file.File, file.State, riskUnknown
		if len(file.IDs) == 0 {
			row.PossibleNewFile = file.State == fileStateAbsent
			if row.State == "" {
				row.State = "unknown"
			}
			continue
		}
		row.State = "indexed"
		ids := file.IDs
		if len(missing) > 0 {
			ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return missing[id] })
		}
		groups[i] = ids
		if len(ids) > 0 {
			active++
		}
	}
	var parts []*analysis.ImpactResult
	if active > 1 {
		parts = analysis.AnalyzeFileImpacts(ctx, reader, groups, communities, processes)
	}
	completed := make([]*analysis.ImpactResult, 0, active)
	for i, ids := range groups {
		if len(ids) == 0 {
			continue
		}
		row, file := &rows[i], batch.files[i]
		var part *analysis.ImpactResult
		if parts == nil {
			if ctx.Err() != nil {
				break
			}
			// Complete all evidence for a file before the next walk can
			// consume the rest of the deadline.
			part = analyzeImpactTarget(ctx, reader, ids, file.File, communities, processes)
		} else {
			part = parts[i]
			includeImpactFileTests(ctx, reader, part, file.File)
		}
		completed = append(completed, part)
		row.Total, row.Risk = part.TotalAffected, part.Risk
		row.Complete = impactComplete(part) && !file.Partial && len(groups[i]) == len(file.IDs)
	}
	merged := analysis.MergeFileImpacts(completed)
	for _, row := range rows {
		if !row.Complete {
			merged.LowerBound = true
			break
		}
	}
	return merged, rows
}

// Apply the one contract validation pass and the shared barrier to the
// individual scores. Unknown coverage must never read as a safe zero.
func (batch *impactFileBatch) apply(result map[string]any, impact *analysis.ImpactResult, rows []impactFileRow, ci *contractImpact, pending bool) {
	breaking := make(map[string]bool)
	if ci != nil && ci.Breaking > 0 {
		for _, entry := range ci.Affected {
			if ci.breakingContracts[entry.ContractID] {
				breaking[entry.TypeID] = true
			}
		}
	}
	var partial []string
	unchecked := 0
	possibleNew := false
	for i, file := range batch.files {
		row := &rows[i]
		if file.Partial {
			partial = append(partial, file.File)
		}
		possibleNew = possibleNew || row.PossibleNewFile
		if (row.Risk == analysis.RiskLow || row.Risk == analysis.RiskMedium) && slices.ContainsFunc(file.IDs, func(id string) bool { return breaking[id] }) {
			row.Risk = analysis.RiskHigh
		}
		if pending {
			row.Complete = false
		}
		if !row.Complete && row.Risk == analysis.RiskLow {
			row.Risk = riskUnknown
		}
		if row.Risk == riskUnknown {
			unchecked++
		}
	}
	result["files"] = rows
	if unchecked > 0 {
		result["complete"], result["lower_bound"] = false, true
		if impact.Risk == analysis.RiskLow {
			impact.Risk = riskUnknown
			impact.RefreshSummary()
			result["risk"] = impact.Risk
		}
		result["summary"] = fmt.Sprintf("%s. Files with unknown impact: %d.", impact.Summary, unchecked)
		if possibleNew {
			result["summary"] = fmt.Sprint(result["summary"]) + " An absent path may be a new file or a typo; check paths and run change.detect after creation."
		}
	}
	if len(partial) > 0 {
		markPartialVerusImpact(result, partial)
	}
}
