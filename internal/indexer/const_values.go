package indexer

import (
	"errors"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// persistConstValues writes a file's extracted constant literal values to
// the backend's constant_values sidecar (when it implements
// graph.ConstantValueWriter — the on-disk backend and the in-memory
// store both do). The resolver reads these to dereference a
// const-identifier Temporal dispatch name to its literal value across
// files.
//
// ExtractionResult.ConstValues carries pre-repo-prefix node ids / file
// paths (they are stamped at extraction time, before applyRepoPrefix
// rewrites the node ids). This helper replicates that same prefix
// transform so the persisted node_id matches the final graph node id the
// resolver looks up by, independent of when applyRepoPrefix ran. The
// rows replace the file's prior ones, also when the file has no literal
// constant left.
func (idx *Indexer) persistConstValues(graphPath string, result *parser.ExtractionResult) {
	rows, _ := idx.prepareConstValues(result)
	idx.persistConstantValueRows(idx.graph, []string{graphPath}, rows)
}

func (idx *Indexer) prepareConstValues(result *parser.ExtractionResult) ([]graph.ConstantValueRow, []string) {
	if result == nil || len(result.ConstValues) == 0 {
		return nil, nil
	}
	prefix := ""
	if idx.repoPrefix != "" {
		prefix = idx.repoPrefix + "/"
	}
	rows := make([]graph.ConstantValueRow, 0, len(result.ConstValues))
	fileSet := make(map[string]struct{}, len(result.ConstValues))
	for _, cv := range result.ConstValues {
		rows = append(rows, graph.ConstantValueRow{
			NodeID:   prefix + cv.NodeID,
			FilePath: prefix + cv.FilePath,
			Value:    cv.Value,
		})
		fileSet[prefix+cv.FilePath] = struct{}{}
	}
	files := make([]string, 0, len(fileSet))
	for filePath := range fileSet {
		files = append(files, filePath)
	}
	return rows, files
}

// persistConstantValueRows makes rows everything that is stored for files. A
// failure leaves the prior rows in place and is logged, except on a delta
// writer without a side store: it keeps no constant values at all.
func (idx *Indexer) persistConstantValueRows(target graph.Store, files []string, rows []graph.ConstantValueRow) {
	cw, ok := target.(graph.ConstantValueWriter)
	if !ok || len(files) == 0 {
		return
	}
	if err := cw.ReplaceConstantValuesByFiles(idx.repoPrefix, files, rows); err != nil && !errors.Is(err, graph.ErrConstantProjectionUnsupported) {
		idx.logger.Warn("indexer: persist constant values failed; keeping the prior rows",
			zap.String("repo", idx.repoPrefix), zap.Int("files", len(files)), zap.Error(err))
	}
}
