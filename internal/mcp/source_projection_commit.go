package mcp

import (
	"context"
	"path/filepath"
	"time"
	"weak"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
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
				files, err := source.NewFilesystemSource(filepath.Dir(entry.absPath))
				if err == nil {
					raw, _, readErr := files.ReadRegularFile(ctx, filepath.Base(entry.absPath), 1<<20)
					files.Close()
					after, statErr := statDiskStamp(entry.absPath)
					if readErr == nil && statErr == nil && before.matches(after) && blake3.Sum256(raw) == prepared.rawHash && pathkey.MutationKey(entry.absPath) == prepared.key {
						exact = true
						reason = publishPhysicalProjection(record, entry, after, projectionAcknowledgementFrom(ctx, s))
					} else if readErr == nil {
						reason = "readback_changed"
					}
				}
			}
		} else {
			reason = "source_identity_changed"
		}
	}
	record.mu.Lock()
	record.fileReason = reason
	record.readbackExact = exact
	sequence := record.commitSeq
	record.mu.Unlock()
	pendingFileProjections.noteUnpublishedToolWrite(prepared.key, sequence)
	if entry == nil && prepared.late != nil {
		s.publishLateCommittedFileProjection(record, prepared)
	}
}

// A late parse is useful only for the very same committed file bytes, with
// the original checkout/index owner. Acquire the same path lease as writers;
// never restore a prior save when the newest save has no projection.
func (s *Server) publishLateCommittedFileProjection(record *mutationCommitRecord, prepared *preparedFileProjection) {
	record.mu.RLock()
	sequence, committed := record.commitSeq, record.disk == mutationDiskCommitted
	checkoutID, incarnation := record.checkoutID, record.checkoutIncarnation
	record.mu.RUnlock()
	path, key := prepared.latePath, prepared.key
	if !committed || pathkey.MutationKey(path) != key {
		return
	}
	stamp, err := statDiskStamp(path)
	if err != nil || stamp.info == nil || !stamp.info.Mode().IsRegular() {
		return
	}
	retained := retainProjectionPathCommit(key, sequence)
	if retained == nil {
		return
	}
	registry := pendingFileProjections
	go func() {
		defer releaseProjectionPathCommit(key, retained)
		projection := <-prepared.late
		if projection == nil {
			return
		}
		record.mu.RLock()
		finished := record.graphRecorded && record.graph != mutationGraphPending
		record.mu.RUnlock()
		if finished {
			return
		}
		// Build the immutable layer and name index before acquiring the
		// writer's lease. The original hash is checked again under the lease.
		entry := newProjectionEntryFromHash(path, prepared.lateIndexer.RepoPrefix(), projection, prepared.rawHash, 0, diskStamp{})
		entry.contentSHA256 = prepared.contentSHA256
		entry.size += 128
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if checkoutID != "" {
			if s.materializer == nil || s.materializer.Catalog == nil {
				return
			}
			checkout, found, err := s.materializer.Catalog.GetCheckout(ctx, checkoutID)
			if err != nil || !found || checkout.State != store_sqlite.CheckoutStateReady || checkout.Incarnation != incarnation {
				return
			}
			if _, inside := relativeWithinRoot(checkout.RootPath, path); !inside {
				return
			}
		}
		unlock, err := acquireMutationPathKey(ctx, key)
		if err != nil {
			return
		}
		defer unlock()
		if !projectionPathCommitCurrent(key, retained, sequence) ||
			entry.key != key || pathkey.MutationKey(path) != key ||
			s.pickIndexerForPathForCtx(ctx, prepared.lateOwnerPath) != prepared.lateIndexer {
			return
		}
		before, err := statDiskStamp(path)
		if err != nil || !stamp.matches(before) {
			return
		}
		files, err := source.NewFilesystemSource(filepath.Dir(path))
		if err != nil {
			return
		}
		raw, _, readErr := files.ReadRegularFile(ctx, filepath.Base(path), 1<<20)
		files.Close()
		after, statErr := statDiskStamp(path)
		if readErr != nil || statErr != nil || !stamp.matches(after) ||
			blake3.Sum256(raw) != prepared.rawHash || pathkey.MutationKey(path) != key {
			return
		}
		record.mu.Lock()
		defer record.mu.Unlock()
		// Serialize with receipt completion as well as physical writers.
		if (record.graphRecorded && record.graph != mutationGraphPending) ||
			record.checkoutID != checkoutID || record.checkoutIncarnation != incarnation {
			return
		}
		record.publishFileProjectionLocked(registry, entry.committedCopy(sequence, after))
	}()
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
	return publishPhysicalProjectionIn(pendingFileProjections, record, entry, stamp, ack)
}

func publishPhysicalProjectionIn(registry *pendingProjections, record *mutationCommitRecord, entry *projectionEntry, stamp diskStamp, ack *projectionAcknowledgement) string {
	record.mu.RLock()
	sequence := record.commitSeq
	record.mu.RUnlock()
	entry = entry.committedCopy(sequence, stamp)
	holdProjectionForAcknowledgement(ack, registry, entry)
	record.mu.Lock()
	defer record.mu.Unlock()
	return record.publishFileProjectionLocked(registry, entry)
}

// The registry does not acquire receipt locks. Publish the immutable entry
// and its receipt facts while holding record.mu, so readers cannot observe a
// new pointer with the old refusal or read-back status.
func (record *mutationCommitRecord) publishFileProjectionLocked(registry *pendingProjections, entry *projectionEntry) string {
	reason := ""
	if err := registry.publish(entry); err != nil {
		reason = "projection_refused"
		if refusal, ok := err.(projectionRefusal); ok {
			reason = string(refusal)
		}
	} else {
		record.fileProjection = weak.Make(entry)
		if !entry.tombstone {
			if !entry.parseChecked {
				reason = "syntax_unknown"
			} else if entry.parseErrors > 0 {
				reason = "parse_errors"
			}
		}
	}
	record.fileReason = reason
	record.readbackExact = true
	return reason
}
