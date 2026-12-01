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
//
// For an agent session the target is checked again here, at the write: an
// output tool vets its paths before rendering, and a parent directory swapped
// for a link in between would otherwise carry the write into Git metadata or
// out of every indexed repository. The check runs on the symlink-resolved
// parent plus the leaf before any directory is created, and the directories
// and bytes go to that resolved path.
func (s *Server) writeOutputFile(ctx context.Context, path string, data []byte) error {
	if s.outputPreWriteHook != nil {
		s.outputPreWriteHook(path)
	}
	target, err := s.agentOutputTarget(ctx, path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	return agents.AtomicWriteFile(target, data, 0o644)
}

// agentOutputTarget returns where an output write to path must go: path
// itself for the operator channel, and for an agent session the
// symlink-resolved parent plus the leaf, after guardAgentOutputFile accepts
// it.
func (s *Server) agentOutputTarget(ctx context.Context, path string) (string, error) {
	if !s.confineCallerPaths(ctx) {
		return path, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve output path %q: %w", path, err)
	}
	target := filepath.Join(resolveNearestExistingAncestor(filepath.Dir(abs)), filepath.Base(abs))
	if err := s.guardAgentOutputFile(ctx, target); err != nil {
		return "", err
	}
	return target, nil
}
