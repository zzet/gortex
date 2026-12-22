//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/indexer"
)

// A separate GORTEX_BATCH_BENCH_INSTRUMENT=1 pass observes the production
// operations. Count only successful calls through the response, not the
// asynchronous settler's subsequent journal rewrite. The normal benchmark
// does not install these wrappers, collect phases, or decode the journal.
type batchBenchMeter struct {
	mu                        sync.Mutex
	start, stop               time.Time
	git                       atomic.Int64
	ack                       *editAcknowledgement
	manifests                 []batchBenchManifest
	backups, backupBytes      int
	targetWrites, targetBytes int
	directoryCalls            int
	targetDirs                map[string]bool
	duplicateDir              string
}

type batchBenchManifest struct {
	payload []byte
	synced  time.Time
}

func (f *batchBenchFixture) meter(t *batchBench, ctx context.Context) (context.Context, *batchBenchMeter) {
	if !t.instrument {
		return ctx, nil
	}
	m := &batchBenchMeter{targetDirs: make(map[string]bool)}
	ctx = gitcmd.WithSpawnCounter(indexer.WithPublicationStamps(ctx), &m.git)
	ctx, m.ack, _ = f.srv.withEditAcknowledgement(ctx)
	ops := f.srv.batchDurability()
	if f.srv.batchDurabilityOverride == nil {
		f.srv.batchDurabilityOverride = &batchDurabilityOps{}
	}
	manifest := batchManifestPath(f.id)
	dir := filepath.Dir(manifest)
	root := filepath.Dir(dir)
	f.srv.batchDurabilityOverride.writeFile = func(path string, data []byte, mode os.FileMode) error {
		if err := ops.writeFile(path, data, mode); err != nil {
			return err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if !m.stop.IsZero() {
			return nil
		}
		switch {
		case path == manifest:
			// persistBatchManifest owns a fresh immutable payload for every write.
			m.manifests = append(m.manifests, batchBenchManifest{payload: data})
		case filepath.Dir(path) == dir:
			m.backups++
			m.backupBytes += len(data)
		default:
			m.targetWrites++
			m.targetBytes += len(data)
		}
		return nil
	}
	f.srv.batchDurabilityOverride.syncDirectory = func(path string) error {
		if err := ops.syncDirectory(path); err != nil {
			return err
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if !m.stop.IsZero() {
			return nil
		}
		m.directoryCalls++
		switch path {
		case root:
			if len(m.manifests) > 0 {
				current := &m.manifests[len(m.manifests)-1]
				if current.synced.IsZero() {
					current.synced = time.Now()
				}
			}
		case dir:
			// A journal barrier separates staging from install/restore durability.
			clear(m.targetDirs)
		default:
			if m.targetDirs[path] {
				m.duplicateDir = path
			}
			m.targetDirs[path] = true
		}
		return nil
	}
	return ctx, m
}

func (m *batchBenchMeter) begin() {
	if m != nil {
		m.start = time.Now()
	}
}

func (m *batchBenchMeter) end() {
	if m != nil {
		m.mu.Lock()
		m.stop = time.Now()
		m.mu.Unlock()
	}
}

// The lock stamp includes the coordinator's lock-free prechecks. Measuring
// from that point to the caller's release return includes release bookkeeping.
func batchBenchLock(ctx context.Context, start time.Time) (time.Duration, bool) {
	record := indexer.NewPublicationPhaseRecorder(1, 1).Begin("checkout", "batch", "edit", start)
	record.Absorb(indexer.PublicationStampsFrom(ctx))
	offset, found := publicationOffsets(record.Snapshot())[indexer.PublicationMutationLocked]
	return time.Duration(offset), found
}

func (m *batchBenchMeter) report(t *batchBench, ctx context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	require.Empty(t, m.duplicateDir, "duplicate target directory sync within a durability barrier")
	if wait, found := batchBenchLock(ctx, m.start); found {
		t.totals["to-lock-ns"] += float64(wait)
		t.totals["locked-to-return-ns"] += float64(m.stop.Sub(m.start) - wait)
	}
	t.totals["git-spawns"] += float64(m.git.Load())
	t.totals["manifests"] += float64(len(m.manifests))
	t.totals["backups"] += float64(m.backups)
	t.totals["backup-B"] += float64(m.backupBytes)
	// The v1 durable writer stages, syncs and renames once per completed
	// source write. The physical pass counts its separate stage hooks instead.
	t.totals["source-stages"] += float64(m.targetWrites)
	t.totals["stage-B"] += float64(m.targetBytes)
	t.totals["file-syncs"] += float64(len(m.manifests) + m.backups + m.targetWrites)
	t.totals["dir-sync-calls"] += float64(m.directoryCalls)
	switch runtime.GOOS {
	case "windows", "plan9", "js", "wasip1": // syncBatchDirectory does not flush here.
	default:
		t.totals["dir-syncs"] += float64(m.directoryCalls)
	}
	if admission := m.ack.snapshot().TicketAdmission; admission.Started > 0 {
		require.NotNil(t, admission.ObservedMS)
		t.totals["admission-ns"] += *admission.ObservedMS * float64(time.Millisecond)
	}
	// Time the first durable verdict, not publication's later manifest. A
	// committed/pending reload has no new disk decision to attribute to replay.
	type verdict struct {
		Status      string
		CompletedAt *time.Time `json:"completed_at"`
	}
	for _, snapshot := range m.manifests {
		var header struct {
			verdict
			Receipt *verdict
		}
		require.NoError(t, json.Unmarshal(snapshot.payload, &header))
		v := header.verdict
		if header.Receipt != nil {
			v = *header.Receipt
		}
		if v.Status == "prepared" || (v.Status == "committed" && v.CompletedAt != nil) {
			continue
		}
		require.False(t, snapshot.synced.IsZero())
		t.totals["decision-ns"] += float64(snapshot.synced.Sub(m.start))
		break
	}
}
