package mcp

import (
	"context"
	"path/filepath"
	"weak"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/pathkey"
)

// Only the bounded registry strongly owns accepted file graphs. A physical
// receipt retains a weak link and scalars, so rejected/retired projections
// cannot escape the registry's global memory allowance through the ledger.
func (s *Server) publishCommittedFileProjection(ctx context.Context, record *mutationCommitRecord, prepared *preparedFileProjection) {
	if prepared == nil {
		return
	}
	reason := prepared.refusal
	entry := prepared.entry
	exact := false
	if entry != nil {
		reason = "readback_unavailable"
		if pathkey.MutationKey(entry.absPath) == prepared.key {
			before, err := statDiskStamp(entry.absPath)
			if entry.tombstone {
				// Absence is exact readback of this held-path unlink, not proof
				// that any background generation has published the deletion.
				if err == nil && before.info == nil && pathkey.MutationKey(entry.absPath) == prepared.key {
					exact = true
					reason = publishPhysicalProjection(record, entry, before, projectionAcknowledgementFrom(ctx, s))
				}
			} else if err == nil && before.info != nil && before.info.Mode().IsRegular() {
				var stamp diskStamp
				if stamp, reason = readBackPreparedBytes(ctx, prepared, entry.absPath, before); reason == "" {
					exact = true
					reason = publishPhysicalProjection(record, entry, stamp, projectionAcknowledgementFrom(ctx, s))
				}
			}
		} else {
			reason = "source_identity_changed"
		}
	}
	record.mu.Lock()
	record.fileReason = reason
	record.readbackExact = exact
	record.mu.Unlock()
}

// readBackPreparedBytes reads the regular file behind before again. An empty
// reason proves that it still holds the prepared bytes, at the returned stamp.
func readBackPreparedBytes(ctx context.Context, prepared *preparedFileProjection, absPath string, before diskStamp) (diskStamp, string) {
	files, err := source.NewFilesystemSource(filepath.Dir(absPath))
	if err != nil {
		return diskStamp{}, "readback_unavailable"
	}
	raw, _, readErr := files.ReadRegularFile(ctx, filepath.Base(absPath), 1<<20)
	files.Close()
	after, statErr := statDiskStamp(absPath)
	if readErr != nil {
		return diskStamp{}, "readback_unavailable"
	}
	if statErr != nil || !before.matches(after) || blake3.Sum256(raw) != prepared.rawHash || pathkey.MutationKey(absPath) != prepared.key {
		return diskStamp{}, "readback_changed"
	}
	return after, ""
}

func (record *mutationCommitRecord) attachFileProjection(response map[string]any) {
	record.mu.RLock()
	sequence, committed := record.commitSeq, record.disk == mutationDiskCommitted
	contentSHA256 := record.contentSHA256
	entry, reason, exact := record.fileProjection.Value(), record.fileReason, record.readbackExact
	record.mu.RUnlock()
	if !committed {
		return
	}
	response["commit_seq"] = sequence
	if contentSHA256 != "" {
		response["content_sha256"] = contentSHA256
	}
	// The original write receipt is historical; a newer registry entry must
	// never be revived or advertised as this receipt's live file projection.
	guard, diagnostic := acknowledgementProjectionLiveness(entry)
	if guard == projectionOwnerLive {
		response["file_view"] = fileViewForEntry(entry)
		response["readback_exact"] = exact
	} else {
		if reason == "" {
			reason = "projection_not_live"
		}
		response["file_view"] = mutationFileView{State: "unavailable", Reason: reason, Historical: exact, DeltaState: "unavailable", DeltaReason: "projection_not_live", SyntaxHealth: fileViewSyntaxHealth{State: "unknown"}}
		response["readback_exact"] = false
	}
	if diagnostic != nil {
		if _, observed := response["file_liveness_failure"]; !observed {
			response["file_liveness_failure"] = *diagnostic
		}
	}
	attachMutationFileTier(response, response["readback_exact"] == true)
	response["graph_status_hint"] = mutationFileGraphHint(response, response["readback_exact"] == true)
	if reason != "" {
		response["file_reason"] = reason
	}
}

// Receipt formatting cannot consume invalidation or perform a hash read.
// Suspect bytes belong to the bounded read-through/lookup revalidation path.
// Check the immutable pointer on both sides of metadata I/O so an old receipt
// cannot claim a concurrently replaced entry, even with identical bytes.
func liveProjectionForAcknowledgement(entry *projectionEntry) bool {
	return projectionLivenessFailure(entry) == projectionOwnerLive
}

// Preserve the original check order and single stat. The returned enum records
// the actual first failed predicate; it is not a later ownership resample.
func projectionLivenessFailure(entry *projectionEntry) projectionLivenessGuard {
	return observeProjectionLiveness(entry, nil)
}

func observeProjectionLiveness(entry *projectionEntry, diagnostic *acknowledgementProjectionFailure) projectionLivenessGuard {
	if entry == nil {
		return projectionOwnerMissing
	}
	suspect := entry.suspect.Load()
	diagnostic.observeSuspect("before", suspect)
	if suspect {
		return projectionOwnerSuspectBefore
	}
	owner := pendingFileProjections.snap.Load().entries[entry.key]
	diagnostic.observeOwner("before", entry, owner)
	if owner != entry {
		if owner == nil {
			return projectionOwnerAbsentBefore
		}
		return projectionOwnerChangedBefore
	}
	stamp, err := statDiskStamp(entry.absPath)
	if err != nil {
		return projectionOwnerStatError
	}
	if !entry.disk.matches(stamp) {
		return projectionOwnerStampChanged
	}
	if entry.tombstone {
		if stamp.info != nil {
			return projectionOwnerTombstonePresent
		}
	} else if stamp.info == nil || !stamp.info.Mode().IsRegular() {
		return projectionOwnerNotRegular
	}
	suspect = entry.suspect.Load()
	diagnostic.observeSuspect("after", suspect)
	if suspect {
		return projectionOwnerSuspectAfter
	}
	owner = pendingFileProjections.snap.Load().entries[entry.key]
	diagnostic.observeOwner("after", entry, owner)
	if owner != entry {
		if owner == nil {
			return projectionOwnerAbsentAfter
		}
		return projectionOwnerChangedAfter
	}
	return projectionOwnerLive
}

// Bind accepted file facts to exactly this physical execution. Tombstones
// carry no syntax verdict because no candidate source bytes were parsed.
func publishPhysicalProjection(record *mutationCommitRecord, entry *projectionEntry, stamp diskStamp, ack *projectionAcknowledgement) string {
	record.mu.RLock()
	sequence := record.commitSeq
	record.mu.RUnlock()
	entry = entry.committedCopy(sequence, stamp)
	holdProjectionForAcknowledgement(ack, pendingFileProjections, entry)
	if err := pendingFileProjections.publish(entry); err != nil {
		if refusal, ok := err.(projectionRefusal); ok {
			return string(refusal)
		}
		return "projection_refused"
	}
	record.mu.Lock()
	record.fileProjection = weak.Make(entry)
	record.mu.Unlock()
	return projectionSyntaxReason(entry)
}

func projectionSyntaxReason(entry *projectionEntry) string {
	switch {
	case entry.tombstone:
		return ""
	case !entry.parseChecked:
		return "syntax_unknown"
	case entry.parseErrors > 0:
		return "parse_errors"
	default:
		return ""
	}
}
