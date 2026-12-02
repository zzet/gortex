package indexer

import (
	"os"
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
// The process-wide default (1 GiB) is sized for a daemon that may index many
// repositories at once next to its resident SQLite working set. Applied to a
// one-shot index it refuses the shadow to any repository past about 8,000
// files (1 GiB / 128 KiB per file) and sends it down the direct-to-disk path,
// which writes every row through live indexes and resolves against SQLite —
// minutes where the shadow takes seconds (#1746).
//
// The budget is a quarter of physical memory, never below the daemon default.
// GORTEX_SHADOW_BUDGET_BYTES still wins when set to a valid value, including
// 0, which disables the shadow.
func OneShotShadowBudgetBytes() int64 {
	if raw := os.Getenv("GORTEX_SHADOW_BUDGET_BYTES"); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil && value >= 0 {
			return value
		}
	}
	return oneShotShadowBudgetFor(platform.HostPhysicalMemoryBytes())
}

func oneShotShadowBudgetFor(physical uint64) int64 {
	budget := defaultShadowProcessBudgetBytes
	if physical == 0 {
		return budget
	}
	const maxInt64 = uint64(^uint64(0) >> 1)
	share := physical / oneShotShadowBudgetFraction
	if share > maxInt64 {
		share = maxInt64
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
