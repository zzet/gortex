package indexer

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Only stable accepted facts use the batched path. Pending/deleted rows and
// policy conversions keep the original point admission, including write-window,
// generated-file and stuck-repair checks. Facts retain no receipt payload.
type contractCaptureReceiptFact struct {
	source   string
	excluded bool
	opaque   bool
}

func contractCaptureReceiptFacts(ctx context.Context, options ContractFollowupCaptureOptions, handles map[string][]*store_sqlite.Store, files map[string]ContractFollowupFile) (map[string]contractCaptureReceiptFact, error) {
	facts := make(map[string]contractCaptureReceiptFact)
	if options.selectedInputs == nil {
		return facts, nil
	}
	blocked := make(map[string]bool)
	byRepo := make(map[string][]string)
	for path, file := range files {
		byRepo[file.RepoPrefix] = append(byRepo[file.RepoPrefix], path)
	}
	for repo, paths := range byRepo {
		repoHandles := handles[repo]
		for i := len(repoHandles) - 1; i >= 0; i-- {
			handle := repoHandles[i]
			for _, witness := range options.selectedInputs.Witnesses {
				if witness.GenerationID != handle.ViewGeneration() || witness.State.RepoPrefix != repo {
					continue
				}
				var unresolved []string
				for _, path := range paths {
					if _, resolved := facts[path]; !resolved && !blocked[path] {
						unresolved = append(unresolved, path)
					}
				}
				if len(unresolved) == 0 {
					continue
				}
				actor := witness.State.CheckoutID
				found := 0
				err := handle.VisitContractBoundaryReceiptsContext(ctx, repo, actor, unresolved, func(row graph.ContractBoundaryReceipt) error {
					found++
					if row.Version != contractBoundaryReceiptVersion {
						return nil
					}
					if row.Accepted && contractReceiptIsFailureEnvelope(&row) {
						facts[row.FilePath] = contractCaptureReceiptFact{excluded: true}
						return nil
					}
					// Do not resolve below a row whose original admission must run.
					blocked[row.FilePath] = true
					if !row.Accepted || row.Deleted {
						return nil
					}
					prior, known, err := contractCorePriorReceipt(&row, true)
					if err != nil {
						return nil // original point path retains its error semantics
					}
					policy, opaque := "", false
					if known && prior != nil {
						policy = prior.Policy
					} else if markerPolicy, overflow := contractReceiptOverflowPolicy(&row); overflow {
						policy, opaque = markerPolicy, true
					}
					if policy != "" && policy == files[row.FilePath].Policy {
						facts[row.FilePath] = contractCaptureReceiptFact{source: row.SourceFingerprint, opaque: opaque}
					}
					return nil
				})
				if err != nil {
					return nil, err
				}
				if found < len(unresolved) {
					// Point misses validate this header even though capture does not
					// consume known-empty. Preserve corrupt/header read errors, once
					// per chunk instead of up to twice for every missing path.
					if _, err := handle.ContractBoundaryReceiptBaselineContext(ctx, repo, actor); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return facts, ctx.Err()
}

// contractMissingReceipts is the refusal of a capture whose census holds files
// without a usable boundary receipt. repos names their repositories, for the
// scheduler to ask for the rebuild of their receipts.
type contractMissingReceipts struct {
	error
	repos []string
}

func (e *contractMissingReceipts) Unwrap() error { return e.error }

// contractMissingReceiptsError refuses a capture whose census holds files
// without a usable boundary receipt. It counts them and explains one, so the
// log names a repository and a file to look at; it never lists them.
func contractMissingReceiptsError(ctx context.Context, store *store_sqlite.Store, witnesses []graph.ContractInputWitness, files []ContractFollowupFile) error {
	var example ContractFollowupFile
	missing, repos, affected := 0, make(map[string]bool), make(map[string]bool)
	for _, file := range files {
		repos[file.RepoPrefix] = true
		if file.SourceFingerprint != "" {
			continue
		}
		if missing == 0 {
			example = file
		}
		missing++
		affected[file.RepoPrefix] = true
	}
	return &contractMissingReceipts{repos: slices.Sorted(maps.Keys(affected)), error: fmt.Errorf("%w: %d of %d files in %d of %d repositories have no usable boundary receipt, for example %q in repository %q: %s",
		graph.ErrContractProjectionIncomplete, missing, len(files), len(affected), len(repos), example.Path, example.RepoPrefix,
		contractMissingReceiptReason(ctx, store, witnesses, example.RepoPrefix, example.Path))}
}

// contractMissingReceiptReason says why the census did not use a receipt for
// one file. It reads that file's rows in the generations the census selected.
func contractMissingReceiptReason(ctx context.Context, store *store_sqlite.Store, witnesses []graph.ContractInputWitness, repo, path string) string {
	baselineVersion := ""
	for _, w := range witnesses {
		if w.State.RepoPrefix != repo {
			continue
		}
		handle := store.AtGeneration(w.GenerationID)
		row, _, err := handle.ContractBoundaryReceiptContext(ctx, repo, w.State.CheckoutID, path)
		if err != nil {
			return fmt.Sprintf("its receipt cannot be read: %v", err)
		}
		if row != nil {
			return fmt.Sprintf("its receipt has version %q, this release reads %q", row.Version, contractBoundaryReceiptVersion)
		}
		baseline, err := handle.ContractBoundaryReceiptBaselineContext(ctx, repo, w.State.CheckoutID)
		if err != nil {
			return fmt.Sprintf("the receipt baseline of its repository cannot be read: %v", err)
		}
		if baseline != nil && baselineVersion == "" {
			baselineVersion = baseline.Version
		}
	}
	switch baselineVersion {
	case contractBoundaryReceiptVersion:
		return "it has no receipt although the receipt baseline of its repository is current; the file may be gone from the disk"
	case "":
		return "it has no receipt and its repository has no receipt baseline"
	default:
		return fmt.Sprintf("it has no receipt and the receipt baseline of its repository has version %q, this release reads %q", baselineVersion, contractBoundaryReceiptVersion)
	}
}
