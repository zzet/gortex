//go:build performance

package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

type shadowPerfMemoryPeaks struct {
	peakGoTotal      uint64
	peakHeapInuse    uint64
	peakSys          uint64
	peakOSRSSBytes   uint64
	postFreeHeapUsed uint64
}

type shadowPerfArmResult struct {
	name         string
	budget       int64
	duration     time.Duration
	walAvailable bool
	walReset     bool
	walBytes     int64
	shadowTaken  map[string]bool
	shadowStats  shadowAdmissionStats
	memLeaseUsed int64
	memPeaks     shadowPerfMemoryPeaks
}

func startShadowPerfMemorySampler(interval time.Duration) (stop func() shadowPerfMemoryPeaks) {
	done := make(chan struct{})
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		peaks shadowPerfMemoryPeaks
	)
	sampleOnce := func() {
		proc := sampleProcessMemory()
		samples := []metrics.Sample{
			{Name: "/memory/classes/heap/objects:bytes"},
			{Name: "/memory/classes/heap/unused:bytes"},
		}
		metrics.Read(samples)
		var heapInuse uint64
		if samples[0].Value.Kind() == metrics.KindUint64 {
			heapInuse += samples[0].Value.Uint64()
		}
		if samples[1].Value.Kind() == metrics.KindUint64 {
			heapInuse += samples[1].Value.Uint64()
		}
		mu.Lock()
		if proc.goTotal > peaks.peakGoTotal {
			peaks.peakGoTotal = proc.goTotal
		}
		if proc.goTotal > peaks.peakSys {
			peaks.peakSys = proc.goTotal
		}
		if heapInuse > peaks.peakHeapInuse {
			peaks.peakHeapInuse = heapInuse
		}
		if proc.os.PeakRSSBytes > peaks.peakOSRSSBytes {
			peaks.peakOSRSSBytes = proc.os.PeakRSSBytes
		}
		mu.Unlock()
	}

	sampleOnce()
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				sampleOnce()
			case <-done:
				sampleOnce()
				return
			}
		}
	}()

	return func() shadowPerfMemoryPeaks {
		close(done)
		wg.Wait()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		mu.Lock()
		defer mu.Unlock()
		if ms.HeapInuse > peaks.peakHeapInuse {
			peaks.peakHeapInuse = ms.HeapInuse
		}
		if ms.Sys > peaks.peakSys {
			peaks.peakSys = ms.Sys
		}
		return peaks
	}
}

// generateShadowPerfGoRepo writes a Go module with a shared common package and
// 100-file packages whose functions import common and make 4 cross-file calls
// (2 cross-package + 2 intra-package), producing exactly fileCount .go files.
func generateShadowPerfGoRepo(t *testing.T, root, name string, fileCount int) int64 {
	t.Helper()
	require.GreaterOrEqual(t, fileCount, 4, "synthetic repo requires >= 4 files")

	modulePath := "example.com/" + name
	require.NoError(t, os.MkdirAll(root, 0o755))

	var inputBytes int64
	writeRepoFile := func(rel, body string) {
		full := filepath.Join(root, rel)
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
		inputBytes += int64(len(body))
	}

	writeRepoFile("go.mod", fmt.Sprintf("module %s\n\ngo 1.22\n", modulePath))

	commonDir := filepath.Join(root, "common")
	require.NoError(t, os.MkdirAll(commonDir, 0o755))
	writeRepoFile(filepath.Join("common", "common.go"),
		"package common\n\nfunc HelperA(v int) int { return v + 1 }\n\nfunc HelperB(v int) int { return v + 2 }\n")

	const filesPerPkg = 100
	remaining := fileCount - 1
	pkgCount := (remaining + filesPerPkg - 1) / filesPerPkg
	fileIndex := 0
	for pkg := range pkgCount {
		pkgName := fmt.Sprintf("p%03d", pkg)
		pkgDir := filepath.Join(root, pkgName)
		require.NoError(t, os.MkdirAll(pkgDir, 0o755))

		pkgSize := filesPerPkg
		if left := remaining - fileIndex; left < pkgSize {
			pkgSize = left
		}
		base := fileIndex
		for j := range pkgSize {
			id := base + j
			next1 := base + (j+1)%pkgSize
			next2 := base + (j+2)%pkgSize
			body := fmt.Sprintf(
				"package %s\n\nimport %q\n\nfunc F%05d(v int) int {\n\treturn common.HelperA(v) + common.HelperB(v) + F%05d(v) + F%05d(v)\n}\n",
				pkgName,
				modulePath+"/common",
				id,
				next1,
				next2,
			)
			writeRepoFile(filepath.Join(pkgName, fmt.Sprintf("f%05d.go", id)), body)
			fileIndex++
		}
	}
	return inputBytes
}

func extractShadowDecisions(logs *observer.ObservedLogs) map[string]bool {
	decisions := make(map[string]bool)
	for _, entry := range logs.FilterMessage("indexer: shadow-swap decision").All() {
		fields := entry.ContextMap()
		repo, _ := fields["repo"].(string)
		taken, _ := fields["shadow_taken"].(bool)
		decisions[repo] = taken
	}
	return decisions
}

func vfsHooksExplicitlyDisabled() bool {
	v := strings.TrimSpace(os.Getenv("GORTEX_SQLITE_WAL_COPY_PAUSE"))
	return v == "0" || strings.EqualFold(v, "false")
}

func logShadowPerfArm(t *testing.T, subtest string, res shadowPerfArmResult) {
	t.Helper()
	mb := func(b uint64) float64 { return float64(b) / (1024 * 1024) }
	rssPart := "peakRSS=n/a"
	if res.memPeaks.peakOSRSSBytes > 0 {
		rssPart = fmt.Sprintf("peakRSS=%.1fMiB", mb(res.memPeaks.peakOSRSSBytes))
	}
	t.Logf("[%s/%s] budget=%dMiB dur=%s wal=%.2fMiB (vfsAvail=%v walReset=%v) shadow={admissions=%d queued=%d peak=%.1fMiB peakActive=%d taken=%v} mem={peakGoTotal=%.1fMiB peakHeapInuse=%.1fMiB peakSys=%.1fMiB postFreeHeapInuse=%.1fMiB %s}",
		subtest,
		res.name,
		res.budget/(1024*1024),
		res.duration.Round(time.Millisecond),
		float64(res.walBytes)/(1024*1024),
		res.walAvailable,
		res.walReset,
		res.shadowStats.admissions,
		res.shadowStats.queued,
		mb(uint64(max(res.shadowStats.peak, 0))),
		res.shadowStats.peakActive,
		res.shadowTaken,
		mb(res.memPeaks.peakGoTotal),
		mb(res.memPeaks.peakHeapInuse),
		mb(res.memPeaks.peakSys),
		mb(res.memPeaks.postFreeHeapUsed),
		rssPart,
	)
}

func TestPerformanceDaemonShadowBudgetColdMultiRepoRSS(t *testing.T) {
	const (
		largeFiles    = 9000
		medFiles      = 4000
		smallFiles    = 2000
		existingFiles = 100
		postFreeCap   = uint64(1) << 30 // 1 GiB
	)

	fixtureRoot := t.TempDir()
	largeDir := filepath.Join(fixtureRoot, "repo_large")
	medDir := filepath.Join(fixtureRoot, "repo_med")
	smallDir := filepath.Join(fixtureRoot, "repo_small")
	existingDir := filepath.Join(fixtureRoot, "repo_existing")

	largeBytes := generateShadowPerfGoRepo(t, largeDir, "repo_large", largeFiles)
	_ = generateShadowPerfGoRepo(t, medDir, "repo_med", medFiles)
	_ = generateShadowPerfGoRepo(t, smallDir, "repo_small", smallFiles)
	_ = generateShadowPerfGoRepo(t, existingDir, "repo_existing", existingFiles)

	largeWeight := shadowAdmissionWeight(largeFiles, largeBytes)
	require.Greater(t, largeWeight, defaultShadowProcessBudgetBytes,
		"repo_large weight (%d) must exceed baseline 1 GiB budget", largeWeight)
	require.LessOrEqual(t, largeWeight, daemonShadowBudgetCeil,
		"repo_large weight (%d) must fit candidate 2 GiB budget", largeWeight)

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)

	arms := []struct {
		name   string
		budget int64
	}{
		{name: "baseline_1gib", budget: defaultShadowProcessBudgetBytes},
		{name: "candidate_2gib", budget: daemonShadowBudgetCeil},
	}

	t.Run("cold_multi_repo_warmup", func(t *testing.T) {
		repos := []config.RepoEntry{
			{Path: largeDir, Name: "repo_large"},
			{Path: medDir, Name: "repo_med"},
			{Path: smallDir, Name: "repo_small"},
		}

		runArm := func(name string, budget int64) shadowPerfArmResult {
			res := func() shadowPerfArmResult {
				ctx := context.Background()
				store, err := store_sqlite.Open(filepath.Join(t.TempDir(), name+".sqlite"))
				require.NoError(t, err)

				cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), name+"-global.yaml"))
				require.NoError(t, err)

				core, logs := observer.New(zapcore.InfoLevel)
				mi := NewMultiIndexer(graph.Store(store), reg, search.NewNull(), cm, zap.New(core))
				mi.shadowAdmission = newShadowAdmissionBudget(budget, defaultShadowMaxConcurrent)

				walBefore := store.WriteMark()
				stopSampler := startShadowPerfMemorySampler(50 * time.Millisecond)
				start := time.Now()

				mi.BeginParallelBatch()
				batchErr := mi.RunRepositoryTopologyBatch(ctx, func(batchCtx context.Context) error {
					coordinatedBulk, _ := graph.Store(store).(graph.CoordinatedBulkLoader)
					coordinatedBulkActive := coordinatedBulk != nil && coordinatedBulk.BeginCoordinatedBulkLoad()
					defer func() {
						if coordinatedBulkActive {
							if endErr := graph.EndOrAbortCoordinatedBulkLoad(coordinatedBulk); endErr != nil {
								t.Errorf("%s: EndOrAbortCoordinatedBulkLoad cleanup failed: %v", name, endErr)
							}
						}
					}()

					var (
						wg       sync.WaitGroup
						errMu    sync.Mutex
						firstErr error
					)
					for _, entry := range repos {
						wg.Add(1)
						go func(repo config.RepoEntry) {
							defer wg.Done()
							if _, trackErr := mi.TrackRepoCtx(batchCtx, repo); trackErr != nil {
								errMu.Lock()
								if firstErr == nil {
									firstErr = fmt.Errorf("track %s: %w", repo.Name, trackErr)
								}
								errMu.Unlock()
							}
						}(entry)
					}
					wg.Wait()
					if firstErr != nil {
						return firstErr
					}

					mi.RunDeferredGoModAll()
					if coordinatedBulkActive {
						finalizeErr := graph.EndOrAbortCoordinatedBulkLoad(coordinatedBulk)
						coordinatedBulkActive = false
						if finalizeErr != nil {
							return finalizeErr
						}
					}
					return nil
				})
				require.NoError(t, batchErr)
				require.NoError(t, mi.RunPreEnrichResolve(ctx, nil, nil))
				_ = mi.RunDeferredPassesAllResult(ctx)
				require.NoError(t, mi.EndBatchContext(ctx))

				elapsed := time.Since(start)
				peaks := stopSampler()
				walAfter := store.WriteMark()
				walSplit := walAfter.Since(walBefore)

				shadowStats := mi.shadowAdmission.snapshot()
				decisions := extractShadowDecisions(logs)
				memLeaseUsed := processIndexMemoryAdmission.snapshot().used

				require.NoError(t, mi.Close(ctx))
				require.NoError(t, store.Close())

				return shadowPerfArmResult{
					name:         name,
					budget:       budget,
					duration:     elapsed,
					walAvailable: walBefore.Available && walAfter.Available,
					walReset:     walSplit.WALReset,
					walBytes:     walSplit.WALBytes(),
					shadowTaken:  decisions,
					shadowStats:  shadowStats,
					memLeaseUsed: memLeaseUsed,
					memPeaks:     peaks,
				}
			}()

			runtime.GC()
			debug.FreeOSMemory()
			var afterFree runtime.MemStats
			runtime.ReadMemStats(&afterFree)
			res.memPeaks.postFreeHeapUsed = afterFree.HeapInuse
			return res
		}

		results := make(map[string]shadowPerfArmResult, len(arms))
		for _, arm := range arms {
			res := runArm(arm.name, arm.budget)
			logShadowPerfArm(t, "cold_multi_repo_warmup", res)
			results[arm.name] = res

			require.Zero(t, res.shadowStats.used, "%s: shadow used bytes leaked", arm.name)
			require.Zero(t, res.shadowStats.active, "%s: shadow active count leaked", arm.name)
			require.Zero(t, res.shadowStats.waiters, "%s: shadow waiters leaked", arm.name)
			require.Zero(t, res.memLeaseUsed, "%s: processIndexMemoryAdmission lease leaked", arm.name)
			require.LessOrEqual(t, res.memPeaks.postFreeHeapUsed, postFreeCap,
				"%s: post-Close + FreeOSMemory HeapInuse (%d) exceeded 1 GiB", arm.name, res.memPeaks.postFreeHeapUsed)
			require.Equal(t, 1, res.shadowStats.peakActive, "%s: shadows must serialize strictly 1-at-a-time", arm.name)
		}

		base := results["baseline_1gib"]
		require.Contains(t, base.shadowTaken, "repo_large", "baseline must log shadow decision for repo_large")
		require.False(t, base.shadowTaken["repo_large"], "baseline must refuse repo_large (> 1 GiB)")
		require.Contains(t, base.shadowTaken, "repo_med", "baseline must log shadow decision for repo_med")
		require.True(t, base.shadowTaken["repo_med"], "baseline must admit repo_med")
		require.Contains(t, base.shadowTaken, "repo_small", "baseline must log shadow decision for repo_small")
		require.True(t, base.shadowTaken["repo_small"], "baseline must admit repo_small")

		cand := results["candidate_2gib"]
		require.Contains(t, cand.shadowTaken, "repo_large", "candidate must log shadow decision for repo_large")
		require.True(t, cand.shadowTaken["repo_large"], "candidate must admit repo_large")
		require.Contains(t, cand.shadowTaken, "repo_med", "candidate must log shadow decision for repo_med")
		require.True(t, cand.shadowTaken["repo_med"], "candidate must admit repo_med")
		require.Contains(t, cand.shadowTaken, "repo_small", "candidate must log shadow decision for repo_small")
		require.True(t, cand.shadowTaken["repo_small"], "candidate must admit repo_small")
		require.Equal(t, uint64(3), cand.shadowStats.admissions, "candidate must admit all 3 repos")
		require.Greater(t, cand.shadowStats.queued, uint64(0),
			"candidate must observe queued shadow admissions proving concurrent entry without outer-lock serialization")
		require.LessOrEqual(t, cand.shadowStats.peak, daemonShadowBudgetCeil,
			"candidate shadow peak (%d) exceeded daemonShadowBudgetCeil (%d)", cand.shadowStats.peak, daemonShadowBudgetCeil)
		require.LessOrEqual(t, cand.shadowStats.peak+indexMemoryAdmissionRepoOverhead, defaultIndexMemoryAdmissionBytes,
			"candidate shadow peak + repoOverhead exceeded defaultIndexMemoryAdmissionBytes")
	})

	t.Run("single_repo_live_track", func(t *testing.T) {
		existingEntry := config.RepoEntry{Path: existingDir, Name: "repo_existing"}
		largeEntry := config.RepoEntry{Path: largeDir, Name: "repo_large"}

		runArm := func(name string, budget int64) shadowPerfArmResult {
			res := func() shadowPerfArmResult {
				ctx := context.Background()
				store, err := store_sqlite.Open(filepath.Join(t.TempDir(), name+".sqlite"))
				require.NoError(t, err)

				cm, err := config.NewConfigManager(filepath.Join(t.TempDir(), name+"-global.yaml"))
				require.NoError(t, err)

				core, logs := observer.New(zapcore.InfoLevel)
				mi := NewMultiIndexer(graph.Store(store), reg, search.NewNull(), cm, zap.New(core))
				mi.shadowAdmission = newShadowAdmissionBudget(budget, defaultShadowMaxConcurrent)

				// Seed a populated store so coldGraphStoreEmpty is false and
				// secondary indexes stay live during the subsequent TrackRepoCtx.
				_, err = mi.TrackRepoCtx(ctx, existingEntry)
				require.NoError(t, err)
				_ = logs.TakeAll()

				walBefore := store.WriteMark()
				stopSampler := startShadowPerfMemorySampler(50 * time.Millisecond)
				start := time.Now()

				_, err = mi.TrackRepoCtx(ctx, largeEntry)
				require.NoError(t, err)

				elapsed := time.Since(start)
				peaks := stopSampler()
				walAfter := store.WriteMark()
				walSplit := walAfter.Since(walBefore)

				shadowStats := mi.shadowAdmission.snapshot()
				decisions := extractShadowDecisions(logs)
				memLeaseUsed := processIndexMemoryAdmission.snapshot().used

				require.NoError(t, mi.Close(ctx))
				require.NoError(t, store.Close())

				return shadowPerfArmResult{
					name:         name,
					budget:       budget,
					duration:     elapsed,
					walAvailable: walBefore.Available && walAfter.Available,
					walReset:     walSplit.WALReset,
					walBytes:     walSplit.WALBytes(),
					shadowTaken:  decisions,
					shadowStats:  shadowStats,
					memLeaseUsed: memLeaseUsed,
					memPeaks:     peaks,
				}
			}()

			runtime.GC()
			debug.FreeOSMemory()
			var afterFree runtime.MemStats
			runtime.ReadMemStats(&afterFree)
			res.memPeaks.postFreeHeapUsed = afterFree.HeapInuse
			return res
		}

		results := make(map[string]shadowPerfArmResult, len(arms))
		for _, arm := range arms {
			res := runArm(arm.name, arm.budget)
			logShadowPerfArm(t, "single_repo_live_track", res)
			results[arm.name] = res

			require.Zero(t, res.shadowStats.used, "%s: shadow used bytes leaked", arm.name)
			require.Zero(t, res.shadowStats.active, "%s: shadow active count leaked", arm.name)
			require.Zero(t, res.shadowStats.waiters, "%s: shadow waiters leaked", arm.name)
			require.Zero(t, res.memLeaseUsed, "%s: processIndexMemoryAdmission lease leaked", arm.name)
			require.LessOrEqual(t, res.memPeaks.postFreeHeapUsed, postFreeCap,
				"%s: post-Close + FreeOSMemory HeapInuse (%d) exceeded 1 GiB", arm.name, res.memPeaks.postFreeHeapUsed)
		}

		base := results["baseline_1gib"]
		cand := results["candidate_2gib"]
		require.Contains(t, base.shadowTaken, "repo_large", "baseline must log shadow decision for repo_large")
		require.False(t, base.shadowTaken["repo_large"], "baseline must refuse repo_large (> 1 GiB)")
		require.Contains(t, cand.shadowTaken, "repo_large", "candidate must log shadow decision for repo_large")
		require.True(t, cand.shadowTaken["repo_large"], "candidate must admit repo_large")

		switch {
		case base.walAvailable && cand.walAvailable:
			require.Less(t, cand.walBytes, base.walBytes,
				"candidate cumulative WAL bytes (%d) must be less than baseline (%d)", cand.walBytes, base.walBytes)
		case vfsHooksExplicitlyDisabled() && (base.walReset || cand.walReset):
			t.Logf("skipping WAL comparison: VFS hooks explicitly disabled and fallback WAL reset fired (baseReset=%v candReset=%v)",
				base.walReset, cand.walReset)
		default:
			require.True(t, base.walAvailable && cand.walAvailable,
				"expected VFS IO counters to be active for cumulative WAL comparison (baseAvail=%v candAvail=%v)",
				base.walAvailable, cand.walAvailable)
		}

		require.LessOrEqual(t, cand.duration, base.duration,
			"candidate live track duration (%s) must be <= baseline (%s)", cand.duration, base.duration)
	})
}
