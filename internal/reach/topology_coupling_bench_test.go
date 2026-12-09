package reach

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// BenchmarkRepoPatchFinish times what a finishing repository mutation adds to
// a patch while the store's repository coupling is known, against a copy of a
// real store. Point GORTEX_BENCH_STORE at a copied store file, never a live
// daemon's; GORTEX_BENCH_REPO names the mutated repository (default gortex)
// and GORTEX_BENCH_FRONTIER the comma-separated frontier files (default the
// file of the graph's node type, whose nodes have the most incoming edges).
// learn-ms reports how long the frontier read then runs in the background.
func BenchmarkRepoPatchFinish(b *testing.B) {
	path := os.Getenv("GORTEX_BENCH_STORE")
	if path == "" {
		b.Skip("set GORTEX_BENCH_STORE to a copied store file to run")
	}
	repo := envOr("GORTEX_BENCH_REPO", "gortex")
	frontier := strings.Split(envOr("GORTEX_BENCH_FRONTIER", repo+"/internal/graph/node.go"), ",")
	store, err := store_sqlite.Open(path)
	if err != nil {
		b.Fatalf("open bench store: %v", err)
	}
	defer store.Close()

	// The whole-store read can run past its budget on a large store; load it
	// without one so the coupling is known.
	pairs, err := store.RepoCouplingPairs(context.Background())
	if err != nil {
		b.Fatalf("read the coupling: %v", err)
	}
	topology.mu.Lock()
	c := &topology.coupling
	c.reset(store)
	for _, pair := range pairs {
		c.union(pair[0], pair[1])
	}
	c.ready = true
	topology.mu.Unlock()

	var learning time.Duration
	b.ResetTimer()
	for range b.N {
		finish := BeginRepoTopologyMutation(store, repo)
		finish(true, frontier)
		b.StopTimer()
		started := time.Now()
		for {
			topology.mu.Lock()
			busy := c.learnBusy
			topology.mu.Unlock()
			if !busy {
				break
			}
			time.Sleep(100 * time.Microsecond)
		}
		learning += time.Since(started)
		b.StartTimer()
	}
	b.ReportMetric(float64(learning.Microseconds())/1000/float64(b.N), "learn-ms")
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
