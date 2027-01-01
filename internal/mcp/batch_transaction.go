package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/query"
)

const batchTransactionVersion = 1

type plannedBatchEdit struct {
	edit            batchEditItem
	op              string
	order           int
	file            string
	absPath         string
	destination     string
	destinationPath string
	idx             int
	node            *graph.Node
	err             string
	// pendingReceipt is the publication of an earlier edit that err waits for.
	pendingReceipt string
}

// batchSymbolPendingMessage says how to retry a batch that was refused because
// an earlier edit of a target's file is still publishing. An aborted batch is
// replayed, not run again, under its own transaction_id.
func batchSymbolPendingMessage(symbolID string) string {
	return "cannot resolve " + symbolID + " yet: wait for the earlier edit of its file to publish, then send the batch again with a new transaction_id"
}

type batchFileBuffer struct {
	absPath      string
	relPath      string
	mode         os.FileMode // permission bits preserved when writing replacement files
	fileMode     os.FileMode // complete mode retained for symlink and regular-file checks
	followedInfo os.FileInfo // identity behind a symlink leaf, so a link and its target are one file
	physicalID   physicalBatchID
	original     []byte
	content      []byte
	existsBefore bool
	existsAfter  bool
	existenceSet bool
	origin       *batchFileBuffer // first existing file a moved buffer's content came from
}

type batchTransactionFile struct {
	Path              string      `json:"path"`
	RelativePath      string      `json:"relative_path,omitempty"`
	Mode              os.FileMode `json:"mode"`
	BeforeSHA256      string      `json:"before_sha256,omitempty"`
	AfterSHA256       string      `json:"after_sha256,omitempty"`
	BeforeAbsent      bool        `json:"before_absent,omitempty"`
	AfterAbsent       bool        `json:"after_absent,omitempty"`
	Backup            string      `json:"backup,omitempty"`
	ReindexReceipt    string      `json:"reindex_receipt,omitempty"`
	ReindexGeneration uint64      `json:"reindex_generation,omitempty"`
	// OnDisk is recorded only for a conflict, where nothing else says whether
	// this file was written: "new", "original" or "unknown".
	OnDisk string `json:"on_disk,omitempty"`
}

// batchParseGateFile is one file's overridden parse-gate verdict, in the
// shape parseGateInfo gives edit_file.
type batchParseGateFile struct {
	Path         string `json:"path"`
	Language     string `json:"language"`
	OldErrors    int    `json:"old_errors"`
	NewErrors    int    `json:"new_errors"`
	Blocked      bool   `json:"blocked"`
	BecameBinary bool   `json:"became_binary,omitempty"`
	Overridden   bool   `json:"overridden"`
}

type batchTransactionReceipt struct {
	AckMode            string                 `json:"ack_mode,omitempty"`
	Version            int                    `json:"version"`
	CheckoutGeneration int64                  `json:"checkout_generation,omitempty"`
	HeadRef            string                 `json:"checkout_head_ref,omitempty"`
	HeadCommit         string                 `json:"checkout_head_commit,omitempty"`
	HeadTree           string                 `json:"checkout_head_tree,omitempty"`
	CheckoutID         string                 `json:"checkout_id,omitempty"`
	Incarnation        string                 `json:"checkout_incarnation,omitempty"`
	CheckoutRoot       string                 `json:"checkout_root,omitempty"`
	RootIdentity       string                 `json:"checkout_root_identity,omitempty"`
	TransactionID      string                 `json:"transaction_id"`
	Fingerprint        string                 `json:"fingerprint"`
	Status             string                 `json:"status"`
	DiskStatus         string                 `json:"disk_status"`
	GraphStatus        string                 `json:"graph_status"`
	Error              string                 `json:"error,omitempty"`
	Results            []batchEditResult      `json:"results,omitempty"`
	Summary            map[string]int         `json:"summary,omitempty"`
	Files              []batchTransactionFile `json:"files,omitempty"`
	StartedAt          time.Time              `json:"started_at"`
	CompletedAt        *time.Time             `json:"completed_at,omitempty"`
	Recovered          bool                   `json:"recovered,omitempty"`
	// ParseGate lists the files allow_parse_errors let through with new
	// parse errors, as edit_file reports its override.
	ParseGate []batchParseGateFile `json:"parse_gate,omitempty"`
	// Read-only verdict; not part of the durable journal or the replay decision.
	admissionRefused bool
}

type batchTransactionState struct {
	// Only the executing owner, then recoveryMu, advances this proof. After
	// commitment it is immutable, including during graph settlement.
	physical      *physicalBatchJournal
	stagesCleaned atomic.Bool
	fingerprint   string
	done          chan struct{}
	doneOnce      sync.Once
	graphMu       sync.Mutex
	recoveryMu    sync.Mutex
	mu            sync.RWMutex
	receipt       batchTransactionReceipt
	// Lazily observed by change.detect when the ACK precedes admission.
	admission chan struct{}
	// A scalar reference only: the bounded mutation ledger owns timing data.
	// This is neither durable journal metadata nor a pointer to an RPC history.
	acknowledgementReceipt string
	// Set when the batch was refused before its first write and forgotten: the
	// answer for a request that already holds this state. A later one finds
	// neither state nor journal and runs as a new batch.
	refused error
	// Scalar only; never persisted or reconstructed from durable journal state.
	projectionCommitSeq uint64
	// After the ACK closes done, publication may still have a live settler or
	// an explicit replay re-admitting its missing tickets.
	publicationOwners atomic.Int32
}

// cloneBatchReceipt returns a receipt that shares no slice or map storage with
// the original. Both state boundaries copy through it, so a published receipt is
// owned solely by the state: a publisher stays free to keep mutating its own
// copy — runBatchTransaction stamps Results[i].Status = "applied" in place after
// publishing "prepared" — without writing into memory a concurrent reader holds.
func cloneBatchReceipt(receipt batchTransactionReceipt) batchTransactionReceipt {
	clone := receipt
	clone.Results = append([]batchEditResult(nil), receipt.Results...)
	clone.Files = append([]batchTransactionFile(nil), receipt.Files...)
	clone.ParseGate = append([]batchParseGateFile(nil), receipt.ParseGate...)
	if receipt.Summary != nil {
		clone.Summary = make(map[string]int, len(receipt.Summary))
		for key, value := range receipt.Summary {
			clone.Summary[key] = value
		}
	}
	if receipt.CompletedAt != nil {
		completedAt := *receipt.CompletedAt
		clone.CompletedAt = &completedAt
	}
	return clone
}

func (state *batchTransactionState) snapshot() batchTransactionReceipt {
	state.mu.RLock()
	defer state.mu.RUnlock()
	return cloneBatchReceipt(state.receipt)
}

func (state *batchTransactionState) publish(receipt batchTransactionReceipt, terminal bool) {
	// Copy before taking the lock: the clone reads only the publisher's own
	// storage, and the state must not retain a slice the publisher still holds.
	stored := cloneBatchReceipt(receipt)
	state.mu.Lock()
	state.receipt = stored
	if state.admission != nil {
		close(state.admission)
		state.admission = nil
	}
	state.mu.Unlock()
	if terminal {
		state.doneOnce.Do(func() { close(state.done) })
	}
}

// refusal must be read after the snapshot it qualifies.
func (state *batchTransactionState) refusal() error {
	state.mu.RLock()
	defer state.mu.RUnlock()
	return state.refused
}

func (state *batchTransactionState) ownsPublication() bool {
	select {
	case <-state.done:
		return state.publicationOwners.Load() != 0
	default:
		return true
	}
}

func batchEditFingerprint(edits []batchEditItem) string {
	payload, _ := json.Marshal(edits)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func normalizeBatchTransactionID(requested string) (string, error) {
	id := strings.TrimSpace(requested)
	if id == "" {
		// Payload-derived IDs collide across repositories, worktrees, and later
		// intentional repetitions of the same edit. Idempotency therefore uses
		// an explicit caller key; ordinary calls receive a unique receipt ID.
		var nonce [12]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", fmt.Errorf("generate transaction_id: %w", err)
		}
		return "batch-" + hex.EncodeToString(nonce[:]), nil
	}
	return id, validateBatchTransactionID(id)
}

func validateBatchTransactionID(id string) error {
	if len(id) > 200 {
		return fmt.Errorf("transaction_id exceeds 200 characters")
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("transaction_id contains control characters")
		}
	}
	return nil
}

func batchSummary(results []batchEditResult) map[string]int {
	summary := map[string]int{"applied": 0, "failed": 0, "skipped": 0, "total": len(results)}
	for _, result := range results {
		switch result.Status {
		case "applied":
			summary["applied"]++
		case "failed":
			summary["failed"]++
		case "skipped":
			summary["skipped"]++
		}
	}
	return summary
}

func batchFailureResults(plans []plannedBatchEdit, failedAt int, message string) []batchEditResult {
	results := make([]batchEditResult, len(plans))
	for i, plan := range plans {
		result := batchEditResult{Op: plan.op, SymbolID: plan.edit.SymbolID, FilePath: plan.file, DestinationPath: plan.destination, Status: "skipped"}
		if i == failedAt {
			result.Status = "failed"
			result.Error = message
			if plan.pendingReceipt != "" {
				result.ErrorCode, result.Retriable, result.ReindexReceipt = ErrCodeSymbolEditPending, true, plan.pendingReceipt
			}
		}
		results[i] = result
	}
	return results
}

func markBatchCommitFailure(results []batchEditResult, failedPath, message string) []batchEditResult {
	marked := append([]batchEditResult(nil), results...)
	for i := range marked {
		marked[i].Status = "skipped"
		marked[i].Error = ""
		if marked[i].FilePath == failedPath || marked[i].DestinationPath == failedPath {
			marked[i].Status = "failed"
			marked[i].Error = message
		}
	}
	return marked
}

// isBatchLifecycleOp reports whether an op owns a whole file rather than a
// fragment of one. The plan, the transaction, and the dry-run preflight all
// branch on it, so it is spelled once.
func isBatchLifecycleOp(op string) bool { return op == "move_file" || op == "delete_file" }

func (s *Server) planBatchTransaction(ctx context.Context, edits []batchEditItem, resolvePaths bool) []plannedBatchEdit {
	plans := make([]plannedBatchEdit, 0, len(edits))
	var walk gitMetadataWalk
	physical := physicalEditRequestView(ctx)
	resolveText := s.resolveFilePath
	if physical != nil {
		resolveText = s.resolvePhysicalBatchPath
	}
	for i, edit := range edits {
		plan := plannedBatchEdit{edit: edit, op: edit.kind(), idx: i, order: 50}
		switch plan.op {
		case "edit_file":
			plan.order = 1000
			plan.file = edit.Path
			switch {
			case edit.Path == "":
				plan.err = "edit_file op requires path"
			case edit.OldString == edit.NewString:
				plan.err = "old_string and new_string are identical"
			default:
				absPath, relPath, err := resolveText(ctx, edit.Path)
				if err == nil {
					err = guardGitMetadataMutationWalk(ctx, absPath, &walk)
				}
				if err != nil {
					plan.err = err.Error()
				} else {
					plan.absPath, plan.file = absPath, relPath
				}
			}
		case "move_file":
			plan.order = 2000
			plan.file, plan.destination = edit.SourcePath, edit.DestinationPath
			switch {
			case edit.SourcePath == "":
				plan.err = "move_file op requires source"
			case edit.DestinationPath == "":
				plan.err = "move_file op requires destination"
			case !validBatchExpectedSHA256(edit.ExpectedSHA256):
				plan.err = "expected_sha256 must be exactly 64 hexadecimal characters"
			default:
				sourcePath, sourceRel, err := s.resolveFilePath(ctx, edit.SourcePath)
				if err == nil {
					err = guardGitMetadataMutationWalk(ctx, sourcePath, &walk)
				}
				if err != nil {
					plan.err = err.Error()
					break
				}
				destinationPath, destinationRel, err := s.resolveFilePath(ctx, edit.DestinationPath)
				if err == nil {
					err = guardGitMetadataMutationWalk(ctx, destinationPath, &walk)
				}
				if err != nil {
					plan.err = err.Error()
					break
				}
				if sourcePath == destinationPath {
					plan.err = "move_file source and destination resolve to the same path"
					break
				}
				plan.absPath, plan.file = sourcePath, sourceRel
				plan.destinationPath, plan.destination = destinationPath, destinationRel
			}
		case "delete_file":
			plan.order = 2000
			plan.file = edit.Path
			switch {
			case edit.Path == "":
				plan.err = "delete_file op requires path"
			case !validBatchExpectedSHA256(edit.ExpectedSHA256):
				plan.err = "expected_sha256 must be exactly 64 hexadecimal characters"
			default:
				absPath, relPath, err := s.resolveFilePath(ctx, edit.Path)
				if err == nil {
					err = guardGitMetadataMutationWalk(ctx, absPath, &walk)
				}
				if err != nil {
					plan.err = err.Error()
				} else {
					plan.absPath, plan.file = absPath, relPath
				}
			}
		case "edit_symbol":
			switch {
			case edit.SymbolID == "":
				plan.err = "edit_symbol op requires id"
			case edit.OldSource == edit.NewSource:
				plan.err = "old_source and new_source are identical"
			default:
				plan.edit.SymbolID, plan.node = s.lookupSymbolID(ctx, edit.SymbolID)
				if plan.node == nil {
					var waitErr error
					plan.node, plan.pendingReceipt, waitErr = s.pendingSymbolTarget(ctx, plan.edit.SymbolID)
					if waitErr != nil {
						plan.err = mutationLockError("edit", waitErr)
						break
					}
					if plan.pendingReceipt != "" {
						plan.err = batchSymbolPendingMessage(plan.edit.SymbolID)
						break
					}
				}
				if plan.node == nil {
					plan.err = "symbol not found: " + plan.edit.SymbolID + requestedIDNote(edit.SymbolID, plan.edit.SymbolID) + s.ownFolderSymbolNote(ctx, edit.SymbolID)
					break
				}
				if err := s.folderSymbolRefusal(ctx, edit.SymbolID, plan.node.ID); err != nil {
					plan.err = err.Error()
					break
				}
				plan.edit.SymbolID = plan.node.ID
				plan.file = plan.node.FilePath
				if plan.node.StartLine == 0 || plan.node.EndLine == 0 {
					plan.err = externalRefusal(plan.node, edit.SymbolID, "symbol has no line range")
					break
				}
				if resolvePaths {
					absPath, err := s.resolveNodePath(ctx, plan.node)
					if err != nil {
						plan.err = err.Error()
						break
					}
					// Caller paths are confined by resolveFilePath; a graph-resolved
					// path is not, and must be refused here, before the commit
					// boundary, when its file has been swapped for an outward link.
					if err := s.guardSymlinkWithinRepo(ctx, absPath); err != nil {
						plan.err = err.Error()
						break
					}
					plan.absPath = absPath
				}
				switch plan.node.Kind {
				case graph.KindInterface, graph.KindType:
					plan.order = 0
				case graph.KindFunction, graph.KindMethod:
					plan.order = 20
				}
			}
		default:
			plan.err = fmt.Sprintf("unsupported batch edit op %q", plan.op)
		}
		if plan.err == "" {
			for _, path := range []string{plan.absPath, plan.destinationPath} {
				if path != "" {
					if err := guardCheckoutMutationPath(ctx, path); err != nil {
						plan.err = err.Error()
						break
					}
				}
			}
		}
		plans = append(plans, plan)
	}

	if physical != nil {
		orderPhysicalBatchPlans(plans)
		return plans
	}

	// A lifecycle operation owns the complete path state. Reject overlap with
	// any other operation rather than assigning surprising sequential semantics
	// to move/delete chains. Multiple content edits to one file remain supported.
	type pathOwner struct {
		index     int
		lifecycle bool
	}
	owners := make(map[string]pathOwner)
	for i := range plans {
		lifecycle := isBatchLifecycleOp(plans[i].op)
		for _, path := range []string{plans[i].absPath, plans[i].destinationPath} {
			if path == "" {
				continue
			}
			if owner, exists := owners[path]; exists && (owner.lifecycle || lifecycle) {
				plans[i].err = fmt.Sprintf("file lifecycle operation overlaps batch item %d", plans[owner.index].idx+1)
				break
			}
			owners[path] = pathOwner{index: i, lifecycle: lifecycle}
		}
	}

	// Preserve the established definitions-before-callers behavior without
	// performing graph work while disk locks are held.
	for i := range plans {
		if plans[i].node == nil || (plans[i].node.Kind != graph.KindFunction && plans[i].node.Kind != graph.KindMethod) {
			continue
		}
		callers := s.engineFor(ctx).GetCallers(plans[i].edit.SymbolID, query.QueryOptions{Depth: 1, Limit: 100, Detail: "brief"})
		for _, caller := range callers.Nodes {
			for j := range plans {
				if caller.ID == plans[j].edit.SymbolID && plans[j].edit.SymbolID != plans[i].edit.SymbolID {
					plans[i].order = 10
					break
				}
			}
		}
	}

	sort.SliceStable(plans, func(i, j int) bool {
		if plans[i].order != plans[j].order {
			return plans[i].order < plans[j].order
		}
		if plans[i].file != plans[j].file {
			return plans[i].file < plans[j].file
		}
		return plans[i].idx < plans[j].idx
	})
	return plans
}

func validBatchExpectedSHA256(expected string) bool {
	if expected == "" {
		return true
	}
	decoded, err := hex.DecodeString(expected)
	return err == nil && len(decoded) == sha256.Size
}

// batchCheckoutCandidate is one spelling of a checkout a request may write
// through, with the identity behind it when the spelling exists on disk.
type batchCheckoutCandidate struct {
	spelling string
	identity os.FileInfo
}

// batchLifecycleRoot returns the innermost checkout containing a lifecycle
// path, in the caller's own spelling, plus whether any checkout is known at
// all. A control client with no known roots gets ("", false) and keeps its
// deliberate no-op posture; ("", true) means checkouts are known and none of
// them accounts for this spelling, which the callers refuse rather than skip.
//
// The candidates are every checkout a request can legitimately write through:
// each tracked repository root — linked worktrees included, since they are
// registered under their own prefix like any other repo — the lone indexer's
// root, and the root of a view the request was routed to. Each is registered
// in its own spelling and in its symlink-resolved one, and the match runs in
// two passes.
//
// The first pass is lexical: the longest candidate spelling that contains the
// path wins. It decides every ordinary request, and it is what makes a symlink
// inside a checkout a component of the path rather than a root of its own —
// `repoRoot/self -> repoRoot` is a candidate spelling only after resolution,
// while `repoRoot` itself lexically contains the destination and is the deeper
// answer the guard needs.
//
// The second pass exists for spellings no candidate prefixes: a path that
// resolves some of its symlinks and not others (macOS hands out /var/folders/…
// for a checkout registered as /private/var/…), a case variant of the root on a
// case-insensitive filesystem, or an alias nobody registered. It climbs the
// caller's own ancestors. A real directory is the root when it IS a checkout
// root — os.SameFile with a candidate — and it is taken at once, being the
// deepest such spelling. A symlink ancestor is an alias into a checkout when
// its resolved location lies inside one; it is remembered rather than taken,
// and a later (outer) alias replaces it, so that when only aliases identify the
// checkout the outermost one becomes the root and every link between it and
// the destination stays in the range the callers inspect. A real directory is
// never matched by containment: a subdirectory inside a checkout resolves
// inside it too, and taking one as the root would lift a symlinked parent
// above the inspected range.
func (s *Server) batchLifecycleRoot(ctx context.Context, absPath string) (string, bool) {
	var candidates []batchCheckoutCandidate
	seen := make(map[string]struct{}, 4)
	addSpelling := func(spelling string) {
		spelling = filepath.Clean(spelling)
		if _, dup := seen[spelling]; dup {
			return
		}
		seen[spelling] = struct{}{}
		candidate := batchCheckoutCandidate{spelling: spelling}
		if info, err := os.Stat(spelling); err == nil {
			candidate.identity = info
		}
		candidates = append(candidates, candidate)
	}
	considerRoot := func(candidate string) {
		if candidate == "" {
			return
		}
		addSpelling(candidate)
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			addSpelling(resolved)
		}
	}
	if s.multiIndexer != nil {
		for _, prefix := range s.multiIndexer.RepoPrefixes() {
			if candidate, ok := s.multiIndexer.RepoRoot(prefix); ok {
				considerRoot(candidate)
			}
		}
	}
	if s.indexer != nil {
		considerRoot(s.indexer.RootPath())
	}
	considerRoot(requestViewPathRoot(ctx).root)
	if len(candidates) == 0 {
		return "", false
	}

	cleanPath := filepath.Clean(absPath)
	lexical := ""
	for _, candidate := range candidates {
		if pathContainedIn(cleanPath, candidate.spelling) && len(candidate.spelling) > len(lexical) {
			lexical = candidate.spelling
		}
	}
	if lexical != "" {
		return lexical, true
	}

	isCheckoutRoot := func(ancestor string) bool {
		info, err := os.Stat(ancestor)
		if err != nil {
			return false
		}
		for _, candidate := range candidates {
			if candidate.identity != nil && os.SameFile(info, candidate.identity) {
				return true
			}
		}
		return false
	}
	aliasesCheckout := func(ancestor string) bool {
		resolved, err := filepath.EvalSymlinks(ancestor)
		if err != nil {
			return false
		}
		resolved = filepath.Clean(resolved)
		for _, candidate := range candidates {
			if pathContainedIn(resolved, candidate.spelling) {
				return true
			}
		}
		return false
	}
	// Start at the parent: a lifecycle destination is allowed not to exist, so
	// the path itself has no spelling to resolve.
	symlinked := ""
	for ancestor := filepath.Dir(cleanPath); ; {
		info, err := os.Lstat(ancestor)
		switch {
		case err != nil:
		case info.Mode()&os.ModeSymlink != 0:
			if aliasesCheckout(ancestor) {
				symlinked = ancestor
			}
		case isCheckoutRoot(ancestor):
			return ancestor, true
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return symlinked, true
		}
		ancestor = parent
	}
}

// guardBatchLifecycleDestination inspects every component of a move destination
// strictly below the checkout root batchLifecycleRoot selects, Lstat-ing each
// and refusing the destination when one is a symlink. The root itself is not
// inspected, which is what keeps a checkout under a symlinked system prefix
// valid. A symlink can be the root only when it is a registered spelling of a
// checkout or an alias that resolves into one; the write then still lands
// inside that checkout, and every component below the alias is inspected.
// General file resolution permits in-repo symlinks, which is correct for
// reads, but a move destination must not redirect a transaction write through
// either a symlink leaf or a symlinked parent.
func (s *Server) guardBatchLifecycleDestination(ctx context.Context, absPath string) error {
	cleanPath := filepath.Clean(absPath)
	root, known := s.batchLifecycleRoot(ctx, cleanPath)
	if root == "" {
		if !known {
			return nil
		}
		// Path resolution admitted the destination, so its real location is
		// inside some checkout — yet no spelling of one accounts for it.
		// Skipping the walk here would leave whatever redirected the path
		// uninspected, so the destination is refused instead.
		return fmt.Errorf("move destination %s is not spelled under any indexed checkout", cleanPath)
	}

	rel, err := filepath.Rel(root, cleanPath)
	if err != nil {
		return fmt.Errorf("could not inspect move destination %s: %w", cleanPath, err)
	}
	current := root
	for _, component := range strings.Split(rel, string(filepath.Separator)) {
		if component == "" || component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, statErr := os.Lstat(current)
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			return nil
		case statErr != nil:
			return fmt.Errorf("could not inspect move destination %s: %w", current, statErr)
		case pathguard.IsLink(current, info):
			return fmt.Errorf("move destination contains symlink component %s", current)
		}
	}
	return nil
}

// errBatchDestinationExists is the single wording for a lifecycle destination
// that is already taken. Three sites raise it — the dry-run preflight, the
// pre-write create guard, and the plan application — and a dry run only
// predicts the abort it names if all three spell it the same way.
var errBatchDestinationExists = errors.New("destination already exists")

func (s *Server) validateBatchCreateTarget(ctx context.Context, absPath, relPath string) error {
	if err := s.guardBatchLifecycleDestination(ctx, absPath); err != nil {
		return err
	}
	_, err := os.Lstat(absPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("could not stat %s: %w", relPath, err)
	default:
		return errBatchDestinationExists
	}
}

// batchPathBytes is the stat-then-read the transaction performs for one batch
// path: the Lstat result (nil when the path is absent), the bytes behind it,
// and the refusal that aborts the batch when either step fails. The dry-run
// preflight runs the same function over the same fixture, which is what keeps
// a reported conflict spelled exactly like the abort it predicts.
func batchPathBytes(path, relPath string) (os.FileInfo, []byte, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("could not stat %s: %w", relPath, err)
	}
	content, readErr := readRegularFile(path)
	if readErr != nil {
		return info, nil, fmt.Errorf("could not read %s: %w", relPath, readErr)
	}
	return info, content, nil
}

// batchLifecycleSourceRefusal reports why a whole-file lifecycle operation
// cannot take this source, once its bytes have been collected. It is the
// per-operation half of the contract batchPathBytes opens: shared for the same
// reason, so the dry run and the commit refuse in identical words.
func batchLifecycleSourceRefusal(exists bool, fileMode os.FileMode, content []byte, expectedSHA256 string) error {
	switch {
	case !exists:
		return errors.New("source file does not exist")
	case fileMode&os.ModeSymlink != 0:
		return errors.New("source path is a symlink; whole-file lifecycle operations require a regular file")
	case !fileMode.IsRegular():
		return errors.New("source path is not a regular file")
	case expectedSHA256 != "" && !strings.EqualFold(expectedSHA256, digestBatchBytes(content)):
		return errors.New("expected_sha256 does not match complete source bytes")
	}
	return nil
}

func (s *Server) readBatchBuffers(ctx context.Context, plans []plannedBatchEdit, physical *physicalBatchJournal) (map[string]*batchFileBuffer, []string, error) {
	buffers := make(map[string]*batchFileBuffer)
	paths := make([]string, 0)
	add := func(path, relPath string) error {
		if _, exists := buffers[path]; exists {
			return nil
		}
		buffer := &batchFileBuffer{absPath: path, relPath: relPath, mode: 0o644, existenceSet: true}
		if physical != nil {
			if err := s.guardPhysicalBatchPath(ctx, path, nil); err != nil {
				return err
			}
			content, info, id, err := readPhysicalBatchFile(path)
			if err != nil {
				return err
			}
			buffer.physicalID, buffer.followedInfo = id, info
			buffer.fileMode, buffer.mode = info.Mode(), info.Mode().Perm()
			// Text splices return a new slice, never modify the original.
			buffer.original, buffer.content = content, content
			buffer.existsBefore, buffer.existsAfter = true, true
			buffers[path] = buffer
			paths = append(paths, path)
			return nil
		}
		if err := guardCheckoutMutationPath(ctx, path); err != nil {
			return err
		}
		info, content, err := batchPathBytes(path, relPath)
		if err != nil {
			return err
		}
		// A missing path is retained in the transaction snapshot so a move
		// destination can be created and rollback can prove it was absent.
		if info != nil {
			buffer.fileMode = info.Mode()
			buffer.followedInfo = batchFollowedIdentity(path, info)
			// fileMode intentionally describes the path itself for lifecycle
			// type checks, while mode follows symlinks so edit_file preserves
			// the permissions of the content source it is replacing.
			if followed, statErr := os.Stat(path); statErr == nil {
				buffer.mode = followed.Mode().Perm()
			}
			buffer.original = append([]byte(nil), content...)
			buffer.content = append([]byte(nil), content...)
			buffer.existsBefore = true
			buffer.existsAfter = true
		}
		buffers[path] = buffer
		paths = append(paths, path)
		return nil
	}
	for _, plan := range plans {
		if err := add(plan.absPath, plan.file); err != nil {
			return nil, nil, err
		}
		if plan.destinationPath != "" {
			if err := s.guardBatchLifecycleDestination(ctx, plan.destinationPath); err != nil {
				return nil, nil, err
			}
			if err := add(plan.destinationPath, plan.destination); err != nil {
				return nil, nil, err
			}
		}
	}
	sort.Strings(paths)
	if err := rejectAliasedBatchPaths(buffers, paths); err != nil {
		return nil, nil, err
	}
	return buffers, paths, nil
}

// rejectAliasedBatchPaths refuses a batch whose distinct paths name one file.
// A hard link, or a case alias on a case-insensitive filesystem, gives one
// inode two buffers, and the transaction then plans an independent future for
// each. On a case alias the two spellings are one directory entry, so
// `edit_file a.txt` plus `delete_file A.txt` deletes what the edit just wrote
// and reports both as applied. A hard link survives that exact sequence — the
// writer renames a replacement into place, which breaks the link — and is
// refused all the same: rollback and the before-image journal are recorded per
// path and assume independent inodes, so one inode under two entries would be
// restored through a history that was never written for it.
//
// A symlink leaf and the file it points at are one file too, and that is the
// single rule the comparison runs: what the path ultimately names.
// batchFollowedIdentity falls back to the Lstat result for everything that is
// not a resolvable symlink, so one comparison covers the hard link and the case
// alias as well as the link beside its target. A content edit through a symlink
// replaces the link with a regular file, so `edit_file link.txt` beside
// `edit_file a.txt` would otherwise commit two divergent copies of what the
// batch addressed as one. A lifecycle operation on a symlink source stays
// refused on its own terms when its target is not also in the batch; when it
// is, this pairing is what refuses first.
//
// Two batch items spelling the path identically stay supported — they share one
// buffer, and lifecycle overlap is already governed by the plan's path owners.
func rejectAliasedBatchPaths(buffers map[string]*batchFileBuffer, paths []string) error {
	pairs := batchAliasedPathPairs(paths, func(path string) os.FileInfo {
		if buffer := buffers[path]; buffer != nil {
			return buffer.followedInfo
		}
		return nil
	})
	if len(pairs) == 0 {
		return nil
	}
	return errors.New(pairs[0].message(buffers[pairs[0].left].relPath, buffers[pairs[0].right].relPath))
}

// batchFollowedIdentity reports what a batch path ultimately names: the Lstat
// result for anything but a symlink, and the target's identity for a symlink
// that resolves. A broken link keeps its own identity, which names nothing but
// itself.
func batchFollowedIdentity(path string, info os.FileInfo) os.FileInfo {
	if info == nil || info.Mode()&os.ModeSymlink == 0 {
		return info
	}
	if followed, err := os.Stat(path); err == nil {
		return followed
	}
	return info
}

// batchAliasKind says why two distinct batch paths cannot be planned
// independently, which is also how the refusal is worded.
type batchAliasKind int

const (
	// batchAliasSameFile: two existing paths that ultimately name one file.
	batchAliasSameFile batchAliasKind = iota
	// batchAliasCaseVariant: two absent destinations one directory would
	// create under names that differ only by case.
	batchAliasCaseVariant
	// batchAliasSameEntry: two absent destinations one directory entry would
	// serve — byte-identical names under two spellings of the directory, or
	// names that differ only by Unicode normalisation.
	batchAliasSameEntry
)

// batchAliasedPair is one pair of distinct batch paths the transaction cannot
// plan independent futures for. Nothing on disk distinguishes an absent pair,
// so it is worded for what it is rather than as two spellings of one file.
type batchAliasedPair struct {
	left, right string
	kind        batchAliasKind
}

// message renders this pair's refusal from the relative spellings the batch
// quoted, so the dry-run preflight and the transaction word it identically.
func (pair batchAliasedPair) message(left, right string) string {
	switch pair.kind {
	case batchAliasCaseVariant:
		return fmt.Sprintf("batch destinations %s and %s differ only by case", left, right)
	case batchAliasSameEntry:
		return fmt.Sprintf("batch destinations %s and %s would be created as one directory entry", left, right)
	}
	return fmt.Sprintf("batch paths %s and %s name the same file", left, right)
}

// batchAliasedPathIdentity is one path reduced to what the pairwise comparison
// needs, resolved once per path so the pass costs no map lookup per pair.
type batchAliasedPathIdentity struct {
	path     string
	identity os.FileInfo // what the path ultimately names; nil when it is absent
	anchor   os.FileInfo // for an absent path, its nearest existing ancestor
	suffix   string      // for an absent path, the components below that ancestor
}

// batchAbsentPathAnchor splits an absent path into its nearest existing
// ancestor and the components the commit would create below it. The ancestor
// is identified through symlinks, so two spellings of one directory anchor
// alike, and a parent that does not exist yet is simply part of the suffix —
// which is what lets two destinations under a directory the batch would
// create be compared at all.
func batchAbsentPathAnchor(path string) (os.FileInfo, string) {
	current := filepath.Clean(path)
	suffix := ""
	for {
		parent := filepath.Dir(current)
		if parent == current {
			return nil, ""
		}
		suffix = filepath.Join(filepath.Base(current), suffix)
		if info, err := os.Stat(parent); err == nil {
			return info, suffix
		}
		current = parent
	}
}

// batchAliasedPathPairs reports every pair of distinct batch paths that cannot
// both be planned, ordered by the sorted paths so the first pair is the one the
// transaction aborts on. Two paths that exist pair when they ultimately name
// one file, which is the hard link, the case alias, and the symlink leaf beside
// its target alike.
//
// Two paths that do NOT exist have no identity to compare, and skipping them
// let a batch plan two destinations a case-insensitive filesystem creates as
// one: the first move made the file the second then found already taken, at
// commit time and past the point rollback can describe either. They pair when
// they would be created below one existing directory — os.SameFile on the
// nearest existing ancestors, so a directory reached two ways still counts
// once — under names that are one entry to a normalising or case-insensitive
// filesystem: byte-identical, equal after folding to NFC, or equal under case
// folding on top of that. The rule does not consult the filesystem's own
// sensitivity: where both destinations are legal the batch still cannot say
// which file the caller meant, and refusing is the fail-closed answer.
//
// The dry-run preflight reports every pair; the transaction refuses on the
// first.
func batchAliasedPathPairs(paths []string, followed func(string) os.FileInfo) []batchAliasedPair {
	identities := make([]batchAliasedPathIdentity, 0, len(paths))
	for _, path := range paths {
		identity := batchAliasedPathIdentity{path: path, identity: followed(path)}
		if identity.identity == nil {
			identity.anchor, identity.suffix = batchAbsentPathAnchor(path)
		}
		identities = append(identities, identity)
	}
	var pairs []batchAliasedPair
	for i, left := range identities {
		for _, right := range identities[i+1:] {
			switch {
			case left.identity != nil && right.identity != nil:
				if os.SameFile(left.identity, right.identity) {
					pairs = append(pairs, batchAliasedPair{left: left.path, right: right.path, kind: batchAliasSameFile})
				}
			case left.identity == nil && right.identity == nil:
				if left.anchor == nil || right.anchor == nil || !os.SameFile(left.anchor, right.anchor) {
					continue
				}
				// Composition is folded before case: a normalising filesystem
				// serves "é" and "é" from one entry, so the spellings
				// have to agree on composition before case can be compared.
				leftName, rightName := pathkey.Normalize(left.suffix), pathkey.Normalize(right.suffix)
				switch {
				case leftName == rightName:
					pairs = append(pairs, batchAliasedPair{left: left.path, right: right.path, kind: batchAliasSameEntry})
				case strings.EqualFold(leftName, rightName):
					pairs = append(pairs, batchAliasedPair{left: left.path, right: right.path, kind: batchAliasCaseVariant})
				}
			}
		}
	}
	return pairs
}

func applyBatchFileToContent(plan *plannedBatchEdit, content []byte, evidence *batchHandoffSlot) ([]byte, bool, error) {
	edit := &plan.edit
	// Same UTF-16 refusal as edit_file: the match below would fail with
	// a misleading "not found" against NUL-interleaved bytes (#846).
	if indexer.LooksUTF16Source(content) {
		return nil, false, refuseUTF16Edit("batch edit_file", edit.Path)
	}
	fileStr := string(content)
	matches := findEOLMatches(fileStr, edit.OldString)
	if matches.count == 0 {
		return nil, false, fmt.Errorf("old_string not found in file")
	}
	if matches.count > 1 && !edit.ReplaceAll {
		return nil, false, fmt.Errorf("old_string matches %d locations%s. Provide a larger fragment for uniqueness or set replace_all=true", matches.count, matchSpansHint(fileStr, matches.spans))
	}
	newContent := matches.replace(fileStr, edit.NewString)
	if string(newContent) == fileStr {
		return nil, matches.normalized, fmt.Errorf("old_string and new_string are identical after line-ending normalization")
	}
	if evidence != nil {
		evidence.record(plan, matches, 0, fileStr, edit.OldString, edit.NewString)
	}
	return newContent, matches.normalized, nil
}

func applyBatchSymbolToContent(plan *plannedBatchEdit, content []byte, evidence *batchHandoffSlot) ([]byte, bool, error) {
	edit, node := &plan.edit, plan.node
	// A UTF-16 file's text is NUL-interleaved, so the match would fail
	// with a misleading "old_source not found"; the batch refuses with
	// the same message the single edit tools use (#846).
	if indexer.LooksUTF16Source(content) {
		return nil, false, refuseUTF16Edit("batch edit_symbol", node.FilePath)
	}
	fileStr := string(content)
	lines := strings.Split(fileStr, "\n")
	regionMatches := findEOLMatches(fileStr, edit.OldSource)
	symbolStart := 0
	rangeMatched := false
	if node.StartLine <= len(lines) && node.EndLine <= len(lines) {
		symbolSource := strings.Join(lines[node.StartLine-1:node.EndLine], "\n")
		effectiveStart := node.StartLine
		if findEOLMatches(symbolSource, edit.OldSource).count == 0 {
			expandedStart := node.StartLine - 1
			for expandedStart > 0 {
				trimmed := strings.TrimSpace(lines[expandedStart-1])
				if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*") || trimmed == "" {
					expandedStart--
				} else {
					break
				}
			}
			if expandedStart < node.StartLine-1 {
				expanded := strings.Join(lines[expandedStart:node.EndLine], "\n")
				if findEOLMatches(expanded, edit.OldSource).count > 0 {
					symbolSource = expanded
					effectiveStart = expandedStart + 1
				}
			}
		}
		for i := 0; i < effectiveStart-1 && i < len(lines); i++ {
			symbolStart += len(lines[i]) + 1
		}
		symbolEnd := min(symbolStart+len(symbolSource), len(fileStr))
		candidate := findEOLMatches(fileStr[symbolStart:symbolEnd], edit.OldSource)
		if candidate.count == 1 {
			regionMatches = candidate
			rangeMatched = true
		}
	}
	if !rangeMatched {
		symbolStart = 0
		switch regionMatches.count {
		case 0:
			return nil, false, fmt.Errorf("old_source not found within symbol or current file")
		case 1:
		default:
			return nil, false, fmt.Errorf("symbol range is stale and old_source is not unique in the current file")
		}
	}
	span := regionMatches.spans[0]
	editStart, editEnd := symbolStart+span.start, symbolStart+span.end
	effectiveNew := edit.NewSource
	if regionMatches.normalized {
		effectiveNew = adaptToDominantEOL(edit.NewSource, fileStr[editStart:editEnd])
	}
	newContent := fileStr[:editStart] + effectiveNew + fileStr[editEnd:]
	if newContent == fileStr {
		return nil, regionMatches.normalized, fmt.Errorf("old_source and new_source are identical after line-ending normalization")
	}
	if evidence != nil {
		evidence.record(plan, regionMatches, symbolStart, fileStr[symbolStart:], edit.OldSource, edit.NewSource)
	}
	return []byte(newContent), regionMatches.normalized, nil
}

func applyBatchPlans(plans []plannedBatchEdit, buffers map[string]*batchFileBuffer, evidence *batchHandoffSlot) ([]batchEditResult, int, error) {
	results := make([]batchEditResult, 0, len(plans))
	for i := range plans {
		plan := &plans[i]
		buffer := buffers[plan.absPath]
		result := batchEditResult{
			Op: plan.op, SymbolID: plan.edit.SymbolID, FilePath: plan.file,
			DestinationPath: plan.destination, Status: "validated",
		}
		var (
			content    []byte
			normalized bool
			err        error
		)
		switch plan.op {
		case "edit_file":
			if !buffer.existsAfter {
				err = fmt.Errorf("file does not exist")
				break
			}
			content, normalized, err = applyBatchFileToContent(plan, buffer.content, evidence)
			if err == nil {
				buffer.content = content
			}
		case "move_file", "delete_file":
			err = batchLifecycleSourceRefusal(buffer.existsAfter, buffer.fileMode, buffer.content, plan.edit.ExpectedSHA256)
			if err == nil && plan.op == "move_file" {
				destination := buffers[plan.destinationPath]
				if destination.existsAfter {
					err = errBatchDestinationExists
				} else {
					destination.mode = buffer.mode
					destination.fileMode = buffer.fileMode
					destination.content = append([]byte(nil), buffer.content...)
					destination.existsAfter = true
					destination.origin = buffer.origin
					if destination.origin == nil && buffer.existsBefore {
						destination.origin = buffer
					}
				}
			}
			if err == nil {
				buffer.existsAfter = false
			}
		default:
			if !buffer.existsAfter {
				err = fmt.Errorf("symbol file does not exist")
				break
			}
			content, normalized, err = applyBatchSymbolToContent(plan, buffer.content, evidence)
			if err == nil {
				buffer.content = content
			}
		}
		if err != nil {
			return batchFailureResults(plans, i, err.Error()), i, err
		}
		result.EOLNormalized = normalized
		results = append(results, result)
	}
	return results, -1, nil
}

// Rebind symbol plans to the original bytes actually captured under the whole
// path lock, before any coordinated item changes a working buffer. A repeated
// fragment at a stale range is not proof that the requested declaration still
// exists. Keep the graph's shared nodes immutable and the existing within-batch
// ordering/fallback behavior on these private plan copies.
func (s *Server) locateBatchSymbolsUnderLock(ctx context.Context, plans []plannedBatchEdit, buffers map[string]*batchFileBuffer) (int, error) {
	for i := range plans {
		plan := &plans[i]
		if plan.op != "edit_symbol" {
			continue
		}
		buffer := buffers[plan.absPath]
		if buffer == nil || !buffer.existsBefore {
			return i, errors.New("symbol file does not exist")
		}
		if indexer.LooksUTF16Source(buffer.original) {
			return i, refuseUTF16Edit("batch edit_symbol", plan.node.FilePath)
		}
		start, end, err := s.symbolLinesUnderLock(ctx, plan.node, plan.absPath, buffer.original)
		if err != nil {
			if plan.pendingReceipt = s.pendingLocateReceipt(ctx, plan.node, plan.absPath, err); plan.pendingReceipt != "" {
				return i, errors.New(batchSymbolPendingMessage(plan.edit.SymbolID))
			}
			return i, fmt.Errorf("locate %s before batch commit: %w", plan.edit.SymbolID, err)
		}
		current := *plan.node
		current.StartLine, current.EndLine = start, end
		plan.node = &current
	}
	return -1, nil
}

func (s *Server) runBatchTransaction(ctx context.Context, edits []batchEditItem, requestedID string) (result batchTransactionReceipt, retErr error) {
	fingerprint := batchEditFingerprint(edits)
	transactionID := requestedID
	if batchRequestFromContext(ctx) == nil {
		var err error
		transactionID, err = normalizeBatchTransactionID(requestedID)
		if err != nil {
			return batchTransactionReceipt{}, err
		}
	}
	state, action, err := s.loadOrCreateBatchTransaction(ctx, transactionID, fingerprint)
	if err != nil {
		return batchTransactionReceipt{}, err
	}
	if action != "execute" {
		ctx, err = s.resumeBatchContinuation(ctx)
		if err != nil {
			return batchTransactionReceipt{}, err
		}
	}
	switch action {
	case "existing":
		receipt := s.joinBatchTransaction(ctx, state)
		return receipt, state.refusal()
	case "recover":
		s.recoverBatchTransaction(ctx, state)
		return state.snapshot(), nil
	case "refresh_graph":
		s.refreshBatchGraph(ctx, state)
		return state.snapshot(), nil
	}
	s.bindBatchAcknowledgement(ctx, state)
	var fileObservations map[string]*mutationCommitRecord

	// Only the original new transaction owns source effects. Duplicate/status
	// and recovery replies above must not count another logical edit. This
	// defer stays on the actual handler, including non-cancellable commits
	// that finish after its caller has received a deadline response.
	defer func() {
		for _, observation := range fileObservations {
			s.finishBatchFileObservation(observation, result)
		}
		committed := result.Status == "committed" && result.DiskStatus == "committed"
		observeEditSourceTerminal(ctx, committed, committed && (result.Error != "" || retErr != nil), result.DiskStatus == "rolled_back")
	}()
	receipt := state.snapshot()
	physical := state.physical
	if physical != nil && (len(edits) == 0 || slices.ContainsFunc(edits, func(e batchEditItem) bool { return e.kind() != "edit_file" })) {
		return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", "physical batch requires nonempty existing-file text edits"), nil
	}
	plans := s.planBatchTransaction(ctx, edits, true)
	for i, plan := range plans {
		if plan.err != "" {
			receipt.Results = batchFailureResults(plans, i, plan.err)
			receipt.Summary = batchSummary(receipt.Results)
			return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", plan.err), nil
		}
	}
	paths := make([]string, 0, len(plans)*2)
	for _, plan := range plans {
		paths = append(paths, plan.absPath)
		if plan.destinationPath != "" {
			paths = append(paths, plan.destinationPath)
		}
	}
	ctx, release, lockErr := acquireMutationPaths(ctx, paths)
	if lockErr != nil {
		receipt.Results = batchFailureResults(plans, 0, mutationLockError("edit", lockErr))
		receipt.Summary = batchSummary(receipt.Results)
		return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", receipt.Results[0].Error), nil
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	if err := ctx.Err(); err != nil {
		receipt.Results = batchFailureResults(plans, 0, "edit cancelled before commit: "+err.Error())
		receipt.Summary = batchSummary(receipt.Results)
		return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", receipt.Results[0].Error), nil
	}

	if physical != nil {
		if err := physical.validateLease(ctx); err != nil {
			return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", err.Error()), nil
		}
	}
	buffers, orderedPaths, readErr := s.readBatchBuffers(ctx, plans, physical)
	if readErr != nil {
		receipt.Results = batchFailureResults(plans, 0, readErr.Error())
		receipt.Summary = batchSummary(receipt.Results)
		return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", readErr.Error()), nil
	}
	if failed, err := s.locateBatchSymbolsUnderLock(ctx, plans, buffers); err != nil {
		receipt.Results = batchFailureResults(plans, failed, err.Error())
		receipt.Summary = batchSummary(receipt.Results)
		return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", err.Error()), nil
	}
	evidence, _ := ctx.Value(batchHandoffKey{}).(*batchHandoffSlot)
	results, _, applyErr := applyBatchPlans(plans, buffers, evidence)
	receipt.Results = results
	receipt.Summary = batchSummary(results)
	if applyErr != nil {
		return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", applyErr.Error()), nil
	}
	batch := batchRequestFromContext(ctx)
	allowParseErrors := batch != nil && batch.allowParseErrors
	gateBatch := parseGateEnabled()
	preparedProjections, verdicts := s.prepareBatchProjections(ctx, buffers, orderedPaths, gateBatch)
	if gateBatch && allowParseErrors {
		receipt.ParseGate = batchParseGateOverrides(buffers, orderedPaths, verdicts)
	} else if gateBatch {
		if refusedPath, refused := batchParseGateRefusal(buffers, orderedPaths, verdicts); refused != "" {
			receipt.Results = markBatchCommitFailure(receipt.Results, refusedPath, refused)
			receipt.Summary = batchSummary(receipt.Results)
			return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", refused), nil
		}
	}
	if physical != nil {
		if err := s.preparePhysicalBatch(ctx, state, &receipt, buffers, orderedPaths); err != nil {
			return s.refusePhysicalBatch(ctx, state, receipt, err), nil
		}
		var revoke func()
		ctx, revoke = bindPhysicalBatch(context.WithoutCancel(ctx), physical, receipt.Files, false)
		defer revoke()
	} else {
		if err := s.prepareBatchJournal(&receipt, buffers, orderedPaths); err != nil {
			return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", "could not persist transaction journal: "+err.Error()), nil
		}
		receipt.Status, receipt.DiskStatus, receipt.GraphStatus = "prepared", "unchanged", "not_started"
		state.publish(receipt, false)
		if err := ctx.Err(); err != nil {
			return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", "edit cancelled before commit: "+err.Error()), nil
		}

		if mutation := checkoutMutationFromContext(ctx); mutation != nil {
			if err := mutation.mutation.Prepare(ctx); err != nil {
				if errors.Is(err, indexer.ErrCheckoutMutationRouteMoved) {
					return s.refuseMovedBatch(ctx, state, receipt, mutation.checkoutID, err)
				}
				return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", err.Error()), nil
			}
		}

		if mutation := checkoutMutationFromContext(ctx); mutation != nil {
			if authority, ok := mutation.mutation.(checkoutBatchAuthority); ok {
				receipt.CheckoutGeneration, receipt.HeadRef, receipt.HeadCommit, receipt.HeadTree = authority.BatchAuthority()
			}
			if err := s.persistBatchManifest(receipt); err != nil {
				return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", err.Error()), nil
			}
			state.publish(receipt, false)
		}

		if err := ctx.Err(); err != nil {
			return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started", "edit cancelled before commit: "+err.Error()), nil
		}

		// The durable prepared journal remains the recovery authority. Live readers
		// must not mistake that before-image journal for the current disk state.
		receipt.Status, receipt.DiskStatus = "committing", "in_flight"
		state.publish(receipt, false)
	}

	// Commit is deliberately non-cancellable. Once the first rename succeeds,
	// every remaining write or rollback must run to a terminal disk state.
	fileObservations = s.beginBatchFileObservations(ctx, receipt, buffers, orderedPaths)
	completed := 0
	finishCommitFailure := func(failedPath string, cause error) batchTransactionReceipt {
		message := cause.Error()
		if physical != nil {
			receipt.Results = markBatchCommitFailure(receipt.Results, failedPath, message)
			receipt.Summary = batchSummary(receipt.Results)
			return s.physicalWriteFailure(ctx, state, receipt, completed, cause)
		}
		status, rollbackErr := s.rollbackBatchReceipt(receipt, ctx)
		if rollbackErr != nil {
			message += "; " + rollbackErr.Error()
		}
		diskStatus := "rolled_back"
		if status == "recovery_conflict" {
			diskStatus = "conflict"
		}
		receipt.Results = markBatchCommitFailure(receipt.Results, failedPath, message)
		receipt.Summary = batchSummary(receipt.Results)
		return s.finishBatchTransaction(state, receipt, status, diskStatus, "not_started", message)
	}
	// Publish every after-image before removing any before-image. For moves this
	// keeps the source intact until the destination has passed its final
	// collision guard and has been durably written.
	for _, path := range orderedPaths {
		buffer := buffers[path]
		if !buffer.existsAfter {
			continue
		}
		var commitErr error
		if physical == nil {
			if err := guardCheckoutMutationPath(ctx, path); err != nil {
				return finishCommitFailure(buffer.relPath, err), nil
			}
		}
		if !buffer.existsBefore {
			if targetErr := s.validateBatchCreateTarget(ctx, path, buffer.relPath); targetErr != nil {
				commitErr = targetErr
			} else {
				_, commitErr = s.commitFileMutation(ctx, "batch_edit", "", "", buffer.relPath, path, buffer.content, buffer.mode, sourceMutationOperation{kind: batchForwardWrite, observation: fileObservations[path]})
			}
		} else {
			_, commitErr = s.commitFileMutation(ctx, "batch_edit", "", "", buffer.relPath, path, buffer.content, buffer.mode, sourceMutationOperation{kind: batchForwardWrite, observation: fileObservations[path]})
		}
		if commitErr != nil {
			return finishCommitFailure(buffer.relPath, fmt.Errorf("could not commit %s: %w", buffer.relPath, commitErr)), nil
		}
		if physical != nil {
			completed++
			s.physicalStep("replaced", path)
		}
		observeEditSourceReplacement(ctx, buffer.original, buffer.content, buffer.existsBefore, true)
	}
	for _, path := range orderedPaths {
		buffer := buffers[path]
		if buffer.existsAfter {
			continue
		}
		if err := guardCheckoutMutationPath(ctx, path); err != nil {
			return finishCommitFailure(buffer.relPath, err), nil
		}
		if _, commitErr := s.commitFileMutation(ctx, "batch_edit", "", "", buffer.relPath, path, nil, 0, sourceMutationOperation{kind: batchForwardRemove}); commitErr != nil {
			return finishCommitFailure(buffer.relPath, fmt.Errorf("could not commit %s: %w", buffer.relPath, commitErr)), nil
		}
		observeEditSourceEffect(ctx, buffer.existsBefore, true)
	}
	if physical != nil {
		if !s.recordPhysicalCommit(ctx, state, &receipt) {
			return state.snapshot(), nil
		}
		observeEditSourceComplete(ctx)
	} else {
		if syncErr := s.syncAcknowledgedBatchDirectories(ctx, batchPathDirectories(orderedPaths)...); syncErr != nil {
			failedPath := buffers[orderedPaths[len(orderedPaths)-1]].relPath
			return finishCommitFailure(failedPath, fmt.Errorf("could not persist committed files: %w", syncErr)), nil
		}
		observeEditSourceComplete(ctx) // all forward effects and directory durability completed

		for i := range receipt.Results {
			receipt.Results[i].Status = "applied"
		}
		receipt.Summary = batchSummary(receipt.Results)
		receipt.Status, receipt.DiskStatus, receipt.GraphStatus = "committed", "committed", "pending"
		receipt.Error = ""
		state.publish(receipt, false)
		if persistErr := s.persistBatchManifest(receipt); persistErr != nil {
			receipt.Error = "disk committed; terminal journal update failed: " + persistErr.Error()
			state.publish(receipt, false)
		}
	}
	s.publishBatchProjections(context.WithoutCancel(ctx), state, receipt, preparedProjections)
	for _, observation := range fileObservations {
		s.finishBatchFileObservation(observation, receipt)
	}

	for _, plan := range plans {
		session := s.sessionFor(ctx)
		session.recordModified(plan.file)
		if plan.destination != "" {
			session.recordModified(plan.destination)
		}
		if plan.edit.SymbolID != "" {
			session.recordSymbol(plan.edit.SymbolID)
		}
	}
	captureBatchHandoff(evidence, receipt, buffers)
	s.refreshBatchGraphReleasing(ctx, state, release)
	release = nil // graph admission took ownership of the frontier
	return state.snapshot(), nil
}

func waitBatchTransaction(ctx context.Context, state *batchTransactionState) batchTransactionReceipt {
	select {
	case <-state.done:
		return state.snapshot()
	case <-ctx.Done():
		receipt := state.snapshot()
		if receipt.Status == "preparing" || receipt.Status == "prepared" || receipt.Status == "committing" {
			receipt.Error = "transaction continues independently: " + ctx.Err().Error()
		}
		return receipt
	}
}

// A replay may recover graph publication, but never repeats forward writes.
func (s *Server) joinBatchTransaction(ctx context.Context, state *batchTransactionState) batchTransactionReceipt {
	receipt := batchPublicationSnapshot(waitBatchTransaction(ctx, state), state.ownsPublication(), s.mutationReceiptState)
	if state.physical != nil && (receipt.Status == "aborted" || receipt.Status == "recovery_conflict") && !state.stagesCleaned.Load() {
		state.recoveryMu.Lock()
		defer state.recoveryMu.Unlock()
		s.resumePhysicalCleanup(ctx, state, receipt)
		return receipt
	}
	if receipt.GraphStatus != "untracked" || ctx.Err() != nil {
		return receipt
	}

	state.recoveryMu.Lock()
	defer state.recoveryMu.Unlock()
	receipt = batchPublicationSnapshot(state.snapshot(), state.ownsPublication(), s.mutationReceiptState)
	if receipt.GraphStatus != "untracked" || ctx.Err() != nil {
		return receipt
	}
	state.publicationOwners.Add(1)
	defer state.publicationOwners.Add(-1)
	s.refreshBatchGraph(ctx, state)
	return state.snapshot()
}

func batchTransactionNotFound(id string) error {
	return fmt.Errorf("transaction %q not found: no admission recorded; an outstanding request may still reach admission", id)
}

func (s *Server) batchTransactionStatus(ctx context.Context, transactionID string) (batchTransactionReceipt, error) {
	receipt, _, err := s.batchTransactionEvidence(ctx, transactionID)
	return receipt, err
}

// A read-only observation. Capture ownership with the receipt, before checkout
// validation can outlast the owner and make a pending ACK look untracked.
func (s *Server) batchTransactionEvidence(ctx context.Context, transactionID string) (batchTransactionReceipt, *batchTransactionState, error) {
	id := strings.TrimSpace(transactionID)
	if id == "" {
		return batchTransactionReceipt{}, nil, fmt.Errorf("transaction_id is required for status")
	}
	if err := validateBatchTransactionID(id); err != nil {
		return batchTransactionReceipt{}, nil, err
	}
	var receipt batchTransactionReceipt
	var physical *physicalBatchJournal
	value, live := s.batchTransactions.Load(id)
	if !live {
		persisted, journal, found, err := readBatchJournal(id)
		if err != nil {
			return batchTransactionReceipt{}, nil, err
		}
		// An admission may have raced the journal read.
		value, live = s.batchTransactions.Load(id)
		if !live {
			if !found {
				return batchTransactionReceipt{}, nil, batchTransactionNotFound(id)
			}
			receipt, physical = persisted, journal
		}
	}
	var state *batchTransactionState
	var owned bool
	if live {
		state = value.(*batchTransactionState)
		state.mu.RLock()
		refused := state.refused
		receipt, physical, owned = cloneBatchReceipt(state.receipt), state.physical, state.ownsPublication()
		state.mu.RUnlock()
		if refused != nil {
			return batchTransactionReceipt{}, nil, batchTransactionNotFound(id)
		}
	} else if receipt.Status == "prepared" {
		receipt.DiskStatus = "unknown"
	}
	if err := s.validateBatchCheckout(ctx, receipt, physical); err != nil {
		return batchTransactionReceipt{}, nil, err
	}
	if physical != nil && live && receipt.Status == "committed" && receipt.GraphStatus == "pending" &&
		receipt.Error != "" && len(receipt.Files) != 0 && receipt.Files[0].ReindexReceipt == "" {
		// A refused checkout admission has no completion signal. Only change
		// this read's verdict; identical replay can still recover the journal.
		receipt.GraphStatus = "failed"
		receipt.admissionRefused = true
	}
	return batchPublicationSnapshot(receipt, owned, s.mutationReceiptState), state, nil
}

// Observation never acquires recovery authority or admits publication work.
func batchPublicationSnapshot(receipt batchTransactionReceipt, owned bool, lookup func(string) (mutationReindexOutcome, bool)) batchTransactionReceipt {
	if receipt.GraphStatus != "pending" {
		return receipt
	}
	if receipt.CompletedAt == nil {
		if !owned {
			receipt.GraphStatus = "untracked"
		}
		return receipt
	}
	var tracked, missing, pending, failed bool
	for _, file := range receipt.Files {
		if file.ReindexReceipt == "" {
			continue
		}
		tracked = true
		outcome, ok := lookup(file.ReindexReceipt)
		switch {
		case !ok:
			missing = true
		case outcome.Pending:
			pending = true
		default:
			applyBatchPublicationResult(&receipt, file.RelativePath, outcome)
			failed = failed || outcome.Err != nil || !outcome.Reindexed
		}
		if receipt.CheckoutID != "" {
			break // A checkout batch shares one publication ticket.
		}
	}
	switch {
	case failed:
		receipt.GraphStatus = "failed"
	case !owned && (!tracked || missing):
		receipt.GraphStatus = "untracked"
	case tracked && !pending && !missing:
		receipt.GraphStatus = "fresh"
	}
	return receipt
}

func applyBatchPublicationResult(receipt *batchTransactionReceipt, path string, outcome mutationReindexOutcome) {
	for i := range receipt.Results {
		result := &receipt.Results[i]
		if receipt.CheckoutID == "" && result.FilePath != path {
			continue
		}
		result.Reindexed, result.ReindexPending = outcome.Reindexed, outcome.Pending
		result.ReindexReceipt, result.ReindexGeneration, result.ReindexAppliedGeneration = outcome.Receipt, outcome.Generation, outcome.AppliedGeneration
		result.ReindexError = ""
		if outcome.Err != nil {
			result.ReindexError = outcome.Err.Error()
		}
	}
}

// Hold ticket references independently of the bounded receipt registry until
// the durable batch verdict has been recorded.
func (s *Server) batchSettlementTickets(receipt batchTransactionReceipt) map[string]*mutationReceipt {
	// A failed member does not make the other members' outcomes terminal.
	if receipt.GraphStatus != "pending" && !slices.ContainsFunc(receipt.Results, func(r batchEditResult) bool { return r.ReindexPending }) {
		return nil
	}
	tickets := make(map[string]*mutationReceipt, len(receipt.Files))
	for _, file := range receipt.Files {
		if file.ReindexReceipt == "" {
			continue
		}
		value, ok := s.mutationReceipts.Load(file.ReindexReceipt)
		if !ok {
			return nil
		}
		tickets[file.ReindexReceipt] = value.(*mutationReceipt)
	}
	return tickets
}

func (s *Server) settleBatchPublication(ctx context.Context, state *batchTransactionState, tickets map[string]*mutationReceipt, release func()) {
	defer release()
	defer state.publicationOwners.Add(-1)
	for _, ticket := range tickets {
		select {
		case <-ticket.done:
		case <-ctx.Done():
			return // Shutdown: the journal stays pending for a replay to re-admit.
		}
	}
	state.graphMu.Lock()
	defer state.graphMu.Unlock()
	current := state.snapshot()
	if current.GraphStatus == "failed" {
		// The failed verdict is sticky, but the admitted siblings still settle.
		for _, file := range current.Files {
			if ticket, ok := tickets[file.ReindexReceipt]; ok {
				applyBatchPublicationResult(&current, file.RelativePath, ticket.outcome(false))
			}
		}
		s.finishBatchPublication(state, current)
		return
	}
	if current.GraphStatus != "pending" {
		return
	}
	current = batchPublicationSnapshot(current, true, func(id string) (mutationReindexOutcome, bool) {
		ticket, ok := tickets[id]
		if !ok {
			return mutationReindexOutcome{}, false
		}
		return ticket.outcome(false), true
	})
	if current.GraphStatus != "pending" {
		s.finishBatchPublication(state, current)
	}
}

func (s *Server) admitBatchGraphRefresh(observationCtx context.Context, absPath string, transaction batchTransactionReceipt) mutationReindexOutcome {
	ctx := context.Background() // preserve the original scheduler's lifetime
	if watcher := s.currentWatcher(); watcher != nil {
		if scheduler, ok := watcher.(mutationScheduler); ok {
			lap := s.beginAcknowledgementLap(observationCtx, editAckTicketAdmission)
			var record *mutationCommitRecord
			if editAcknowledgementFrom(observationCtx, s) != nil {
				record = s.batchPublicationObservation(transaction, absPath)
			}
			var publication *indexer.PublicationPhaseRecord
			if record != nil {
				publication = s.openOwnedPublicationRecord(observationCtx, record)
			}
			ticket, err := scheduler.EnqueueToolMutation(indexer.WithPublicationRecord(ctx, publication), absPath)
			lap.finish()
			if err != nil {
				return mutationReindexOutcome{Err: err}
			}
			if ticket != nil {
				receipt := s.trackSessionMutationTicket(ticket, SessionIDFromContext(observationCtx))
				s.bindBatchFilePublication(record, receipt.outcome(true))
				s.bindReadRepairAdmission(absPath, ticket.PublicationRecord, receipt)
				return receipt.outcome(true)
			}
		}
	}
	return mutationReindexOutcome{}
}

// batchReceiptsPublished closes once every tracked receipt of files has
// published, so a passive wait still queued for slow-lane capacity can stop
// queueing: nothing is left to wait for. It stops watching when ctx ends.
func (s *Server) batchReceiptsPublished(ctx context.Context, files []batchTransactionFile) <-chan struct{} {
	var receipts []*mutationReceipt
	for _, file := range files {
		if file.ReindexReceipt == "" {
			continue
		}
		if value, ok := s.mutationReceipts.Load(file.ReindexReceipt); ok {
			if receipt, ok := value.(*mutationReceipt); ok {
				receipts = append(receipts, receipt)
			}
		}
	}
	published := make(chan struct{})
	go func() {
		for _, receipt := range receipts {
			select {
			case <-receipt.done:
			case <-ctx.Done():
				return
			}
		}
		close(published)
	}()
	return published
}

func (s *Server) waitBatchGraphReceipts(ctx context.Context, files []batchTransactionFile) {
	waitCtx, cancel := context.WithTimeout(ctx, s.mutationWaitDuration())
	defer cancel()
	var resumeIntent func()
	for _, file := range files {
		if file.ReindexReceipt == "" {
			continue
		}
		outcome, ok := s.mutationReceiptState(file.ReindexReceipt)
		if !ok || !outcome.Pending {
			continue
		}
		value, ok := s.mutationReceipts.Load(file.ReindexReceipt)
		if !ok {
			continue
		}
		receipt, ok := value.(*mutationReceipt)
		if !ok {
			continue
		}
		if waitCtx.Err() != nil {
			return
		}
		waitLap := s.beginAcknowledgementLap(ctx, editAckReindexWait)
		if resumeIntent == nil {
			// All writes and admissions are done. Restore ordinary
			// priority before persisting the durable receipt.
			resumeIntent = suspendSourceMutationWriteIntent(ctx)
			defer resumeIntent()
			// Only waiting from here on: let other requests use this
			// dispatch slot. Publications that all land first need none.
			if !s.releaseDispatchSlotForWait(waitCtx, s.batchReceiptsPublished(waitCtx, files)) {
				waitLap.finish()
				return
			}
		}
		select {
		case <-receipt.done:
		case <-waitCtx.Done():
			waitLap.finish()
			return
		}
		waitLap.finish()
	}
}

func (s *Server) refreshBatchGraph(ctx context.Context, state *batchTransactionState) {
	s.refreshBatchGraphReleasing(ctx, state, func() {})
}

// The committed frontier stays locked until the publication owner admits it.
// Files of a linked worktree are released before that: their owner can first
// have to start the worktree, which takes longer than an edit may wait.
// The owner, not the ACK, settles the journal even if admission is slow.
func (s *Server) refreshBatchGraphReleasing(ctx context.Context, state *batchTransactionState, releasePaths func()) {
	initial := state.snapshot()
	if initial.Status != "committed" || initial.GraphStatus == "fresh" || initial.GraphStatus == "failed" {
		defer releasePaths()
		state.publish(initial, true)
		return
	}
	if initial.CheckoutID != "" {
		defer releasePaths()
		s.admitCheckoutBatchGraph(ctx, state, initial)
		return
	}

	// Cancellation of the source request cannot abandon a committed batch.
	// One budget covers admission and any passive full-ACK wait.
	now := time.Now()
	var deadline time.Time
	if freshness := s.sourceAckPolicy(ctx).freshness; freshness.requireFresh {
		deadline = freshness.effectiveDeadline(now, ctx)
	} else {
		deadline = now.Add(s.mutationWaitDuration())
	}
	ackCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	_, done, admitted := s.admitBackground()
	if !admitted {
		defer releasePaths()
		initial.GraphStatus = "failed"
		outcome := mutationReindexOutcome{Err: errors.New("batch graph admission refused: server is closing")}
		for _, file := range initial.Files {
			applyBatchPublicationResult(&initial, file.RelativePath, outcome)
		}
		state.graphMu.Lock()
		defer state.graphMu.Unlock()
		s.finishBatchPublication(state, initial)
		return
	}
	finished := make(chan struct{})
	state.publicationOwners.Add(1)
	go func() {
		defer close(finished)
		defer done()
		defer state.publicationOwners.Add(-1)
		defer releasePaths()
		state.graphMu.Lock()
		defer state.graphMu.Unlock()
		s.publishCanonicalBatchGraph(ackCtx, state, releasePaths)
	}()
	select {
	case <-finished:
	case <-ackCtx.Done():
		// Same-ID callers can also observe the committed ACK while the
		// background owner continues admission or settlement.
		state.doneOnce.Do(func() { close(state.done) })
	}
}

func (s *Server) admitCheckoutBatchGraph(ctx context.Context, state *batchTransactionState, initial batchTransactionReceipt) {
	// Acquire checkout authority before graphMu, matching commit and recovery.
	var admissionErr error
	live := false
	if len(initial.Files) > 0 && initial.Files[0].ReindexReceipt != "" {
		_, live = s.mutationReceiptState(initial.Files[0].ReindexReceipt)
	}
	if !live {
		var release func()
		held := checkoutMutationFromContext(ctx) != nil
		ctx, release, admissionErr = s.acquireBatchRecovery(ctx, initial, state.physical)
		defer release()
		if admissionErr == nil && state.physical != nil && !held {
			var unlock func()
			ctx, unlock, admissionErr = lockPhysicalBatch(ctx, initial.Files)
			if admissionErr == nil {
				defer unlock()
			}
		}
	}
	state.graphMu.Lock()
	defer state.graphMu.Unlock()

	receipt := state.snapshot()
	if receipt.GraphStatus == "fresh" || receipt.GraphStatus == "failed" {
		state.publish(receipt, true)
		return
	}

	s.refreshCheckoutBatchGraph(ctx, state, receipt, admissionErr)
}

func (s *Server) publishCanonicalBatchGraph(ctx context.Context, state *batchTransactionState, releasePaths func()) {
	receipt := state.snapshot()
	if receipt.GraphStatus == "fresh" || receipt.GraphStatus == "failed" {
		return
	}
	outcomes := make(map[string]mutationReindexOutcome, len(receipt.Files))
	var reconcilePaths []string
	// A replay keeps surviving ticket identities and re-admits only members
	// whose publication was lost. After a restart that can be the whole set.
	var paths []string
	for _, file := range receipt.Files {
		if file.ReindexReceipt != "" {
			if outcome, live := s.mutationReceiptState(file.ReindexReceipt); live {
				outcomes[file.Path] = outcome
				continue
			}
		} else if receipt.CompletedAt != nil && receipt.GraphStatus == "pending" {
			// A pending ACK without a ticket for this file reports a successful
			// synchronous refresh for the member, alongside other live tickets.
			outcomes[file.Path] = mutationReindexOutcome{Reindexed: true}
			continue
		}
		paths = append(paths, file.Path)
	}
	if len(paths) > 1 {
		if scheduler, ok := s.currentWatcher().(mutationSetScheduler); ok {
			// Only original retained forward writes can enter the set carrier.
			// Recovery/status has no original acknowledgement and cannot mint clocks.
			records := make(map[string]*indexer.PublicationPhaseRecord, len(paths))
			observations := make(map[string]*mutationCommitRecord, len(paths))
			if editAcknowledgementFrom(ctx, s) != nil {
				for _, path := range paths {
					if record := s.batchPublicationObservation(receipt, path); record != nil {
						observations[path] = record
						records[path] = s.openOwnedPublicationRecord(ctx, record)
					}
				}
			}
			lap := s.beginAcknowledgementLap(ctx, editAckTicketAdmission)
			tickets, err := scheduler.EnqueueFileMutations(indexer.WithFilePublicationRecords(context.Background(), records), paths)
			lap.finish()
			if err != nil {
				for _, path := range paths {
					outcomes[path] = mutationReindexOutcome{Err: err}
				}
			} else if tickets != nil {
				// Validate the returned coverage before attaching receipt identities.
				for _, path := range paths {
					if tickets[filepath.Clean(path)] == nil {
						err = errors.New("mutation set scheduler returned incomplete coverage")
						break
					}
				}
				for _, path := range paths {
					if err != nil {
						outcomes[path] = mutationReindexOutcome{Err: err}
						continue
					}
					tracked := s.trackSessionMutationTicket(tickets[filepath.Clean(path)], SessionIDFromContext(ctx))
					outcomes[path] = tracked.outcome(true)
					s.bindBatchFilePublication(observations[path], outcomes[path])
				}
			}
		}
	}
	for _, path := range paths {
		if _, admitted := outcomes[path]; admitted {
			continue
		}
		outcome := s.admitBatchGraphRefresh(ctx, path, receipt)
		if outcome.Receipt == "" && outcome.Err == nil {
			reconcilePaths = append(reconcilePaths, path)
		} else {
			outcomes[path] = outcome
		}
	}
	checkouts := s.admitBatchReconciliation(ctx, reconcilePaths, outcomes)
	releasePaths()
	s.admitBatchCheckoutRefreshes(ctx, checkouts, outcomes)
	for i := range receipt.Files {
		file := &receipt.Files[i]
		outcome := outcomes[file.Path]
		file.ReindexReceipt = outcome.Receipt
		file.ReindexGeneration = outcome.Generation
	}

	// Admit the entire file set before waiting. The bounded wait is shared by
	// the batch, rather than multiplied by the number of files.
	policy := s.sourceAckPolicy(ctx)
	// A journal captures the original transaction choice; manifests from
	// before the option existed retain the historical full policy.
	policy.mode = config.EditAckFull
	if receipt.AckMode == string(config.EditAckLocal) {
		policy.mode = config.EditAckLocal
	}
	if !policy.local() {
		updateBatchGraphOutcomes(&receipt, outcomes, s.mutationReceiptState)
		// If ACK expires while waiting, the caller can see the tickets (or
		// admission errors) without waiting for the terminal manifest write.
		state.publish(receipt, false)
	}
	if policy.freshness.requireFresh && ctx.Err() == nil {
		paths := make([]string, 0, len(receipt.Files))
		var ownedReconciles []*mutationReceipt
		for _, file := range receipt.Files {
			paths = append(paths, file.Path)
			if id := outcomes[file.Path].Receipt; id != "" {
				if value, ok := s.mutationReceipts.Load(id); ok {
					ticket := value.(*mutationReceipt)
					if ticket.batchPending != nil {
						ownedReconciles = append(ownedReconciles, ticket)
					}
				}
			}
		}
		// The transport margin was already applied to the original request,
		// not to this shorter post-commit budget.
		deadline, _ := ctx.Deadline()
		_ = s.awaitSourceAckTierUntil(ctx, policy, paths, s.batchReceiptsPublished(ctx, receipt.Files), deadline, ownedReconciles...)
	} else if !policy.local() {
		s.waitBatchGraphReceipts(ctx, receipt.Files)
	} else {
		// This executed local policy deliberately performs neither wait.
		// Record applicability, never a synthetic zero-duration wait.
		lap := s.beginAcknowledgementLap(ctx, editAckReindexWait)
		lap.applicable = false
		lap.finish()
	}
	updateBatchGraphOutcomes(&receipt, outcomes, s.mutationReceiptState)
	s.finishBatchPublication(state, receipt)
}

func updateBatchGraphOutcomes(receipt *batchTransactionReceipt, outcomes map[string]mutationReindexOutcome, lookup func(string) (mutationReindexOutcome, bool)) {
	graphStatus := "fresh"
	for i := range receipt.Files {
		file := &receipt.Files[i]
		outcome := outcomes[file.Path]
		if file.ReindexReceipt != "" {
			if latest, ok := lookup(file.ReindexReceipt); ok {
				outcome = latest
				outcomes[file.Path] = latest
			}
		}
		switch {
		case outcome.Err != nil:
			graphStatus = "failed"
			file.ReindexReceipt = ""
		case outcome.Pending:
			if graphStatus != "failed" {
				graphStatus = "pending"
			}
		case !outcome.Reindexed:
			graphStatus = "failed"
			file.ReindexReceipt = ""
		}
		applyBatchPublicationResult(receipt, file.RelativePath, outcome)
	}
	receipt.GraphStatus = graphStatus
}

func (s *Server) finishBatchPublication(state *batchTransactionState, receipt batchTransactionReceipt) {
	if receipt.CompletedAt == nil {
		now := time.Now().UTC()
		receipt.CompletedAt = &now
	}
	tickets := s.batchSettlementTickets(receipt)
	persistErr := s.persistBatchJournal(receipt, state.physical)
	if persistErr != nil {
		if receipt.Error != "" {
			receipt.Error += "; "
		}
		receipt.Error += "terminal journal update failed: " + persistErr.Error()
	}
	var settleCtx context.Context
	var releaseSettle func()
	settle := false
	if len(tickets) > 0 {
		// DrainBackground joins the settler, so no journal write follows
		// shutdown. Without admission the journal stays pending and a replay
		// with the same ID re-admits publication.
		settleCtx, releaseSettle, settle = s.admitBackground()
	}
	if settle {
		// Transfer publication ownership before closing the original ACK.
		state.publicationOwners.Add(1)
	}
	state.publish(receipt, true)
	if settle {
		go s.settleBatchPublication(settleCtx, state, tickets, releaseSettle)
	}
	if persistErr == nil && batchReceiptCleanupSafe(receipt) {
		_ = s.cleanupBatchBackups(receipt)
	}
}

// reportBatchConflictFiles records what every file holds when neither the
// commit nor the rollback finished, so a caller can repair exactly those. The
// content decides, not how far the transaction believes it got.
func reportBatchConflictFiles(receipt *batchTransactionReceipt) {
	before, after, _, _ := classifyBatchFiles(receipt.Files)
	state := make(map[string]string, len(receipt.Files))
	for _, file := range before {
		state[file.Path] = "original"
	}
	for _, file := range after {
		state[file.Path] = "new"
	}
	written := make(map[string]bool, len(after))
	files := append([]batchTransactionFile(nil), receipt.Files...)
	for i := range files {
		if files[i].OnDisk = state[files[i].Path]; files[i].OnDisk == "" {
			files[i].OnDisk = "unknown"
		}
		written[files[i].RelativePath] = files[i].OnDisk == "new"
	}
	receipt.Files = files
	results := append([]batchEditResult(nil), receipt.Results...)
	for i := range results {
		switch {
		case written[results[i].FilePath] && (results[i].DestinationPath == "" || written[results[i].DestinationPath]):
			// Also for the item the commit failed on: its Error still says what
			// went wrong after the write.
			results[i].Status = "applied"
		case results[i].Status != "failed":
			// A journal reloaded after a restart still says "validated".
			results[i].Status = "skipped"
		}
	}
	receipt.Results, receipt.Summary = results, batchSummary(results)
}

func (receipt batchTransactionReceipt) conflictLines() string {
	var out strings.Builder
	for _, file := range receipt.Files {
		if file.OnDisk != "" {
			fmt.Fprintf(&out, "on_disk %s %s\n", file.RelativePath, file.OnDisk)
		}
	}
	return out.String()
}

func (s *Server) finishBatchTransaction(state *batchTransactionState, receipt batchTransactionReceipt, status, diskStatus, graphStatus, message string) batchTransactionReceipt {
	receipt.Status, receipt.DiskStatus, receipt.GraphStatus, receipt.Error = status, diskStatus, graphStatus, message
	if diskStatus == "conflict" {
		reportBatchConflictFiles(&receipt)
	}
	now := time.Now().UTC()
	receipt.CompletedAt = &now
	persistErr := s.persistBatchJournal(receipt, state.physical)
	if persistErr != nil {
		if state.physical != nil {
			return state.physicalRetry(fmt.Errorf("terminal journal update failed: %w", persistErr))
		}
		if receipt.Error == "" {
			receipt.Error = "terminal journal update failed: " + persistErr.Error()
		} else {
			receipt.Error += "; terminal journal update failed: " + persistErr.Error()
		}
	}
	state.publish(receipt, true)
	if persistErr == nil && batchReceiptCleanupSafe(receipt) {
		_ = s.cleanupBatchBackups(receipt)
	}
	return receipt
}

// refuseMovedBatch answers a batch whose checkout route moved between admission
// and install. Nothing is written yet, so it gets the refusal admission gives
// for the same race, and the transaction is forgotten: the client can send the
// identical request again, and a terminal "aborted" would answer that retry
// from the journal instead of running it.
func (s *Server) refuseMovedBatch(ctx context.Context, state *batchTransactionState, receipt batchTransactionReceipt, checkoutID string, cause error) (batchTransactionReceipt, error) {
	if err := s.forgetBatchJournal(receipt); err != nil {
		// The journal still owns the transaction ID, so a retry could not run.
		return s.finishBatchTransaction(state, receipt, "aborted", "unchanged", "not_started",
			fmt.Sprintf("%v; could not discard the transaction journal: %v", cause, err)), nil
	}
	refusal := errors.New(s.refuseCheckoutMutation(ctx, checkoutID, cause))
	s.batchTransactions.CompareAndDelete(receipt.TransactionID, state)
	receipt.Status, receipt.Error = "aborted", cause.Error()
	state.mu.Lock()
	state.refused = refusal
	state.mu.Unlock()
	state.publish(receipt, true)
	return receipt, refusal
}

func (s *Server) handleAtomicBatchEdit(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, batch, refusal := s.withBatchRequest(ctx, &req)
	if refusal != nil {
		return refusal, nil
	}
	if batch.mode == batchStatus {
		s.noteAcknowledgementParser(ctx, "not_applicable_text_splice")
		receipt, err := s.batchTransactionStatus(ctx, batch.id)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		response := s.batchProjectionResponse(receipt)
		if isCompact(req) {
			return mcp.NewToolResultText(fmt.Sprintf("%s %s disk=%s graph=%s\n", receipt.TransactionID, receipt.Status, receipt.DiskStatus, receipt.GraphStatus) + receipt.conflictLines() + response.referenceLine()), nil
		}
		return s.respondJSONOrTOON(ctx, req, response)
	}

	edits := batch.edits
	if batch.mode == batchPreview {
		s.noteAcknowledgementParser(ctx, "not_applicable_text_splice")
		// Paths are resolved exactly as the commit resolves them, symbol edits
		// included: without that a symbol edit has no path, and the rules that
		// compare paths — lifecycle overlap, then aliasing — see a shorter
		// batch than the one that would be committed.
		plans := s.planBatchTransaction(ctx, edits, true)
		// Lifecycle operations are re-validated against disk so the dry run
		// answers "would this commit?" rather than only "is this well-formed?".
		preflights := s.preflightBatchLifecycle(ctx, plans)
		plan := make([]map[string]any, 0, len(plans))
		// conflicts counts the lifecycle preconditions, the aliasing rule
		// across all items, and the argument failures: the first two report
		// "conflict: <err>" and the last "failed: <err>", and a caller deciding
		// whether to apply the batch needs one number covering both. It is not
		// a count of everything that would not commit — a content edit is never
		// evaluated against disk here, so an absent path, a directory, or an
		// old_string that is not there still counts as planned and refuses
		// under the lock instead.
		conflicts := 0
		for i, item := range plans {
			status := "planned"
			if item.err != "" {
				status = "failed: " + item.err
			}
			entry := map[string]any{
				"order": i + 1, "op": item.op, "id": item.edit.SymbolID,
				"path": item.file, "destination": item.destination, "status": status,
			}
			if preflight := preflights[i]; preflight != nil {
				preflight.annotate(entry, item)
			}
			if entry["status"] != "planned" {
				conflicts++
			}
			plan = append(plan, entry)
		}
		if isCompact(req) {
			var out strings.Builder
			for _, item := range plan {
				fmt.Fprintf(&out, "%s %s %s\n", item["op"], item["path"], item["status"])
			}
			return mcp.NewToolResultText(out.String()), nil
		}
		return s.respondJSONOrTOON(ctx, req, map[string]any{
			"plan": plan, "dry_run": true, "total": len(plan), "conflicts": conflicts,
		})
	}

	ctx, handoff := requestBatchHandoff(ctx, req)
	receipt, err := s.runBatchTransaction(ctx, edits, batch.id)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// Capture precedes graph publication; report the same status as the final reply.
	if handoff != nil && handoff.data != nil && handoff.version == batchHandoffV2 {
		handoff.data.GraphStatus = receipt.GraphStatus
	}
	response := s.batchProjectionResponse(receipt)
	if isCompact(req) {
		var out strings.Builder
		fmt.Fprintf(&out, "%s %s disk=%s graph=%s\n", receipt.TransactionID, receipt.Status, receipt.DiskStatus, receipt.GraphStatus)
		for _, result := range receipt.Results {
			target := result.SymbolID
			if target == "" {
				target = result.FilePath
			}
			fmt.Fprintf(&out, "%s %s %s\n", result.Op, target, result.Status)
		}
		out.WriteString(receipt.conflictLines())
		out.WriteString(response.referenceLine())
		return handoff.attach(mcp.NewToolResultText(out.String())), nil
	}
	result, err := s.respondJSONOrTOON(ctx, req, response)
	return handoff.attach(result), err
}

// batchGateBefore is the content a batch's parse gate compares a file with:
// its own bytes when it existed, else those of the file it was moved from.
func batchGateBefore(buffer *batchFileBuffer) []byte {
	switch {
	case buffer.existsBefore:
		return buffer.original
	case buffer.origin != nil:
		return buffer.origin.original
	}
	return nil
}

// batchParseGateVerdict is the gate verdict for one file the batch leaves in
// place: the projection worker's, or a fresh check when there is none.
func batchParseGateVerdict(path string, buffer *batchFileBuffer, verdicts map[string]parseGateResult) parseGateResult {
	if gate, checked := verdicts[path]; checked {
		return gate
	}
	return checkParseGate(buffer.relPath, batchGateBefore(buffer), buffer.content)
}

// batchParseGateOverrides lists the files the gate would have refused, for a
// batch that set allow_parse_errors.
func batchParseGateOverrides(buffers map[string]*batchFileBuffer, paths []string, verdicts map[string]parseGateResult) []batchParseGateFile {
	var overridden []batchParseGateFile
	for _, path := range paths {
		buffer := buffers[path]
		if buffer == nil || !buffer.existsAfter {
			continue
		}
		if gate := batchParseGateVerdict(path, buffer, verdicts); gate.Blocked {
			overridden = append(overridden, batchParseGateFile{
				Path: buffer.relPath, Language: gate.Language, OldErrors: gate.OldErrors, NewErrors: gate.NewErrors,
				BecameBinary: gate.BecameBinary, Overridden: true,
			})
		}
	}
	return overridden
}

// batchParseGateRefusal applies the pre-write parse gate edit_file uses to
// every file the batch leaves in place, before anything is journaled or
// written, and returns the first refused file (relative path) with the
// refusal. Verdicts come from the projection workers; a file without one (no
// usable projection, or a cohort over its caps) is checked here.
func batchParseGateRefusal(buffers map[string]*batchFileBuffer, paths []string, verdicts map[string]parseGateResult) (string, string) {
	for _, path := range paths {
		buffer := buffers[path]
		if buffer == nil || !buffer.existsAfter {
			continue
		}
		if gate := batchParseGateVerdict(path, buffer, verdicts); gate.Blocked {
			return buffer.relPath, parseGateError(buffer.relPath, gate) + " A retry under the same transaction_id replays this refusal: send it again with a new transaction_id."
		}
	}
	return "", ""
}
