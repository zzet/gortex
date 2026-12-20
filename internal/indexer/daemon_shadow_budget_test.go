//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"math"
	"testing"
)

func TestDaemonShadowBudgetFor(t *testing.T) {
	const (
		mib            = int64(1) << 20
		gib            = int64(1) << 30
		ugib           = uint64(1) << 30
		noRuntimeLimit = int64(math.MaxInt64)
	)

	tests := []struct {
		name         string
		physical     uint64
		cgroup       uint64
		runtimeLimit int64
		raiseAllowed bool
		wantBytes    int64
		wantSource   string
	}{
		{
			name:         "unknown RAM and no GOMEMLIMIT",
			physical:     0,
			cgroup:       0,
			runtimeLimit: noRuntimeLimit,
			raiseAllowed: false,
			wantBytes:    defaultShadowProcessBudgetBytes,
			wantSource:   "default",
		},
		{
			name:         "implausible max uint64 RAM ignored without overflow",
			physical:     ^uint64(0),
			cgroup:       0,
			runtimeLimit: noRuntimeLimit,
			raiseAllowed: false,
			wantBytes:    defaultShadowProcessBudgetBytes,
			wantSource:   "default",
		},
		{
			name:         "implausible RAM above maxPlausibleMemoryBytes ignored",
			physical:     maxPlausibleMemoryBytes + 1,
			cgroup:       0,
			runtimeLimit: noRuntimeLimit,
			raiseAllowed: false,
			wantBytes:    defaultShadowProcessBudgetBytes,
			wantSource:   "default",
		},
		{
			name:         "4 GiB laptop default clamps to 1 GiB floor",
			physical:     4 * ugib,
			cgroup:       0,
			runtimeLimit: 1 * gib,
			raiseAllowed: true,
			wantBytes:    1 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "4 GiB cgroup default clamps to 1 GiB floor",
			physical:     64 * ugib,
			cgroup:       4 * ugib,
			runtimeLimit: 8 * gib,
			raiseAllowed: true,
			wantBytes:    1 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "8 GiB laptop default",
			physical:     8 * ugib,
			cgroup:       0,
			runtimeLimit: 2 * gib,
			raiseAllowed: true,
			wantBytes:    1 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "8 GiB cgroup default",
			physical:     64 * ugib,
			cgroup:       8 * ugib,
			runtimeLimit: 8 * gib,
			raiseAllowed: true,
			wantBytes:    1 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "12 GiB host default",
			physical:     12 * ugib,
			cgroup:       0,
			runtimeLimit: 3 * gib,
			raiseAllowed: true,
			wantBytes:    1536 * mib,
			wantSource:   "host_memory",
		},
		{
			name:         "16 GiB laptop or CI runner default",
			physical:     16 * ugib,
			cgroup:       0,
			runtimeLimit: 4 * gib,
			raiseAllowed: true,
			wantBytes:    2 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "32 GiB workstation default does not collapse on 8 GiB standing cap",
			physical:     32 * ugib,
			cgroup:       0,
			runtimeLimit: 8 * gib,
			raiseAllowed: true,
			wantBytes:    2 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "64 GiB workstation default does not collapse on 8 GiB standing cap",
			physical:     64 * ugib,
			cgroup:       0,
			runtimeLimit: 8 * gib,
			raiseAllowed: true,
			wantBytes:    2 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "128 GiB workstation default clamps to 2 GiB ceil",
			physical:     128 * ugib,
			cgroup:       0,
			runtimeLimit: 8 * gib,
			raiseAllowed: true,
			wantBytes:    2 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "64 GiB host inside 16 GiB cgroup default",
			physical:     64 * ugib,
			cgroup:       16 * ugib,
			runtimeLimit: 8 * gib,
			raiseAllowed: true,
			wantBytes:    2 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "implausible cgroup v1 sentinel ignored",
			physical:     16 * ugib,
			cgroup:       1 << 62,
			runtimeLimit: 4 * gib,
			raiseAllowed: true,
			wantBytes:    2 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "64 GiB host explicit 2 GiB limit clamps to 1 GiB floor",
			physical:     64 * ugib,
			cgroup:       0,
			runtimeLimit: 2 * gib,
			raiseAllowed: false,
			wantBytes:    1 * gib,
			wantSource:   "memory_limit",
		},
		{
			name:         "64 GiB host explicit 4 GiB limit",
			physical:     64 * ugib,
			cgroup:       0,
			runtimeLimit: 4 * gib,
			raiseAllowed: false,
			wantBytes:    1 * gib,
			wantSource:   "memory_limit",
		},
		{
			name:         "64 GiB host explicit 6 GiB limit",
			physical:     64 * ugib,
			cgroup:       0,
			runtimeLimit: 6 * gib,
			raiseAllowed: false,
			wantBytes:    1536 * mib,
			wantSource:   "memory_limit",
		},
		{
			name:         "64 GiB host explicit 8 GiB limit",
			physical:     64 * ugib,
			cgroup:       0,
			runtimeLimit: 8 * gib,
			raiseAllowed: false,
			wantBytes:    2 * gib,
			wantSource:   "memory_limit",
		},
		{
			name:         "16 GiB host explicit 8 GiB limit exact tie with windowBudget attributes memory_limit",
			physical:     16 * ugib,
			cgroup:       0,
			runtimeLimit: 8 * gib,
			raiseAllowed: false,
			wantBytes:    2 * gib,
			wantSource:   "memory_limit",
		},
		{
			name:         "64 GiB host explicit 16 GiB limit clamps to 2 GiB ceil",
			physical:     64 * ugib,
			cgroup:       0,
			runtimeLimit: 16 * gib,
			raiseAllowed: false,
			wantBytes:    2 * gib,
			wantSource:   "memory_limit",
		},
		{
			name:         "16 GiB host explicit 32 GiB limit above windowBudget uses host_memory",
			physical:     16 * ugib,
			cgroup:       0,
			runtimeLimit: 32 * gib,
			raiseAllowed: false,
			wantBytes:    2 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "unknown RAM explicit 8 GiB limit",
			physical:     0,
			cgroup:       0,
			runtimeLimit: 8 * gib,
			raiseAllowed: false,
			wantBytes:    2 * gib,
			wantSource:   "memory_limit",
		},
		{
			name:         "16 GiB host disabled standing limit uses host_memory",
			physical:     16 * ugib,
			cgroup:       0,
			runtimeLimit: noRuntimeLimit,
			raiseAllowed: false,
			wantBytes:    2 * gib,
			wantSource:   "host_memory",
		},
		{
			name:         "64 GiB host disabled standing limit uses host_memory",
			physical:     64 * ugib,
			cgroup:       0,
			runtimeLimit: noRuntimeLimit,
			raiseAllowed: false,
			wantBytes:    2 * gib,
			wantSource:   "host_memory",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotBytes, gotSource := daemonShadowBudgetFor(tc.physical, tc.cgroup, tc.runtimeLimit, tc.raiseAllowed)
			if gotBytes != tc.wantBytes || gotSource != tc.wantSource {
				t.Fatalf("daemonShadowBudgetFor(%d, %d, %d, %v) = (%d, %q), want (%d, %q)",
					tc.physical, tc.cgroup, tc.runtimeLimit, tc.raiseAllowed,
					gotBytes, gotSource, tc.wantBytes, tc.wantSource)
			}
		})
	}

	budget16, source16 := daemonShadowBudgetFor(16*ugib, 0, 4*gib, true)
	if budget16 != daemonShadowBudgetCeil || source16 != "host_memory" {
		t.Fatalf("16 GiB host budget = (%d, %q), want (%d, %q)", budget16, source16, daemonShadowBudgetCeil, "host_memory")
	}

	largeChangeWeight := shadowAdmissionWeight(8320, 20*mib)
	if largeChangeWeight > budget16 {
		t.Fatalf("PR F3 large_change weight %d exceeds 16 GiB daemon shadow budget %d", largeChangeWeight, budget16)
	}

	upstreamWeight := shadowAdmissionWeight(9000, 40*mib)
	if upstreamWeight > budget16 {
		t.Fatalf("9,000-file repo weight %d exceeds 16 GiB daemon shadow budget %d", upstreamWeight, budget16)
	}

	priorLargeCWeight := shadowAdmissionWeight(35_000, 0)
	if priorLargeCWeight <= daemonShadowBudgetCeil {
		t.Fatalf("35k-file repo weight %d must still exceed daemonShadowBudgetCeil %d", priorLargeCWeight, daemonShadowBudgetCeil)
	}

	if daemonShadowBudgetCeil+indexMemoryAdmissionRepoOverhead >= defaultIndexMemoryAdmissionBytes {
		t.Fatalf("daemonShadowBudgetCeil (%d) + repoOverhead (%d) must stay below defaultIndexMemoryAdmissionBytes (%d)",
			daemonShadowBudgetCeil, indexMemoryAdmissionRepoOverhead, defaultIndexMemoryAdmissionBytes)
	}
	if headroom := defaultIndexMemoryAdmissionBytes - (daemonShadowBudgetCeil + indexMemoryAdmissionRepoOverhead); headroom < 960*mib {
		t.Fatalf("interactive index memory headroom = %d bytes, want >= %d (960 MiB)", headroom, 960*mib)
	}
}

func TestResolveDaemonShadowBudgetEnvPrecedence(t *testing.T) {
	const (
		gib  = int64(1) << 30
		ugib = uint64(1) << 30
	)
	wantFallbackBytes, wantFallbackSource := daemonShadowBudgetFor(16*ugib, 0, 4*gib, true)

	tests := []struct {
		name       string
		envRaw     string
		wantBytes  int64
		wantSource string
		wantWarn   bool
	}{
		{
			name:       "zero disables shadows verbatim",
			envRaw:     "0",
			wantBytes:  0,
			wantSource: "env",
			wantWarn:   false,
		},
		{
			name:       "small positive byte count wins verbatim",
			envRaw:     "12345",
			wantBytes:  12345,
			wantSource: "env",
			wantWarn:   false,
		},
		{
			name:       "padded 3 GiB byte count wins verbatim",
			envRaw:     " 3221225472 ",
			wantBytes:  3 * gib,
			wantSource: "env",
			wantWarn:   false,
		},
		{
			name:       "negative warns and falls through",
			envRaw:     "-1",
			wantBytes:  wantFallbackBytes,
			wantSource: wantFallbackSource,
			wantWarn:   true,
		},
		{
			name:       "human unit suffix warns and falls through",
			envRaw:     "2GiB",
			wantBytes:  wantFallbackBytes,
			wantSource: wantFallbackSource,
			wantWarn:   true,
		},
		{
			name:       "non-numeric warns and falls through",
			envRaw:     "bogus",
			wantBytes:  wantFallbackBytes,
			wantSource: wantFallbackSource,
			wantWarn:   true,
		},
		{
			name:       "whitespace-only treated as unset without warning",
			envRaw:     "   ",
			wantBytes:  wantFallbackBytes,
			wantSource: wantFallbackSource,
			wantWarn:   false,
		},
		{
			name:       "empty string treated as unset without warning",
			envRaw:     "",
			wantBytes:  wantFallbackBytes,
			wantSource: wantFallbackSource,
			wantWarn:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveDaemonShadowBudget(tc.envRaw, 16*ugib, 0, 4*gib, true)
			if got.Bytes != tc.wantBytes || got.Source != tc.wantSource {
				t.Fatalf("resolveDaemonShadowBudget(%q) = {Bytes:%d, Source:%q, Warn:%q}, want {Bytes:%d, Source:%q}",
					tc.envRaw, got.Bytes, got.Source, got.Warn, tc.wantBytes, tc.wantSource)
			}
			if (got.Warn != "") != tc.wantWarn {
				t.Fatalf("resolveDaemonShadowBudget(%q).Warn = %q, wantWarn=%v", tc.envRaw, got.Warn, tc.wantWarn)
			}
		})
	}
}
