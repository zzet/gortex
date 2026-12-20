package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

type sharedReceiptIdentity struct {
	Receipt   string `json:"receipt"`
	Ticket    string `json:"ticket"`
	Path      string `json:"path"`
	SHA       string `json:"content_sha256"`
	Commit    uint64 `json:"commit_seq"`
	Requested uint64 `json:"requested_generation"`
	Applied   uint64 `json:"applied_generation"`
}

type sharedReceiptFollowup struct {
	Original       sharedReceiptIdentity `json:"original_receipt"`
	Reason         string                `json:"first_refusal_reason"`
	SelectedSource uint64                `json:"selected_source_seq,omitempty"`
	Successor      uint64                `json:"newer_physical_commit_seq,omitempty"`
	FirstWaitMeta  json.RawMessage       `json:"first_watcher_wait_metadata,omitempty"`
	Status         json.RawMessage       `json:"later_mutation_status,omitempty"`
	Response       json.RawMessage       `json:"later_caller_response,omitempty"`
	PhysicalSHA256 string                `json:"later_physical_sha256,omitempty"`
	ExpectedLine   int                   `json:"expected_line,omitempty"`
	CaughtUp       []uint64              `json:"caught_up_generations,omitempty"`
	Elapsed        time.Duration         `json:"observation_elapsed_ns"`
	Error          string                `json:"error,omitempty"`
	Verified       bool                  `json:"verified"`
}

type sharedCallerPredicate struct {
	Attempt        int             `json:"attempt"`
	Site           string          `json:"site"`
	Decision       string          `json:"decision"`
	SelectedID     string          `json:"selected_id"`
	SelectedCommit uint64          `json:"selected_seq"`
	SelectedSeq    uint64          `json:"selected_source_seq"`
	CurrentID      string          `json:"current_id"`
	CurrentSeq     uint64          `json:"current_seq"`
	CurrentSource  uint64          `json:"current_source_seq"`
	Shared         json.RawMessage `json:"shared_remaining_ns"`
	Original       json.RawMessage `json:"original_remaining_ns"`
}

type sharedReceiptResponse struct {
	IsError bool `json:"isError"`
	Content []struct {
		Type, Text string
	} `json:"content"`
}

type sharedCallerEnvelope struct {
	sharedReceiptResponse
	Meta struct {
		Wait  json.RawMessage `json:"freshness"`
		Trace struct {
			First    sharedCallerPredicate   `json:"first_refusal"`
			Recovery []sharedCallerPredicate `json:"recovery_samples"`
			Overflow bool                    `json:"overflow"`
		} `json:"gortex_projection_predicate"`
	} `json:"_meta"`
}

func sharedReceiptCallerError(raw json.RawMessage) bool {
	var reply struct {
		IsError bool `json:"isError"`
	}
	return json.Unmarshal(raw, &reply) == nil && reply.IsError
}

// Identify only the two approved refusal predicates. The MCP error must carry
// no graph payload. The earlier watcher-wait metadata is a separate witness.
func sharedReceiptRefusal(raw json.RawMessage) (reason string, selected, successor uint64, wait json.RawMessage) {
	var reply sharedCallerEnvelope
	if json.Unmarshal(raw, &reply) != nil || !reply.IsError || len(reply.Content) != 1 ||
		reply.Content[0].Type != "text" || reply.Meta.Trace.Overflow {
		return "", 0, 0, nil
	}
	// The refusal is the typed retriable projection_superseded result, never
	// the plain error text.
	var typed StructuredError
	if json.Unmarshal([]byte(reply.Content[0].Text), &typed) != nil || typed.ErrorCode != ErrCodeProjectionSuperseded ||
		typed.Message != projectionSuperseded.Error() || !typed.Retriable || typed.Data["retry_scope"] != "read_only" {
		return "", 0, 0, nil
	}
	var route struct {
		GraphFreshness string `json:"graph_freshness"`
	}
	if len(reply.Meta.Wait) > 0 && (json.Unmarshal(reply.Meta.Wait, &route) != nil || route.GraphFreshness == "fresh") {
		return "", 0, 0, nil
	}
	first := reply.Meta.Trace.First
	if first.Attempt != 1 {
		return "", 0, 0, nil
	}
	newerPhysical := first.CurrentID != "" && first.CurrentID != "nil" && first.CurrentID != "UNOBSERVED" &&
		first.CurrentSeq == first.CurrentSource && first.CurrentSeq > first.SelectedSeq
	// The read-built publisher also fences against an observed empty slot.
	// Its actual nil-to-physical CAS failure has no selected source receipt.
	// The caller must instead prove the newer physical row against its own ACK.
	if first.Site == "publish.expected_owner" && first.Decision == "owner_changed" && newerPhysical &&
		first.SelectedID == "nil" && first.SelectedCommit == 0 && first.SelectedSeq == 0 {
		return "newer_physical_owner", 0, first.CurrentSeq, reply.Meta.Wait
	}
	if first.SelectedSeq == 0 ||
		first.SelectedID == "" || first.SelectedID == "nil" || first.SelectedID == "UNOBSERVED" {
		return "", 0, 0, nil
	}
	switch first.Site {
	case "bind.retain", "bind.final_validation", "projection.validation", "response.decoration":
		if first.Decision != "owner_before" && first.Decision != "owner_after" {
			return "", 0, 0, nil
		}
	case "selection.owner_before_retain":
		if first.Decision != "owner_changed_before_retain" {
			return "", 0, 0, nil
		}
	default:
		return "", 0, 0, nil
	}
	if newerPhysical {
		return "newer_physical_owner", first.SelectedSeq, first.CurrentSeq, reply.Meta.Wait
	}
	if first.CurrentID == "nil" && len(reply.Meta.Trace.Recovery) > 0 {
		sample := reply.Meta.Trace.Recovery[0]
		var shared, original int64
		if sample.Attempt == 1 && sample.Decision == "expired" &&
			(sample.Site == "recovery.entry_budget" || sample.Site == "recovery.bind_entry_budget") &&
			json.Unmarshal(sample.Shared, &shared) == nil && json.Unmarshal(sample.Original, &original) == nil &&
			shared < 0 && original > 0 {
			return "expired_projection_allowance", first.SelectedSeq, 0, reply.Meta.Wait
		}
	}
	return "", 0, 0, nil
}

type sharedReceiptStatus struct {
	Receipt         string            `json:"receipt"`
	MutationReceipt string            `json:"mutation_receipt"`
	Ticket          string            `json:"reindex_receipt"`
	Path            string            `json:"path"`
	SHA             string            `json:"content_sha256"`
	DiskStatus      string            `json:"disk_status"`
	ACKMode         string            `json:"ack_mode"`
	Commit          uint64            `json:"commit_seq"`
	Requested       uint64            `json:"reindex_generation"`
	Applied         uint64            `json:"applied_generation"`
	Tiers           map[string]string `json:"tier_state"`
}

func sharedReceiptDecode(raw json.RawMessage, value any) bool {
	var reply sharedReceiptResponse
	return json.Unmarshal(raw, &reply) == nil && !reply.IsError && len(reply.Content) > 0 &&
		reply.Content[0].Type == "text" && json.Unmarshal([]byte(reply.Content[0].Text), value) == nil
}

func (s sharedReceiptStatus) identity() sharedReceiptIdentity {
	return sharedReceiptIdentity{s.Receipt, s.Ticket, s.Path, s.SHA, s.Commit, s.Requested, s.Applied}
}

func (f *sharedReceiptFixture) followupIdentity(row *sharedReceiptOffer) (sharedReceiptIdentity, bool) {
	var ack, status sharedReceiptStatus
	if !sharedReceiptDecode(row.content["edit_file"], &ack) || !sharedReceiptDecode(row.content["mutation_status"], &status) ||
		ack.MutationReceipt != row.receipt || status.Receipt != row.receipt || row.receipt == "" ||
		ack.Ticket == "" || ack.Ticket != status.Ticket || ack.Commit == 0 || ack.Commit != status.Commit ||
		ack.SHA == "" || ack.SHA != status.SHA || ack.Path != "main.go" || status.Path != ack.Path ||
		ack.DiskStatus != mutationDiskCommitted || status.DiskStatus != mutationDiskCommitted ||
		ack.ACKMode != "local" || status.ACKMode != "local" || ack.Requested != row.generation ||
		status.Requested != row.generation || status.Applied != row.applied || row.applied < row.generation ||
		status.Tiers["relations"] != "fresh" {
		return sharedReceiptIdentity{}, false
	}
	record, found := f.server.mutationCommits.byReceipt(row.receipt)
	if !found {
		return sharedReceiptIdentity{}, false
	}
	record.mu.RLock()
	owned := record.owner == f.server && record.isPhysicalCommit() && record.commitSeq == status.Commit &&
		pathkey.MutationKey(record.absPath) == pathkey.MutationKey(filepath.Join(f.root, status.Path))
	record.mu.RUnlock()
	return status.identity(), owned
}

func (f *sharedReceiptFixture) verifyRefusedCallers(rows []*sharedReceiptOffer) {
	candidates := false
	for _, row := range rows {
		if row.err != nil && !row.finished.IsZero() && sharedReceiptCallerError(row.content["get_callers"]) {
			candidates = true
			break
		}
	}
	if !candidates {
		return
	}
	identities := make(map[uint64]sharedReceiptIdentity, len(rows))
	originals := make(map[*sharedReceiptOffer]sharedReceiptIdentity, len(rows))
	for _, row := range rows {
		if identity, ok := f.followupIdentity(row); ok {
			if _, duplicate := identities[identity.Commit]; duplicate {
				return
			}
			identities[identity.Commit] = identity
			originals[row] = identity
		}
	}
	// The last original observer has returned. Give this independent evidence
	// phase one shared absolute deadline across all of its one-shot reads.
	end := time.Now().Add(freshnessDefaultWait)
	for _, row := range rows {
		if row.population != "loaded" || row.err == nil || row.finished.IsZero() {
			continue
		}
		identity, ok := originals[row]
		reason, selected, successor, wait := sharedReceiptRefusal(row.content["get_callers"])
		if !ok || reason == "" || selected != 0 && identities[selected].Path != identity.Path ||
			successor != 0 && (successor <= identity.Commit || identities[successor].Path != identity.Path) {
			continue
		}
		// finished is set only after the original impact passed its own exactness oracle.
		evidence := &sharedReceiptFollowup{
			Original: identity, Reason: reason, SelectedSource: selected, Successor: successor, FirstWaitMeta: wait,
		}
		row.followup = evidence
		start := time.Now()
		err := f.verifyOwnCaller(row.agent, row.ordinal, end, evidence)
		evidence.Elapsed = time.Since(start)
		if err != nil {
			evidence.Error = err.Error()
		} else {
			evidence.Verified = true
		}
	}
}

func (f *sharedReceiptFixture) verifyOwnCaller(agent, ordinal int, end time.Time, evidence *sharedReceiptFollowup) error {
	ctx, cancel := context.WithDeadline(f.contexts[agent], end)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	status, err := externalVersionRegisteredCall(f.server, ctx, 500+ordinal, "mutation_status", map[string]any{
		"receipt": evidence.Original.Receipt, "format": "json", "max_bytes": 0,
	})
	if err != nil {
		return err
	}
	var current sharedReceiptStatus
	evidence.Status, err = json.Marshal(status)
	if err != nil || !sharedReceiptDecode(evidence.Status, &current) || current.identity() != evidence.Original ||
		current.DiskStatus != mutationDiskCommitted || current.ACKMode != "local" || current.Tiers["relations"] != "fresh" {
		return fmt.Errorf("follow-up status differs from the original receipt")
	}

	path := filepath.Join(f.root, evidence.Original.Path)
	before, source, err := sharedReceiptFollowupFile(path)
	if err != nil {
		return err
	}
	want := fmt.Sprintf("Stream%dEdit%02d", agent, ordinal)
	line, err := sharedReceiptFollowupLine(source, want)
	if err != nil {
		return err
	}
	evidence.ExpectedLine = line
	watcher, ok := f.server.currentWatcher().(*sharedReceiptWatcher)
	if !ok {
		return fmt.Errorf("follow-up needs the fixture's own watcher")
	}
	// Each read starts once the watcher has no admitted generation for the
	// file. A reply that reports the file's relations pending is read again
	// only when the server's own freshness snapshots for that read saw a
	// generation admitted during it; the next reply after that generation
	// publishes is scored again. The shared deadline bounds every wait.
	var verdict error
	for attempt := 1; ; attempt++ {
		if err := sharedReceiptAwaitNoGeneration(ctx, watcher.Watcher, path); err != nil {
			return errors.Join(verdict, err)
		}
		admitted := watcher.relations.generation()
		reply, err := externalVersionRegisteredCall(f.server, ctx, 600+ordinal, "get_callers", sharedReceiptCallersArguments())
		if err != nil {
			return err
		}
		evidence.Response, err = json.Marshal(reply)
		if err != nil {
			return err
		}
		verdict = sharedReceiptValidateFollowup(evidence.Response, "main.go::"+want, line)
		if !errors.Is(verdict, errSharedReceiptFollowupPending) {
			break
		}
		caught := watcher.relations.generation()
		if caught > admitted {
			evidence.CaughtUp = append(evidence.CaughtUp, caught)
		}
		if err := sharedReceiptRereadLimit(attempt, verdict, admitted, caught); err != nil {
			return err
		}
	}
	after, final, err := sharedReceiptFollowupFile(path)
	if err != nil {
		return err
	}
	physicalSHA := sha256.Sum256(source)
	if !before.matches(after) || physicalSHA != sha256.Sum256(final) {
		return fmt.Errorf("physical file changed during follow-up")
	}
	evidence.PhysicalSHA256 = fmt.Sprintf("%x", physicalSHA)
	if verdict != nil {
		return verdict
	}
	return ctx.Err()
}

// sharedReceiptFollowupReads bounds the reads of one follow-up, like the
// recovered helpers of the watched matrix and read-built retirement tests, so
// a catch-up storm fails with a message that names it instead of spinning
// until the shared deadline.
const sharedReceiptFollowupReads = 3

// sharedReceiptRereadLimit decides what follows a pending reply on read number
// attempt. Pending is read again only when a generation admitted during the
// read explains it, and only while reads remain.
func sharedReceiptRereadLimit(attempt int, verdict error, admitted, caught uint64) error {
	if caught <= admitted {
		return fmt.Errorf("%w, and no generation admitted during its read explains it", verdict)
	}
	if attempt >= sharedReceiptFollowupReads {
		return fmt.Errorf("%w, and replies after publication kept admitting catch-up generations", verdict)
	}
	return nil
}

func sharedReceiptAwaitNoGeneration(ctx context.Context, watcher *indexer.Watcher, path string) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for watcher.TierState(path).Generation != 0 {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return fmt.Errorf("the watcher kept an admitted generation for the file: %w", ctx.Err())
		}
	}
	return nil
}

func sharedReceiptFollowupFile(path string) (diskStamp, []byte, error) {
	stamp, err := statDiskStamp(path)
	if err != nil || stamp.info == nil || !stamp.info.Mode().IsRegular() {
		return diskStamp{}, nil, fmt.Errorf("follow-up physical file unavailable: %v", err)
	}
	file, err := os.Open(path)
	if err != nil {
		return diskStamp{}, nil, err
	}
	defer file.Close()
	// The held fixture uses the same 8 KiB physical witness limit as the
	// earlier failure-only observer. One extra byte detects an invalid file.
	raw, err := io.ReadAll(io.LimitReader(file, 8193))
	if err != nil || len(raw) > 8192 {
		return diskStamp{}, nil, fmt.Errorf("follow-up physical witness unavailable: %v", err)
	}
	return stamp, raw, nil
}

func sharedReceiptFollowupLine(raw []byte, symbol string) (int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", raw, parser.SkipObjectResolution)
	if err != nil {
		return 0, err
	}
	line, count := 0, 0
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != symbol || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok {
				if target, ok := call.Fun.(*ast.Ident); ok && target.Name == "Target" && len(call.Args) == 0 {
					line = fset.Position(call.Pos()).Line
					count++
				}
			}
			return true
		})
	}
	if count != 1 {
		return 0, fmt.Errorf("physical caller %s has %d exact target calls", symbol, count)
	}
	return line, nil
}

type sharedReceiptCallerFreshness struct {
	Graph        string   `json:"graph_freshness"`
	Scope        string   `json:"freshness_scope"`
	Complete     *bool    `json:"complete"`
	Fresh        *bool    `json:"fresh"`
	PendingCount *int     `json:"pending_file_count"`
	PendingFiles []string `json:"pending_files"`
}

// errSharedReceiptFollowupPending marks a reply whose only gap is a pending
// relations label for the follow-up's own file. It is never final evidence.
var errSharedReceiptFollowupPending = errors.New("relations pending for main.go")

func sharedReceiptValidateFollowup(raw json.RawMessage, own string, line int) error {
	var response struct {
		sharedReceiptCallerFreshness
		Freshness  sharedReceiptCallerFreshness `json:"freshness"`
		Truncated  bool                         `json:"truncated"`
		LowerBound bool                         `json:"lower_bound"`
		Edges      []struct {
			From, To, Kind string
			FilePath       string `json:"file_path"`
			Line           int
		}
	}
	if !sharedReceiptDecode(raw, &response) || response.Truncated || response.LowerBound {
		return fmt.Errorf("follow-up caller response was refused, untyped or truncated")
	}
	direct, nested := response.sharedReceiptCallerFreshness, response.Freshness
	if !direct.consistent() || !nested.consistent() || direct.Graph == "" && nested.Graph == "" ||
		direct.Graph != "" && nested.Graph != "" && direct.Graph != nested.Graph {
		if direct.pendingOwnFile() && nested.pendingOwnFile() ||
			direct.pendingOwnFile() && nested.Graph == "" && nested.consistent() ||
			nested.pendingOwnFile() && direct.Graph == "" && direct.consistent() {
			return fmt.Errorf("follow-up caller response has an unsupported relations state: %w", errSharedReceiptFollowupPending)
		}
		return fmt.Errorf("follow-up caller response has an unsupported relations state")
	}
	exact := 0
	for _, edge := range response.Edges {
		if edge.From == own && edge.To == "main.go::Target" && edge.Kind == "calls" {
			if edge.FilePath != "main.go" || edge.Line != line {
				return fmt.Errorf("follow-up own caller edge differs from the physical source")
			}
			exact++
		}
	}
	if exact != 1 {
		return fmt.Errorf("follow-up contains %d exact edges for %s", exact, own)
	}
	return nil
}

func (s sharedReceiptCallerFreshness) pendingOwnFile() bool {
	return s.Graph == "pending" && s.Scope == "relations" && s.Complete != nil && !*s.Complete &&
		s.PendingCount != nil && *s.PendingCount == 1 && slices.Equal(s.PendingFiles, []string{"main.go"})
}

func (s sharedReceiptCallerFreshness) consistent() bool {
	if s.Fresh != nil && !*s.Fresh || s.PendingCount != nil && *s.PendingCount != 0 {
		return false
	}
	if s.Graph == "unknown" {
		// This checkout has no graph-wide authority witness. Accept the
		// conservative label only with the watched wait and no pending files.
		// The original receipt and the independent physical edge still verify.
		return s.Fresh != nil && *s.Fresh && s.Complete != nil && !*s.Complete && s.PendingCount != nil
	}
	return (s.Graph == "" || s.Graph == "fresh") && (s.Complete == nil || *s.Complete)
}

// Hold only this fixture file's projection invalidation notifications. The
// watcher still receives and indexes all source events and owns both tickets.
func holdSharedReceiptFixtureSourceEvents(t *testing.T, watcher *sharedReceiptWatcher, registry *pendingProjections, path string) func() {
	t.Helper()
	key := pathkey.MutationKey(path)
	var mu sync.Mutex
	held, count := true, 0
	watcher.OnSourceEvent(func(eventPath string) {
		if pathkey.MutationKey(eventPath) != key {
			registry.markSuspect(eventPath)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if held {
			count++
			return
		}
		registry.markSuspect(eventPath)
	})
	release := sync.OnceFunc(func() {
		mu.Lock()
		defer mu.Unlock()
		held = false
		for range count {
			registry.markSuspect(path)
		}
		watcher.OnSourceEvent(registry.markSuspect)
		t.Logf("restored the target projection callback and replayed %d held source notifications", count)
	})
	t.Cleanup(release)
	return release
}
