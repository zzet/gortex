//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

func TestDetectCanonicalPointRefusesUntilNativeRetrySucceeds(t *testing.T) {
	runRegisteredCanonicalDetect(t, false, true, false)
}

func TestDetectRegisteredPendingForeverAdmissionLane(t *testing.T) {
	t.Run("recovers_after_slots_released", func(t *testing.T) {
		runRegisteredCanonicalDetect(t, true, true, false)
	})
	t.Run("remains_pending_while_all_slots_held", func(t *testing.T) {
		runRegisteredCanonicalDetect(t, true, false, false)
	})
}

func TestDetectRegisteredPendingForeverNativeStorm(t *testing.T) {
	runRegisteredCanonicalDetect(t, false, true, true)
}

func runRegisteredCanonicalDetect(t *testing.T, blockAdmission, recoverPublication, nativeStorm bool) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "main.go")
	const before = "package fixture\n\nfunc Value() int { return 1 }\n"
	const after = "package fixture\n\nfunc Value() int { return 2 }\n"
	require.NoError(t, os.WriteFile(path, []byte(before), 0o600))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		result, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", result)
	}
	git("init")
	git("add", "main.go")
	git("-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "fixture")

	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "fixture.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	idx := indexer.New(store, registry, config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	_, err = idx.Index(root)
	require.NoError(t, err)
	watch := config.WatchConfig{DebounceMs: 1, StormThreshold: -1}
	if nativeStorm {
		watch = config.WatchConfig{DebounceMs: 10_000, StormThreshold: 2, StormWindowMs: 8_000, StormQuietPeriodMs: 400}
	}
	watcher, err := indexer.NewWatcher(idx, watch, zap.NewNop())
	require.NoError(t, err)
	var release atomic.Bool
	var attempts atomic.Int32
	var generation atomic.Uint64
	var wrongAttempt atomic.Bool
	observeAttempt := func(attemptPath string, attemptGeneration uint64) {
		generation.CompareAndSwap(0, attemptGeneration)
		if attemptPath != path || generation.Load() != attemptGeneration {
			wrongAttempt.Store(true)
		}
		attempts.Add(1)
	}
	releaseFault := func() { release.Store(true) }
	const burstCount = 12
	var burst []string
	var arrivals, arrivedPaths, queuedPaths, drainedPaths, drains atomic.Uint32
	if nativeStorm {
		wavePaths := map[string]uint32{path: 1 << burstCount}
		for i := range burstCount {
			file := filepath.Join(root, fmt.Sprintf("burst%d.go", i))
			burst = append(burst, file)
			wavePaths[file] = 1 << i
		}
		watcher.OnSourceEvent(func(normalized string) {
			if bit := wavePaths[normalized]; bit != 0 {
				arrivals.Add(1)
				arrivedPaths.Or(bit)
			}
		})
		defer func() {
			queued, drained := queuedPaths.Load(), drainedPaths.Load()
			t.Logf("native storm observation: source_events=%d source_paths=%013b queued_paths=%013b drain_paths=%013b queued_or_drained=%013b native_batches=%d degradation=%q (bits 0-11=burst0.go-burst11.go, bit 12=main.go)",
				arrivals.Load(), arrivedPaths.Load(), queued, drained, queued|drained, drains.Load(), watcher.DegradedReason())
			t.Logf("native storm observation: active fixture tiers=%+v", watcher.TierPaths())
		}()
		indexer.ArmNativeStormDeadlineForTest(watcher, func(paths []string) {
			// A generic overflow observation uses nil paths. Nonempty
			// paths at this standalone batch hook came from native drain.
			if len(paths) > 0 {
				drains.Add(1)
				for _, member := range paths {
					drainedPaths.Or(wavePaths[member])
				}
			}
			if slices.Contains(paths, path) {
				observeAttempt(path, watcher.TierState(path).Generation)
			}
		}, release.Load)
		watchStart := time.Now()
		err := watcher.Start([]string{root})
		t.Logf("native storm watcher start: elapsed=%s degradation=%q error=%v", time.Since(watchStart), watcher.DegradedReason(), err)
		if err != nil {
			t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
			t.Fatal(err)
		}
	} else if blockAdmission {
		releaseFault = indexer.HoldPointAdmissionForTest(watcher, path, observeAttempt)
		t.Cleanup(releaseFault)
	} else {
		indexer.ArmPointDeadlineWatcherForTest(watcher, observeAttempt, release.Load)
	}
	server := gortexmcp.NewServer(query.NewEngine(store), store, idx, watcher, zap.NewNop(), nil,
		gortexmcp.MultiRepoOptions{EditAckMode: config.EditAckLocal})
	t.Cleanup(server.DrainBackground)
	t.Cleanup(func() { require.NoError(t, watcher.Stop()) })
	if nativeStorm {
		status := watcher.WatchStatus()
		if status.Mode == indexer.WatchModePollerPermanent {
			t.Skipf("native storm requires native file events; slow mount uses permanent polling: %s", status.Reason)
		}
		require.Equal(t, indexer.WatchModeLive, status.Mode, "native storm watcher did not start live: %+v", status)
		t.Logf("native storm watcher mode: %s", status.Mode)
	}
	const session = "detect-point-deadline"
	require.NoError(t, server.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { server.DisconnectSession(session) })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	ctx = server.WithClientSession(gortexmcp.WithSessionCWD(gortexmcp.WithSessionID(ctx, session), root), session)
	server.NoteSessionToolPolicy(session, "facade-v1", "hide")
	require.NotNil(t, server.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"detect-point-deadline","version":"1"}}}`)))

	id := 1
	call := func(tool string, args map[string]any) (bool, string) {
		t.Helper()
		id++
		request, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": id, "method": "tools/call",
			"params": map[string]any{"name": tool, "arguments": args},
		})
		require.NoError(t, err)
		response, err := json.Marshal(server.MCPServer().HandleMessage(ctx, request))
		require.NoError(t, err)
		var wire struct {
			Error  json.RawMessage
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string
				}
			}
		}
		require.NoError(t, json.Unmarshal(response, &wire))
		require.Empty(t, wire.Error, "%s", response)
		require.NotEmpty(t, wire.Result.Content, "%s", response)
		return wire.Result.IsError, wire.Result.Content[0].Text
	}
	jsonCall := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		isError, body := call(tool, args)
		require.False(t, isError, "%s", body)
		var value map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &value), "%s", body)
		return value
	}
	detectArgs := func(wait time.Duration) map[string]any {
		return map[string]any{
			"operation": "detect",
			"options": map[string]any{"scope": "unstaged", "require_fresh": true,
				"wait_deadline": time.Now().Add(wait).Format(time.RFC3339Nano)},
			"output": map[string]any{"format": "json"},
		}
	}
	if nativeStorm {
		// Prime the actual OS event burst before touching the only tracked
		// diff target. Every burst file is fixture-owned and untracked.
		for _, file := range burst {
			require.NoError(t, os.WriteFile(file, []byte("package fixture\n"), 0o600))
		}
		require.Eventually(t, func() bool {
			var queued uint32
			for i, file := range burst {
				if watcher.StormActiveForFile(file) {
					queued |= 1 << i
				}
			}
			queuedPaths.Or(queued)
			return queued != 0
		}, 3*time.Second, 5*time.Millisecond, "fixture did not enter the real native storm")
		require.NoError(t, os.WriteFile(path, []byte("package fixture\n\nfunc StormUpdated() int { return 2 }\n"), 0o600))
		require.Eventually(t, func() bool { return attempts.Load() >= 3 }, 3*time.Second, 5*time.Millisecond,
			"tracked path must reach the native storm executor repeatedly")
		require.Positive(t, generation.Load())
		require.Equal(t, generation.Load(), watcher.TierState(path).Generation)
		assertStormPending := func() {
			t.Helper()
			state := watcher.TierState(path)
			if watcher.StormActiveForFile(path) {
				queuedPaths.Or(1 << burstCount)
			}
			require.Equal(t, generation.Load(), state.Generation)
			require.False(t, state.Failed)
			require.True(t, state.RelationsAt.IsZero())
			isError, body := call("change", detectArgs(200*time.Millisecond))
			require.True(t, isError, "%s", body)
			require.Contains(t, body, "require_fresh")
			require.Contains(t, body, "pending")
			require.Contains(t, body, "main.go")
		}
		assertStormPending()
		observed := attempts.Load()
		require.Eventually(t, func() bool { return attempts.Load() >= observed+3 }, 3*time.Second, 5*time.Millisecond)
		assertStormPending()
		require.False(t, wrongAttempt.Load())
		releaseFault()
		payload := jsonCall("change", detectArgs(5*time.Second))
		require.Contains(t, payload["changed_files"], "main.go")
		require.NotEqual(t, "pending", payload["graph_freshness"])
		require.NotEqual(t, "failed", payload["graph_freshness"])
		require.Eventually(t, func() bool {
			return !watcher.TierState(path).RelationsAt.IsZero() || watcher.TierState(path).Generation == 0
		},
			2*time.Second, 5*time.Millisecond, "the native retry must publish relation freshness")
		require.NotNil(t, store.GetNode("main.go::StormUpdated"), "the ordinary storm retry must index the actual native edit")
		t.Logf("native storm generation=%d tracked-path failures=%d, registered detect refused while pending and succeeded after ordinary retry",
			generation.Load(), attempts.Load())
		return
	}
	edit := jsonCall("edit", map[string]any{
		"operation": "write", "target": map[string]any{"file": path}, "content": after,
		"output": map[string]any{"format": "json"},
	})
	receipt, ok := edit["mutation_receipt"].(string)
	require.True(t, ok, "%#v", edit)
	require.NotEmpty(t, receipt)
	require.Eventually(t, func() bool { return attempts.Load() >= 3 }, 3*time.Second, 5*time.Millisecond)
	status := func() map[string]any {
		return jsonCall("change", map[string]any{"operation": "receipt", "options": map[string]any{"receipt": receipt}, "output": map[string]any{"format": "json", "max_bytes": 0}})
	}
	assertPending := func() {
		t.Helper()
		payload := status()
		if blockAdmission {
			require.Equal(t, float64(generation.Load()), payload["reindex_generation"])
			require.True(t, watcher.TierState(path).FileGraphAt.IsZero(), "the deferred attempt must not reach graph publication")
		}
		require.Equal(t, "committed", payload["disk_status"])
		require.Equal(t, "pending", payload["graph_status"])
		require.Equal(t, false, payload["graph_status_terminal"])
		isError, body := call("change", detectArgs(200*time.Millisecond))
		require.True(t, isError, "%s", body)
		require.Contains(t, body, "require_fresh")
		require.Contains(t, body, "pending")
	}
	assertPending()
	observed := attempts.Load()
	require.Eventually(t, func() bool { return attempts.Load() >= observed+3 }, 3*time.Second, 5*time.Millisecond)
	assertPending()
	require.False(t, wrongAttempt.Load())
	require.Equal(t, generation.Load(), watcher.TierState(path).Generation)

	if !recoverPublication {
		t.Logf("generation=%d still pending after %d real admission deferrals with all watcher slots held",
			generation.Load(), attempts.Load())
		return
	}
	// The next retry on the same admitted ticket uses the ordinary point
	// executor after its fault hook or admission hold is removed.
	releaseFault()
	fresh := jsonCall("change", detectArgs(5*time.Second))
	require.Contains(t, fresh["changed_files"], "main.go")
	require.NotEqual(t, "pending", fresh["graph_freshness"])
	require.NotEqual(t, "failed", fresh["graph_freshness"])
	accepted := status()
	completeBy := time.Now().Add(2 * time.Second)
	for accepted["graph_status"] == "pending" && time.Now().Before(completeBy) {
		time.Sleep(10 * time.Millisecond)
		accepted = status()
	}
	require.Equal(t, receipt, accepted["receipt"])
	require.Equal(t, "fresh", accepted["graph_status"])
	require.Equal(t, true, accepted["graph_status_terminal"])
	require.Equal(t, float64(generation.Load()), accepted["applied_generation"])
	if blockAdmission {
		t.Logf("generation=%d fresh after %d real admission deferrals and release of watcher slots",
			generation.Load(), attempts.Load())
	}
}
