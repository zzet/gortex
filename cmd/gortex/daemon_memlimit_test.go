package main

import (
	"math"
	"runtime"
	"runtime/debug"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/platform"
)

const (
	kib = int64(1) << 10
	mib = int64(1) << 20
	gib = int64(1) << 30
	tib = int64(1) << 40
)

func TestParseByteSize(t *testing.T) {
	tests := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"", 0, false},
		{"0", 0, false},
		{"off", 0, false},
		{"OFF", 0, false},
		{" off ", 0, false},
		{"1024", 1024, false}, // bare number = bytes
		{"1B", 1, false},
		{"1KiB", kib, false},
		{"1kb", kib, false}, // KB treated as binary (memory budget)
		{"2K", 2 * kib, false},
		{"4096MiB", 4096 * mib, false}, // == 4 GiB
		{"4GiB", 4 * gib, false},
		{"2G", 2 * gib, false},
		{"2gb", 2 * gib, false},
		{"1T", tib, false},
		{"1TiB", tib, false},
		{"nonsense", 0, true},
		{"12x", 0, true},                   // unknown unit
		{"GiB", 0, true},                   // no number
		{"-5GiB", 0, true},                 // negative
		{"99999999999999999999G", 0, true}, // overflow
	}
	for _, tc := range tests {
		got, err := parseByteSize(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseByteSize(%q): expected error, got %d", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseByteSize(%q): unexpected error %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseByteSize(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestDefaultStandingMemoryLimit(t *testing.T) {
	tests := []struct {
		name    string
		hostRAM uint64
		want    int64
	}{
		{"unknown host RAM => 0", 0, 0},
		{"tiny host clamps up to floor", uint64(2) * uint64(gib), standingMemLimitFloor},   // 2GiB/4=512MiB -> 1GiB
		{"mid host uses quarter", uint64(16) * uint64(gib), 4 * gib},                       // 16GiB/4=4GiB
		{"large host clamps down to ceil", uint64(64) * uint64(gib), standingMemLimitCeil}, // 64GiB/4=16GiB -> 8GiB
		{"exactly floor boundary", uint64(4) * uint64(gib), gib},                           // 4GiB/4=1GiB
		{"exactly ceil boundary", uint64(32) * uint64(gib), 8 * gib},                       // 32GiB/4=8GiB
	}
	for _, tc := range tests {
		if got := defaultStandingMemoryLimit(tc.hostRAM); got != tc.want {
			t.Errorf("%s: defaultStandingMemoryLimit(%d) = %d, want %d", tc.name, tc.hostRAM, got, tc.want)
		}
	}
}

func TestResolveStandingMemoryLimit(t *testing.T) {
	const host = uint64(16) * uint64(1<<30) // 16 GiB -> default 4 GiB
	tests := []struct {
		name       string
		hostRAM    uint64
		goenv      string
		env        string
		cfg        string
		wantLimit  int64
		wantSource string
		wantWarn   bool
	}{
		{"GOMEMLIMIT wins, install nothing", host, "5GiB", "4GiB", "2GiB", 0, "goenv", false},
		{"GOMEMLIMIT wins even when malformed-looking", host, "someval", "4GiB", "", 0, "goenv", false},
		{"env value honored verbatim", host, "", "6GiB", "2GiB", 6 * gib, "env", false},
		{"env off disables", host, "", "off", "2GiB", 0, "off", false},
		{"env zero disables", host, "", "0", "2GiB", 0, "off", false},
		{"config used when env empty", host, "", "", "3GiB", 3 * gib, "config", false},
		{"config off disables", host, "", "", "off", 0, "off", false},
		{"default when nothing set", host, "", "", "", 4 * gib, "default", false},
		{"malformed env falls back to default with warning", host, "", "bogus", "2GiB", 4 * gib, "default", true},
		{"malformed config falls back to default with warning", host, "", "", "bogus", 4 * gib, "default", true},
		{"default clamps up on tiny host", uint64(2) * uint64(gib), "", "", "", standingMemLimitFloor, "default", false},
		{"default clamps down on large host", uint64(128) * uint64(gib), "", "", "", standingMemLimitCeil, "default", false},
		{"unknown host and no explicit value", 0, "", "", "", 0, "unavailable", false},
	}
	for _, tc := range tests {
		got := resolveStandingMemoryLimit(tc.hostRAM, tc.goenv, tc.env, tc.cfg)
		if got.limit != tc.wantLimit || got.source != tc.wantSource {
			t.Errorf("%s: resolve(...) = {limit:%d, source:%q}, want {limit:%d, source:%q}",
				tc.name, got.limit, got.source, tc.wantLimit, tc.wantSource)
		}
		if (got.warn != "") != tc.wantWarn {
			t.Errorf("%s: warn=%q, wantWarn=%v", tc.name, got.warn, tc.wantWarn)
		}
	}
}

// TestApplyStandingMemoryLimit mutates process-global runtime memory limits,
// the cold-index raise flag, and environment variables, so it must not run in
// parallel.
func TestApplyStandingMemoryLimit(t *testing.T) {
	origLimit := debug.SetMemoryLimit(-1)
	origRaise := indexer.ColdIndexMemoryLimitRaiseAllowed()
	t.Cleanup(func() {
		debug.SetMemoryLimit(origLimit)
		indexer.SetColdIndexMemoryLimitRaise(origRaise)
	})

	t.Run("default policy", func(t *testing.T) {
		t.Setenv("GOMEMLIMIT", "")
		t.Setenv("GORTEX_DAEMON_MEMLIMIT", "")
		debug.SetMemoryLimit(math.MaxInt64)
		indexer.SetColdIndexMemoryLimitRaise(false)

		applyStandingMemoryLimit(zap.NewNop(), "")

		switch runtime.GOOS {
		case "linux", "darwin", "windows":
			ram := platform.HostPhysicalMemoryBytes()
			if ram == 0 {
				t.Fatalf("expected non-zero host RAM on %s", runtime.GOOS)
			}
			want := defaultStandingMemoryLimit(ram)
			if got := debug.SetMemoryLimit(-1); got != want {
				t.Fatalf("debug.SetMemoryLimit(-1) = %d, want %d", got, want)
			}
			if !indexer.ColdIndexMemoryLimitRaiseAllowed() {
				t.Fatal("ColdIndexMemoryLimitRaiseAllowed() = false, want true")
			}
		default:
			if got := debug.SetMemoryLimit(-1); got != math.MaxInt64 {
				t.Fatalf("debug.SetMemoryLimit(-1) = %d, want %d", got, int64(math.MaxInt64))
			}
			if indexer.ColdIndexMemoryLimitRaiseAllowed() {
				t.Fatal("ColdIndexMemoryLimitRaiseAllowed() = true, want false")
			}
		}
	})

	t.Run("explicit override", func(t *testing.T) {
		t.Setenv("GOMEMLIMIT", "")
		t.Setenv("GORTEX_DAEMON_MEMLIMIT", "2G")
		debug.SetMemoryLimit(math.MaxInt64)
		indexer.SetColdIndexMemoryLimitRaise(true)

		applyStandingMemoryLimit(zap.NewNop(), "")

		if got := debug.SetMemoryLimit(-1); got != 2*gib {
			t.Fatalf("debug.SetMemoryLimit(-1) = %d, want %d", got, 2*gib)
		}
		if indexer.ColdIndexMemoryLimitRaiseAllowed() {
			t.Fatal("ColdIndexMemoryLimitRaiseAllowed() = true, want false")
		}
	})

	t.Run("disabled off", func(t *testing.T) {
		t.Setenv("GOMEMLIMIT", "")
		t.Setenv("GORTEX_DAEMON_MEMLIMIT", "off")
		debug.SetMemoryLimit(3 * gib)

		applyStandingMemoryLimit(zap.NewNop(), "")

		if got := debug.SetMemoryLimit(-1); got != 3*gib {
			t.Fatalf("debug.SetMemoryLimit(-1) = %d, want %d", got, 3*gib)
		}
	})
}

func TestApplyStandingMemoryLimitResetsRaiseFlagOnNonDefaultPaths(t *testing.T) {
	origLimit := debug.SetMemoryLimit(-1)
	origRaise := indexer.ColdIndexMemoryLimitRaiseAllowed()
	t.Cleanup(func() {
		debug.SetMemoryLimit(origLimit)
		indexer.SetColdIndexMemoryLimitRaise(origRaise)
	})

	for _, tc := range []struct {
		name    string
		hostRAM uint64
		goenv   string
		env     string
	}{
		{name: "goenv", hostRAM: 16 * uint64(gib), goenv: "4GiB"},
		{name: "off", hostRAM: 16 * uint64(gib), env: "off"},
		{name: "unavailable", hostRAM: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOMEMLIMIT", tc.goenv)
			t.Setenv("GORTEX_DAEMON_MEMLIMIT", tc.env)
			debug.SetMemoryLimit(math.MaxInt64)
			indexer.SetColdIndexMemoryLimitRaise(true)

			applyStandingMemoryLimitWithHostRAM(zap.NewNop(), tc.hostRAM, "")

			if indexer.ColdIndexMemoryLimitRaiseAllowed() {
				t.Fatalf("%s: ColdIndexMemoryLimitRaiseAllowed() = true, want false", tc.name)
			}
		})
	}
}

// TestApplyDaemonShadowBudget mutates process-global memory limits, the
// cold-index raise flag, the process-wide shadow admission budget, and env
// vars, so it must not run in parallel.
func TestApplyDaemonShadowBudget(t *testing.T) {
	origLimit := debug.SetMemoryLimit(-1)
	origRaise := indexer.ColdIndexMemoryLimitRaiseAllowed()
	origShadow := indexer.ProcessShadowBudgetBytes()
	t.Cleanup(func() {
		debug.SetMemoryLimit(origLimit)
		indexer.SetColdIndexMemoryLimitRaise(origRaise)
		indexer.SetProcessShadowBudgetBytes(origShadow)
	})

	resetState := func(t *testing.T, goenv, daemonLimit, shadowEnv string) (*zap.Logger, *observer.ObservedLogs) {
		t.Helper()
		t.Setenv("GOMEMLIMIT", goenv)
		t.Setenv("GORTEX_DAEMON_MEMLIMIT", daemonLimit)
		t.Setenv("GORTEX_SHADOW_BUDGET_BYTES", shadowEnv)
		debug.SetMemoryLimit(math.MaxInt64)
		indexer.SetColdIndexMemoryLimitRaise(false)
		indexer.SetProcessShadowBudgetBytes(gib)
		core, logs := observer.New(zapcore.InfoLevel)
		return zap.New(core), logs
	}

	t.Run("default_policy", func(t *testing.T) {
		logger, logs := resetState(t, "", "", "")

		applyStandingMemoryLimit(logger, "")
		applyDaemonShadowBudget(logger)

		want := indexer.ResolveDaemonShadowBudget()
		if got := indexer.ProcessShadowBudgetBytes(); got != want.Bytes {
			t.Fatalf("ProcessShadowBudgetBytes() = %d, want %d", got, want.Bytes)
		}
		if want.Bytes > gib && want.Source != "host_memory" {
			t.Fatalf("want.Bytes=%d > 1 GiB had source=%q, want host_memory", want.Bytes, want.Source)
		}
		applied := logs.FilterMessage("daemon: shadow admission budget applied").All()
		if len(applied) != 1 {
			t.Fatalf("applied log count = %d, want 1", len(applied))
		}
		fields := applied[0].ContextMap()
		if got, _ := fields["bytes"].(int64); got != want.Bytes {
			t.Fatalf("logged bytes = %v, want %d", fields["bytes"], want.Bytes)
		}
		if got, _ := fields["source"].(string); got != want.Source {
			t.Fatalf("logged source = %v, want %q", fields["source"], want.Source)
		}
	})

	t.Run("explicit_4gib_memlimit", func(t *testing.T) {
		logger, logs := resetState(t, "", "4GiB", "")

		applyStandingMemoryLimit(logger, "")
		applyDaemonShadowBudget(logger)

		want := indexer.ResolveDaemonShadowBudget()
		if want.Bytes != gib {
			t.Fatalf("ResolveDaemonShadowBudget() under 4GiB limit = %d, want %d", want.Bytes, gib)
		}
		if got := indexer.ProcessShadowBudgetBytes(); got != want.Bytes {
			t.Fatalf("ProcessShadowBudgetBytes() = %d, want %d", got, want.Bytes)
		}
		applied := logs.FilterMessage("daemon: shadow admission budget applied").All()
		if len(applied) != 1 {
			t.Fatalf("applied log count = %d, want 1", len(applied))
		}
		fields := applied[0].ContextMap()
		if got, _ := fields["bytes"].(int64); got != want.Bytes {
			t.Fatalf("logged bytes = %v, want %d", fields["bytes"], want.Bytes)
		}
		if got, _ := fields["source"].(string); got != want.Source {
			t.Fatalf("logged source = %v, want %q", fields["source"], want.Source)
		}
	})

	t.Run("explicit_8gib_memlimit", func(t *testing.T) {
		logger, logs := resetState(t, "", "8GiB", "")

		applyStandingMemoryLimit(logger, "")
		applyDaemonShadowBudget(logger)

		want := indexer.ResolveDaemonShadowBudget()
		if got := indexer.ProcessShadowBudgetBytes(); got != want.Bytes {
			t.Fatalf("ProcessShadowBudgetBytes() = %d, want %d", got, want.Bytes)
		}
		applied := logs.FilterMessage("daemon: shadow admission budget applied").All()
		if len(applied) != 1 {
			t.Fatalf("applied log count = %d, want 1", len(applied))
		}
		fields := applied[0].ContextMap()
		if got, _ := fields["bytes"].(int64); got != want.Bytes {
			t.Fatalf("logged bytes = %v, want %d", fields["bytes"], want.Bytes)
		}
		if got, _ := fields["source"].(string); got != want.Source {
			t.Fatalf("logged source = %v, want %q", fields["source"], want.Source)
		}
	})

	t.Run("env_override_and_zero", func(t *testing.T) {
		logger, logs := resetState(t, "", "", "0")
		applyDaemonShadowBudget(logger)
		if got := indexer.ProcessShadowBudgetBytes(); got != 0 {
			t.Fatalf("ProcessShadowBudgetBytes() with 0 override = %d, want 0", got)
		}
		disabled := logs.FilterMessage("daemon: shadow admission disabled by configuration").All()
		if len(disabled) != 1 {
			t.Fatalf("disabled log count = %d, want 1", len(disabled))
		}
		if got, _ := disabled[0].ContextMap()["source"].(string); got != "env" {
			t.Fatalf("disabled log source = %v, want env", disabled[0].ContextMap()["source"])
		}
		if n := logs.FilterMessage("daemon: shadow admission budget applied").Len(); n != 0 {
			t.Fatalf("applied log count when disabled = %d, want 0", n)
		}

		logger, logs = resetState(t, "", "", "3221225472")
		applyDaemonShadowBudget(logger)
		if got := indexer.ProcessShadowBudgetBytes(); got != 3*gib {
			t.Fatalf("ProcessShadowBudgetBytes() with 3 GiB override = %d, want %d", got, 3*gib)
		}
		applied := logs.FilterMessage("daemon: shadow admission budget applied").All()
		if len(applied) != 1 {
			t.Fatalf("applied log count = %d, want 1", len(applied))
		}
		fields := applied[0].ContextMap()
		if got, _ := fields["bytes"].(int64); got != 3*gib {
			t.Fatalf("logged bytes = %v, want %d", fields["bytes"], 3*gib)
		}
		if got, _ := fields["source"].(string); got != "env" {
			t.Fatalf("logged source = %v, want env", fields["source"])
		}
	})

	t.Run("malformed_env_warns_and_falls_back", func(t *testing.T) {
		logger, logs := resetState(t, "", "", "notanumber")

		applyStandingMemoryLimit(logger, "")
		applyDaemonShadowBudget(logger)

		want := indexer.ResolveDaemonShadowBudget()
		warns := logs.FilterMessage("daemon: shadow admission budget — falling back to default policy").All()
		if len(warns) != 1 {
			t.Fatalf("warning log count = %d, want 1", len(warns))
		}
		if reason, _ := warns[0].ContextMap()["reason"].(string); reason == "" {
			t.Fatal("warning log missing non-empty reason")
		}
		if got := indexer.ProcessShadowBudgetBytes(); got != want.Bytes {
			t.Fatalf("ProcessShadowBudgetBytes() = %d, want %d", got, want.Bytes)
		}
		applied := logs.FilterMessage("daemon: shadow admission budget applied").All()
		if len(applied) != 1 {
			t.Fatalf("applied log count = %d, want 1", len(applied))
		}
		fields := applied[0].ContextMap()
		if got, _ := fields["bytes"].(int64); got != want.Bytes {
			t.Fatalf("logged bytes = %v, want %d", fields["bytes"], want.Bytes)
		}
		if got, _ := fields["source"].(string); got != want.Source {
			t.Fatalf("logged source = %v, want %q", fields["source"], want.Source)
		}
	})
}

func TestMemReleaseEnabled(t *testing.T) {
	tests := []struct {
		val  string
		want bool
	}{
		{"", true}, // unset => on by default
		{"1", true},
		{"true", true},
		{"anything", true},
		{"0", false}, // kill-switch
		{"false", false},
		{"FALSE", false},
	}
	for _, tc := range tests {
		t.Setenv("GORTEX_DAEMON_MEMRELEASE", tc.val)
		if got := memReleaseEnabled(); got != tc.want {
			t.Errorf("memReleaseEnabled() with %q = %v, want %v", tc.val, got, tc.want)
		}
	}
}

func TestReleaseMemoryToOS_KillSwitch(t *testing.T) {
	// With the kill-switch set, the helper must be a no-op: it must not
	// panic and must return without forcing a collection. We can only
	// observe "no crash / returns" here; the enablement predicate is
	// covered exhaustively by TestMemReleaseEnabled.
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	releaseMemoryToOS(zap.NewNop(), "kill-switch-test")
}

func TestReleaseMemoryToOS_Smoke(t *testing.T) {
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "1")

	// Allocate then drop a chunk so there is heap for the forced scavenge
	// to return, then confirm HeapReleased did not go backwards across the
	// call. Exact byte counts are intentionally not asserted.
	sink := make([]byte, 8<<20)
	for i := range sink {
		sink[i] = byte(i)
	}
	// Force the writes to land (so the allocation is not elided), then let the
	// reference drop here: sink is dead past this point, so the scavenge below
	// has heap to return.
	runtime.KeepAlive(sink)

	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	releaseMemoryToOS(zap.NewNop(), "smoke-test")

	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	if after.HeapReleased < before.HeapReleased {
		t.Fatalf("HeapReleased went backwards after FreeOSMemory: before=%d after=%d",
			before.HeapReleased, after.HeapReleased)
	}
}
