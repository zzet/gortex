package indexer

import (
	"math"
	"os"
	"runtime/debug"
	"strconv"

	"github.com/zzet/gortex/internal/platform"
)

// oneShotShadowBudgetFraction caps a one-shot index's in-memory shadow at this
// fraction of physical memory. The shadow's charge already over-estimates its
// resident size (2x input bytes + 128 KiB per file), and a one-shot process
// holds nothing else of comparable size.
const oneShotShadowBudgetFraction = 4 // 25%

// OneShotShadowBudgetBytes sizes the in-memory shadow budget for a process
// that indexes exactly one repository and exits — `gortex init`.
//
// The daemon's process-wide shadow budget is bounded to [1 GiB, 2 GiB]
// (daemonShadowBudgetCeil) alongside its resident SQLite working set. Applied
// to a one-shot index that ceiling still refuses the shadow to larger
// repositories and sends them down the direct-to-disk path, which writes every
// row through live indexes and resolves against SQLite — minutes where the
// shadow takes seconds (#1746). One-shot `gortex init` therefore takes an
// uncapped quarter of effective memory instead.
//
// The budget is a quarter of the memory the process may actually use — the
// smallest of physical RAM, a cgroup memory limit and the Go runtime's memory
// limit (GOMEMLIMIT) — and never below the daemon default.
// GORTEX_SHADOW_BUDGET_BYTES still wins when set to a valid value, including
// 0, which disables the shadow.
func OneShotShadowBudgetBytes() int64 {
	if raw := os.Getenv("GORTEX_SHADOW_BUDGET_BYTES"); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value >= 0 {
			return value
		}
	}
	return oneShotShadowBudgetFor(platform.HostPhysicalMemoryBytes(), cgroupMemoryLimit(), debug.SetMemoryLimit(-1))
}

// oneShotShadowBudgetFor takes the host's physical memory, the cgroup memory
// limit (0 = none) and the runtime memory limit (math.MaxInt64 = none).
func oneShotShadowBudgetFor(physical, cgroupLimit uint64, runtimeLimit int64) int64 {
	effective := physical
	if cgroupLimit > 0 && cgroupLimit <= maxPlausibleMemoryBytes && (effective == 0 || cgroupLimit < effective) {
		effective = cgroupLimit
	}
	if runtimeLimit > 0 && runtimeLimit < math.MaxInt64 && (effective == 0 || uint64(runtimeLimit) < effective) {
		effective = uint64(runtimeLimit)
	}
	budget := defaultShadowProcessBudgetBytes
	if effective == 0 {
		return budget
	}
	share := effective / oneShotShadowBudgetFraction
	if share > math.MaxInt64 {
		share = math.MaxInt64
	}
	if int64(share) > budget {
		budget = int64(share)
	}
	return budget
}

// ConfigureOneShotIndex prepares this Indexer for a process that indexes one
// repository into a store of its own and exits (gortex init):
//
//   - it gets its own single-slot shadow admission gate of shadowBudget bytes
//     instead of the process-wide gate (see OneShotShadowBudgetBytes);
//   - a cold build that takes the direct-to-disk path refreshes the store's
//     planner statistics in full before resolving, instead of within the
//     bounded per-boundary budget a daemon uses so edits are never stalled.
//
// Only a process that runs one Indexer at a time may use it: the gate no
// longer coordinates with any other Indexer. Call it before IndexCtx.
func (idx *Indexer) ConfigureOneShotIndex(shadowBudget int64) {
	idx.shadowAdmission = newShadowAdmissionBudget(shadowBudget, 1)
	idx.oneShot = true
}
