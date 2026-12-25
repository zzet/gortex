package mcp

import (
	"context"
	"time"
	"weak"

	"go.uber.org/zap"
)

// publishLateFileProjection publishes the file of a committed save whose parse
// outlived the build deadline, as soon as that parse is done. The save does not
// wait for it. Reads by name find the new text then, not only once the worktree
// is rebuilt.
func (s *Server) publishLateFileProjection(ctx context.Context, record *mutationCommitRecord, prepared *preparedFileProjection) {
	if prepared == nil || prepared.late == nil {
		return
	}
	// The request may have ended by then.
	ctx = context.WithoutCancel(ctx)
	registry, started, logger := pendingFileProjections, time.Now(), s.logger
	if logger == nil {
		logger = zap.NewNop()
	}
	logger.Info("mutation: file view not ready for the acknowledgement", zap.String("tool", record.tool), zap.String("path", record.relPath))
	go func() {
		reason := s.settleLateFileProjection(ctx, registry, record, prepared)
		logger.Info("mutation: late file view settled", zap.String("path", record.relPath),
			zap.Duration("after_write", time.Since(started)), zap.Bool("published", reason == ""), zap.String("reason", reason))
		if hook := s.lateFileProjectionHook; hook != nil {
			hook(record, reason)
		}
	}()
}

// settleLateFileProjection returns why the late projection was not published,
// or an empty reason. A refusal leaves the receipt and every live projection
// as they are.
func (s *Server) settleLateFileProjection(ctx context.Context, registry *pendingProjections, record *mutationCommitRecord, prepared *preparedFileProjection) string {
	entry := prepared.late()
	if entry == nil {
		return "not_built"
	}
	record.mu.RLock()
	sequence, published := record.commitSeq, record.graphRecorded && record.graph != mutationGraphPending
	record.mu.RUnlock()
	if published {
		return "graph_published" // the rebuilt worktree answers by itself
	}
	// Captured before the file is read again: a write whose event or
	// projection arrives after the read is then refused below.
	observed := registry.captureReadExpectation(prepared.key)
	before, err := statDiskStamp(entry.absPath)
	if err != nil || before.info == nil || !before.info.Mode().IsRegular() {
		return "readback_unavailable"
	}
	stamp, reason := readBackPreparedBytes(ctx, prepared, entry.absPath, before)
	if reason != "" {
		return reason
	}
	entry = entry.committedCopy(sequence, stamp)
	holdProjectionForAcknowledgement(projectionAcknowledgementFrom(ctx, s), registry, entry)
	if err := registry.publishLate(entry, observed); err != nil {
		return err.Error()
	}
	record.mu.Lock()
	record.fileProjection = weak.Make(entry)
	record.fileReason = projectionSyntaxReason(entry)
	record.readbackExact = true
	record.mu.Unlock()
	return ""
}
