package languages

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/modules"
	"github.com/zzet/gortex/internal/parser"
)

// extractCargoLock turns a Cargo.lock into one KindModule node per
// resolved [[package]] entry, owned by this lockfile alone
// (`<lock>::package:<name>@<version>`, source-fingerprinted on
// collision — never a shared module:: identity, so two workspaces
// locking the same version cannot evict each other). Each entry
// references the entries its own lock record names. The generic
// TOML walk cannot serve here: it de-duplicates table and key names
// file-wide, collapsing every [[package]] into one.
func extractCargoLock(filePath string, src []byte) (*parser.ExtractionResult, error) {
	result := &parser.ExtractionResult{}
	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: countLines(src),
		Language: "toml",
	}
	result.Nodes = append(result.Nodes, fileNode)

	packages := modules.ParseCargoLock(src)
	entryIDs := modules.CargoLockEntryIDs(filePath, packages)
	for i, p := range packages {
		meta := map[string]any{
			"ecosystem": "cargo",
			"path":      p.Name,
			"version":   p.Version,
		}
		if p.Source != "" {
			meta["source_fingerprint"] = modules.CargoSourceFingerprint(p.Source)
		}
		line := p.Line
		if line < 1 {
			line = 1
		}
		endLine := p.EndLine
		if endLine < line {
			endLine = line
		}
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: entryIDs[i], Kind: graph.KindModule, Name: p.Name + "@" + p.Version,
			FilePath: filePath, StartLine: line, EndLine: endLine,
			Language: "toml", Meta: meta,
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: entryIDs[i], Kind: graph.EdgeDefines,
			FilePath: filePath, Line: line,
		})
	}

	ix := modules.NewCargoLockIndex(packages)
	for i, p := range packages {
		for _, dep := range p.Dependencies {
			targets := ix.Lookup(dep.Name, dep.Version, dep.Source)
			if len(targets) != 1 {
				// Ambiguous or dangling in the lock itself: never
				// guess from the name alone.
				continue
			}
			to := entryIDs[targets[0]]
			if to == entryIDs[i] {
				continue
			}
			result.Edges = append(result.Edges, &graph.Edge{
				From:            entryIDs[i],
				To:              to,
				Kind:            graph.EdgeReferences,
				FilePath:        filePath,
				Line:            maxInt(p.Line, 1),
				Origin:          graph.OriginASTResolved,
				Confidence:      1,
				ConfidenceLabel: "EXTRACTED",
			})
		}
	}
	return result, nil
}

func countLines(src []byte) int {
	if len(src) == 0 {
		return 1
	}
	return strings.Count(string(src), "\n") + 1
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
