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
	"strings"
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
	Status         json.RawMessage       `json:"later_mutation_status,omitempty"`
	Response       json.RawMessage       `json:"later_caller_response,omitempty"`
	PhysicalSHA256 string                `json:"later_physical_sha256,omitempty"`
	ExpectedLine   int                   `json:"expected_line,omitempty"`
	CaughtUp       []uint64              `json:"caught_up_generations,omitempty"`
	Elapsed        time.Duration         `json:"observation_elapsed_ns"`
	Error          string                `json:"error,omitempty"`
	Verified       bool                  `json:"verified"`
}

type sharedReceiptResponse struct {
	IsError bool `json:"isError"`
	Content []struct {
		Type, Text string
	} `json:"content"`
}

func sharedReceiptCallerError(raw json.RawMessage) bool {
	var reply struct {
		IsError bool `json:"isError"`
	}
	return json.Unmarshal(raw, &reply) == nil && reply.IsError
}

// sharedReceiptRefusal names the refusal that sends a caller to ask again, and
// returns "" for every other reply. A save published during a read voids it,
// and on a busy machine a read runs out of attempts or time. The product marks
// such a refusal as a retriable read. Two come as plain text without the mark.
func sharedReceiptRefusal(raw json.RawMessage) string {
	var reply sharedReceiptResponse
	if json.Unmarshal(raw, &reply) != nil || !reply.IsError || len(reply.Content) != 1 || reply.Content[0].Type != "text" {
		return ""
	}
	text := reply.Content[0].Text
	var typed StructuredError
	switch {
	case json.Unmarshal([]byte(text), &typed) == nil && typed.Retriable && typed.Data["retry_scope"] == "read_only":
		return string(typed.ErrorCode)
	case text == errProjectedSourceMoved.Error():
		return "source_moved"
	case strings.HasPrefix(text, "require_fresh: relations: pending "):
		return "relations_pending"
	}
	return ""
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

// verifyRefusedCallers asks once more for what the first replies refused. No
// save is left then, so a second refusal is a failure.
func (f *sharedReceiptFixture) verifyRefusedCallers(rows []*sharedReceiptOffer) {
	if !slices.ContainsFunc(rows, func(row *sharedReceiptOffer) bool { return row.err != nil && !row.finished.IsZero() }) {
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
		question := "get_callers"
		if row.callerExact {
			question = "explain_change_impact"
		}
		reason := sharedReceiptRefusal(row.content[question])
		if !ok || reason == "" {
			continue
		}
		// finished is set only after the original impact passed its own exactness
		// oracle, or was refused in a way that sends the caller to ask again.
		evidence := &sharedReceiptFollowup{Original: identity, Reason: question + ": " + reason}
		row.followup = evidence
		start := time.Now()
		err := f.verifyOwnCaller(row.agent, row.ordinal, end, evidence)
		if err == nil && !row.impactExact {
			err = f.verifyOwnImpact(row.agent, row.ordinal, end)
		}
		evidence.Elapsed = time.Since(start)
		if err != nil {
			evidence.Error = err.Error()
		} else {
			evidence.Verified = true
		}
	}
}

// sharedReceiptRest is how long nothing may happen to the file before it is at
// rest. A save's projection leaves, and its native notifications arrive, some
// milliseconds after its publication.
const sharedReceiptRest = 300 * time.Millisecond

// callersAtRest asks one single question after the last save, once the file is
// at rest. Nothing can overtake that read, so its first reply has to hold every
// offered caller exactly once, at the caller's line on disk.
func (f *sharedReceiptFixture) callersAtRest(rows []*sharedReceiptOffer) error {
	watcher, ok := f.server.currentWatcher().(*sharedReceiptWatcher)
	if !ok {
		return fmt.Errorf("the question at rest needs the fixture's own watcher")
	}
	ctx, cancel := context.WithTimeout(f.contexts[0], 10*time.Second)
	defer cancel()
	path := filepath.Join(f.root, "main.go")
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for since := time.Now(); time.Since(since) < sharedReceiptRest; {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return fmt.Errorf("the file did not come to rest: %w", ctx.Err())
		}
		if watcher.Watcher.TierState(path).Generation != 0 {
			since = time.Now()
		}
	}
	reply, err := externalVersionRegisteredCall(f.server, ctx, 700, "get_callers", sharedReceiptCallersArguments())
	if err != nil {
		return err
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return err
	}
	var answer struct {
		Truncated  bool `json:"truncated"`
		LowerBound bool `json:"lower_bound"`
		Edges      []struct {
			From, To, Kind string
			FilePath       string `json:"file_path"`
			Line           int
		}
	}
	if !sharedReceiptDecode(raw, &answer) || answer.Truncated || answer.LowerBound {
		return fmt.Errorf("the reply was refused, untyped or truncated: %s", raw)
	}
	lines := make(map[string][]int, len(rows))
	for _, edge := range answer.Edges {
		if edge.To == "main.go::Target" && edge.Kind == "calls" && edge.FilePath == "main.go" {
			lines[edge.From] = append(lines[edge.From], edge.Line)
		}
	}
	_, source, err := sharedReceiptFollowupFile(path)
	if err != nil {
		return err
	}
	for _, row := range rows {
		name := fmt.Sprintf("Stream%dEdit%02d", row.agent, row.ordinal)
		line, err := sharedReceiptFollowupLine(source, name)
		if err != nil {
			return err
		}
		if got := lines["main.go::"+name]; !slices.Equal(got, []int{line}) {
			return fmt.Errorf("%s calls the target in line %d, the reply says %v: %s", name, line, got, raw)
		}
	}
	return nil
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

func (f *sharedReceiptFixture) verifyOwnImpact(agent, ordinal int, end time.Time) error {
	ctx, cancel := context.WithDeadline(f.contexts[agent], end)
	defer cancel()
	watcher, ok := f.server.currentWatcher().(*sharedReceiptWatcher)
	if !ok {
		return fmt.Errorf("follow-up needs the fixture's own watcher")
	}
	if err := sharedReceiptAwaitNoGeneration(ctx, watcher.Watcher, filepath.Join(f.root, "main.go")); err != nil {
		return err
	}
	impact, err := sharedReceiptJSON(f.server, ctx, 800+ordinal, "explain_change_impact", sharedReceiptImpactArguments())
	if err != nil {
		return err
	}
	return sharedReceiptOwnImpact(impact, fmt.Sprintf("main.go::Stream%dEdit%02d", agent, ordinal))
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
	if s.PendingCount != nil && *s.PendingCount != 0 {
		return false
	}
	if s.Graph == "unknown" {
		// This checkout has no graph-wide authority witness. Accept the
		// conservative label only with no pending files and complete=false,
		// fresh=false (an incomplete answer is never fresh).
		// The original receipt and the independent physical edge still verify.
		return s.Fresh != nil && !*s.Fresh && s.Complete != nil && !*s.Complete && s.PendingCount != nil
	}
	if s.Fresh != nil && !*s.Fresh {
		return false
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
