package indexer

import (
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/platform"
)

// DaemonShadowBudgetResolution is the resolved daemon shadow admission budget:
// the byte capacity to install (0 disables shadows), where it came from
// ("env" | "host_memory" | "memory_limit" | "default"), and an optional warning
// when GORTEX_SHADOW_BUDGET_BYTES was malformed and ignored.
type DaemonShadowBudgetResolution struct {
	Bytes  int64
	Source string
	Warn   string
}

// ResolveDaemonShadowBudget computes the daemon's process-wide shadow budget
// from GORTEX_SHADOW_BUDGET_BYTES (highest priority, honored verbatim including
// 0), host physical RAM, cgroup memory limit, the installed Go runtime memory
// limit, and whether cold-index GC tuning is allowed to raise above the
// standing limit (ColdIndexMemoryLimitRaiseAllowed). Call after
// applyStandingMemoryLimit at daemon boot.
func ResolveDaemonShadowBudget() DaemonShadowBudgetResolution {
	return resolveDaemonShadowBudget(
		os.Getenv("GORTEX_SHADOW_BUDGET_BYTES"),
		platform.HostPhysicalMemoryBytes(),
		cgroupMemoryLimit(),
		debug.SetMemoryLimit(-1),
		ColdIndexMemoryLimitRaiseAllowed(),
	)
}

func resolveDaemonShadowBudget(
	envRaw string,
	physical, cgroupLimit uint64,
	runtimeLimit int64,
	coldIndexRaiseAllowed bool,
) DaemonShadowBudgetResolution {
	var warn string
	if trimmed := strings.TrimSpace(envRaw); trimmed != "" {
		value, err := strconv.ParseInt(trimmed, 10, 64)
		if err == nil && value >= 0 {
			return DaemonShadowBudgetResolution{
				Bytes:  value,
				Source: "env",
			}
		}
		warn = fmt.Sprintf("invalid GORTEX_SHADOW_BUDGET_BYTES %q: expected non-negative integer bytes", envRaw)
	}
	bytes, source := daemonShadowBudgetFor(physical, cgroupLimit, runtimeLimit, coldIndexRaiseAllowed)
	return DaemonShadowBudgetResolution{
		Bytes:  bytes,
		Source: source,
		Warn:   warn,
	}
}

func effectiveMachineMemory(physical, cgroupLimit uint64) uint64 {
	var effective uint64
	if physical > 0 && physical <= maxPlausibleMemoryBytes {
		effective = physical
	}
	if cgroupLimit > 0 && cgroupLimit <= maxPlausibleMemoryBytes && (effective == 0 || cgroupLimit < effective) {
		effective = cgroupLimit
	}
	return effective
}

func daemonShadowBudgetFor(
	physical, cgroupLimit uint64,
	runtimeLimit int64,
	coldIndexRaiseAllowed bool,
) (int64, string) {
	machine := effectiveMachineMemory(physical, cgroupLimit)
	windowBudget := machine / budgetDivisor
	hasFiniteRuntime := runtimeLimit > 0 && runtimeLimit < math.MaxInt64

	var (
		activeMem uint64
		source    string
	)
	switch {
	case windowBudget > 0 && (coldIndexRaiseAllowed || !hasFiniteRuntime):
		activeMem = windowBudget
		source = "host_memory"
	case windowBudget > 0 && hasFiniteRuntime:
		if uint64(runtimeLimit) <= windowBudget {
			activeMem = uint64(runtimeLimit)
			source = "memory_limit"
		} else {
			activeMem = windowBudget
			source = "host_memory"
		}
	case hasFiniteRuntime:
		activeMem = uint64(runtimeLimit)
		source = "memory_limit"
	default:
		return defaultShadowProcessBudgetBytes, "default"
	}

	share := activeMem / daemonShadowBudgetFraction
	if share < uint64(defaultShadowProcessBudgetBytes) {
		return defaultShadowProcessBudgetBytes, source
	}
	if share > uint64(daemonShadowBudgetCeil) {
		return daemonShadowBudgetCeil, source
	}
	return int64(share), source
}
