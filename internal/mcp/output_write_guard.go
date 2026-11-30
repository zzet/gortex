package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/agents"
)

// guardAgentOutputFile vets one file an output tool (export_graph,
// generate_docs, generate_wiki, generate_skill) is about to write for an
// agent session. Those tools write whole trees under a directory the caller
// names, so the directory check alone is not enough: a symlinked subdirectory
// or a dangling link at the leaf would carry an individual write into Git
// metadata or out of every indexed repository. Each target is therefore
// checked against the Git metadata refusal, the symlink-resolved repository
// confinement, and — for a link that does not resolve yet — the place a write
// through it would land.
//
// It is a no-op for the operator channel (confineCallerPaths), which may write
// wherever the operator names.
func (s *Server) guardAgentOutputFile(ctx context.Context, path string) error {
	if path == "" || !s.confineCallerPaths(ctx) {
		return nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve output path %q: %w", path, err)
	}
	if err := guardGitMetadataMutation(ctx, abs); err != nil {
		return err
	}
	if err := s.guardSymlinkWithinRepo(ctx, abs); err != nil {
		return err
	}
	return s.guardResolvedPathWithinRepo(ctx, abs, resolveLinksLenient(abs))
}

// writeOutputFile writes a tool output file, creating its parent directories.
// The bytes go to a temporary file that is renamed over path, so a symlink
// already sitting at path is replaced rather than written through.
func writeOutputFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	return agents.AtomicWriteFile(path, data, 0o644)
}
