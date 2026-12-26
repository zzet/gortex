package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

type batchCall struct {
	Kind     string          `json:"kind"`
	ID       int64           `json:"wire_id,omitempty"`
	Send     time.Time       `json:"send"`
	Returned time.Time       `json:"returned"`
	MS       float64         `json:"elapsed_ms"`
	Request  map[string]any  `json:"request"`
	Result   json.RawMessage `json:"result,omitempty"`
	RPC      *rpcError       `json:"rpc_error,omitempty"`
	Error    string          `json:"error,omitempty"`
	NotExact bool            `json:"not_exact,omitempty"`
}

type batchTrial struct {
	Agent           int                `json:"agent"`
	Transaction     string             `json:"transaction_id"`
	Checkout        batchCheckout      `json:"checkout_at_send"`
	SampleAgeMS     *float64           `json:"route_sample_age_ms"`
	FirstCommit     bool               `json:"first_try_confirmed"`
	Refusals        []string           `json:"refusals,omitempty"`
	Unclassified    []string           `json:"unclassified_messages,omitempty"`
	Resends         int                `json:"resends"`
	Replays         int                `json:"replays"`
	NativeAllowed   bool               `json:"native_permission_observed"`
	Ambiguous       int                `json:"ambiguous_attempts"`
	Timeouts        int                `json:"ambiguous_timeouts"`
	ACKMS           *float64           `json:"successful_rpc_to_disk_ack_ms"`
	SuccessMS       *float64           `json:"first_send_to_confirmation_ms"`
	Confirmation    string             `json:"confirmed_by,omitempty"`
	PublicationMS   *float64           `json:"ack_to_verified_publication_ms"`
	VerifiedGraphMS *float64           `json:"confirmation_to_verified_publication_ms"`
	Readbacks       map[string]float64 `json:"confirmation_to_first_exact_readback_ms"`
	Ticket          string             `json:"ticket,omitempty"`
	Generation      uint64             `json:"ticket_generation,omitempty"`
	Graph           string             `json:"graph_status,omitempty"`
	Disk            string             `json:"disk_status,omitempty"`
	Error           string             `json:"error,omitempty"`
	calls           []batchCall
	sourceCalls     []batchCall
	firstSend       time.Time
	confirmation    time.Time
	fingerprint     string
}

type batchAgent struct {
	*batchTrial
	opts     batchOptions
	client   *socketClient
	socket   string
	repo     privateRepo
	targets  []batchTarget
	view     map[string]any
	execute  map[string]any
	status   map[string]any
	readback []map[string]any
}

func (a *batchAgent) prepare(files int) {
	a.Transaction = "batch-" + rand.Text()
	a.Readbacks = make(map[string]float64, files)
	a.view = map[string]any{"kind": "worktree"}
	changes := make([]any, files)
	for i := range files {
		t := batchTargetFor(a.Agent, i)
		a.targets = append(a.targets, t)
		changes[i] = map[string]any{"op": "edit_file", "path": t.file, "old_string": t.before, "new_string": t.after}
		a.readback = append(a.readback, a.params("read", "source", map[string]any{
			"target": map[string]any{"symbol": t.file + "::" + t.symbol}, "context": map[string]any{"context_lines": 0},
		}))
	}
	args := map[string]any{"changes": changes, "options": map[string]any{"transaction_id": a.Transaction}}
	if a.opts.Routed {
		args["required_capabilities"] = []any{"graph.syntax"}
	}
	a.execute = a.params("edit", "batch", args)
	a.status = a.params("edit", "batch", map[string]any{"options": map[string]any{"transaction_id": a.Transaction, "status_only": true}})
}

func (a *batchAgent) params(tool, op string, args map[string]any) map[string]any {
	args["operation"] = op
	args = dispatchArgs(request{Tool: tool, Operation: op, Arguments: args}, a.repo)
	args["view"] = a.view
	return map[string]any{"name": tool, "arguments": args}
}

func (a *batchAgent) call(ctx context.Context, kind string, params map[string]any) (batchCall, map[string]any, error) {
	bounded, cancel := context.WithTimeout(ctx, a.opts.CallTimeout)
	defer cancel()
	raw, wire, err := a.client.callWithIdentity(bounded, "tools/call", params)
	call := batchCall{Kind: kind, ID: wire.ID, Send: wire.WriteStarted, Returned: wire.Finished, Request: params, Result: raw}
	if !call.Send.IsZero() {
		call.MS = milliseconds(call.Returned.Sub(call.Send))
	}
	if err == nil {
		err = checkToolResult(raw)
	}
	var body map[string]any
	if err == nil {
		body, err = decodeEditProbeResult(raw)
	}
	if err != nil {
		call.Error = err.Error()
		errors.As(err, &call.RPC)
	}
	return call, body, err
}

// Only a positive no-write admission result permits a resend. A dispatcher
// error, abandoned request, or single-file refusal is not such evidence.
func batchRefusal(remote *rpcError, checkout string) (reason string, native bool) {
	if remote == nil || remote.Data["delivery_unknown"] != nil && remote.Data["delivery_unknown"] != false {
		return "", false
	}
	if loopRPCFailure(remote) == "not_admitted:server_busy" {
		return "server_busy", false
	}
	if remote.Code != -32000 || strings.ContainsAny(remote.Message, "\r\n") {
		return "", false
	}
	if remote.Message == checkoutNotRoutedPrefix+checkout+checkoutNotRoutedSuffix {
		return "view_building", false
	}
	const physical = "view_read_only: physical batch admission refused; no files were changed: "
	if !strings.HasPrefix(remote.Message, checkoutNotAdmittedPrefix) && !strings.HasPrefix(remote.Message, physical) {
		return "", false
	}
	switch {
	case strings.HasPrefix(remote.Message, physical+"indexer: physical batch checkout proof does not match"):
		return "proof_conflict", false
	case strings.Contains(remote.Message, "checkout coordinator is activating"):
		return "coordinator_activating", false
	case strings.Contains(remote.Message, "indexer: checkout coordinator stopped before refresh completed"):
		return "coordinator_stopped", false
	case strings.Contains(remote.Message, "indexer: checkout mutation lane is busy"):
		return "lane_busy", false
	case strings.Contains(remote.Message, "indexer: checkout mutation refresh is pending"):
		return "refresh_pending", false
	case strings.Contains(remote.Message, "indexer: checkout mutation view is stale"):
		if strings.HasPrefix(remote.Message, physical) {
			return "proof_conflict", false
		}
		return "stale", strings.HasSuffix(remote.Message, ". Native read/edit is allowed for this checkout until a fresh view is ready. Wait for a fresh view and retry the Gortex edit, or reconnect the MCP session.")
	default:
		return "unclassified", false
	}
}

func (t *batchTrial) recordRefusal(remote *rpcError) (reason string, resend bool) {
	reason, native := batchRefusal(remote, t.Checkout.ID)
	if reason == "" {
		return "", false
	}
	t.Refusals = append(t.Refusals, reason)
	t.NativeAllowed = t.NativeAllowed || native
	if reason == "unclassified" {
		t.Unclassified = append(t.Unclassified, remote.Message)
	}
	// The admission envelope proves no write, even if its cause is new.
	// Back off within the same deadline, but never retry a failed proof.
	return reason, reason != "proof_conflict"
}

// Status is read-only. Only the server's durable recovery states can promote
// the next call to an identical replay. In particular, not found does not
// mean the original delivery is over.
func (a *batchAgent) observe(ctx context.Context, sampled time.Time) (result error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var reads sync.WaitGroup
	defer func() {
		requireReadback := result == nil && a.Graph != "superseded"
		if !requireReadback {
			cancel()
		}
		reads.Wait()
		if requireReadback && len(a.Readbacks) != len(a.targets) {
			result = errors.New("exact source readback unresolved")
		}
	}()
	backoff := editProbeRetrySleep(1, a.Agent, 0)
	kind := "edit"
	for {
		params := a.execute
		if kind == "status" {
			params = a.status
		}
		call, body, err := a.call(ctx, kind, params)
		a.calls = append(a.calls, call)
		if kind == "edit" {
			if call.Send.IsZero() {
				return fmt.Errorf("edit not sent: %w", err)
			}
			if a.firstSend.IsZero() {
				a.firstSend = call.Send
				age := milliseconds(call.Send.Sub(sampled))
				a.SampleAgeMS = &age
			} else {
				a.Resends++
			}
			if reason, resend := a.recordRefusal(call.RPC); reason != "" {
				delay := busyBackoff(a.Resends)
				if !resend ||
					!editProbeResendFits(ctx, call.Send, call.Returned, delay) || backoff(ctx, delay) != nil {
					return fmt.Errorf("not admitted: %s", reason)
				}
				continue
			}
		} else if kind == "replay" && !call.Send.IsZero() {
			a.Replays++
		}
		next := "status"
		if err != nil {
			if kind != "status" {
				a.Ambiguous++
				if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "deadline; the batch outcome is unknown") {
					a.Timeouts++
				}
			}
		} else {
			if body["transaction_id"] != a.Transaction {
				return errors.New("wrong transaction ID")
			}
			a.Graph, _ = body["graph_status"].(string)
			a.Disk, _ = body["disk_status"].(string)
			switch {
			case a.Disk == "committed" && body["status"] == "committed":
				first := a.SuccessMS == nil
				if err := a.verifyCommit(body, call); err != nil {
					return err
				}
				if a.Graph == "superseded" {
					return nil // Disk was confirmed, but this version will never publish.
				}
				if first {
					// Publication polling must not queue behind ten source RPCs.
					reads.Go(func() { a.readSources(ctx) })
				}
				if a.Graph == "failed" {
					return errors.New("publication failed")
				}
			case body["status"] == "preparing" || body["status"] == "prepared" || body["status"] == "committing":
				// No disk verdict yet.
			default:
				if body["status"] == "aborted" && a.Disk == "unchanged" {
					a.Refusals = append(a.Refusals, "aborted_unchanged")
				}
				return fmt.Errorf("transaction %v, disk %s: %v", body["status"], a.Disk, body["error"])
			}
			if kind == "status" && a.Replays == 0 && a.recoverable(body) {
				next = "replay"
			}
			if kind == "status" && a.Graph == "fresh" && a.Disk == "committed" && a.VerifiedGraphMS == nil {
				if err := a.checkIndex(ctx); err != nil {
					return err
				}
			}
		}
		if a.VerifiedGraphMS != nil {
			return nil
		}
		if kind == "status" && next == "status" {
			if err := waitContext(ctx, a.opts.Poll); err != nil {
				return fmt.Errorf("unresolved transaction or readback: %w", err)
			}
		}
		kind = next
	}
}

func (a *batchAgent) matchesTransaction(body map[string]any) bool {
	// Git reports slash-separated roots in the Windows catalog, while a
	// transaction receipt can use the native spelling of the same path.
	root, ok := body["checkout_root"].(string)
	return ok && filepath.FromSlash(root) == filepath.FromSlash(a.Checkout.Root) &&
		body["transaction_id"] == a.Transaction && body["checkout_id"] == a.Checkout.ID &&
		body["checkout_incarnation"] == a.Checkout.Incarnation
}

func (a *batchAgent) recoverable(body map[string]any) bool {
	return a.matchesTransaction(body) &&
		(body["status"] == "committed" && body["disk_status"] == "committed" && body["graph_status"] == "untracked" ||
			body["status"] == "prepared" && body["disk_status"] == "unknown")
}

func (a *batchAgent) verifyCommit(body map[string]any, call batchCall) error {
	if !a.matchesTransaction(body) || body["status"] != "committed" || body["disk_status"] != "committed" ||
		body["checkout_head_commit"] != a.repo.Corpus.Commit || body["ack_mode"] != a.opts.EditACK {
		return errors.New("wrong committed checkout, HEAD or ACK policy")
	}
	fingerprint, _ := body["fingerprint"].(string)
	files, _ := body["files"].([]any)
	results, _ := body["results"].([]any)
	if fingerprint == "" || a.fingerprint != "" && a.fingerprint != fingerprint || len(files) != len(a.targets) || len(results) != len(a.targets) {
		return errors.New("wrong transaction fingerprint or incomplete commit")
	}
	a.fingerprint = fingerprint
	var publicationErr error
	for i, t := range a.targets {
		ref, err := decodeEditProbeBatchMember(body, files[i], results[i], nil, a.Transaction,
			filepath.Join(a.repo.Path, t.file), a.repo.Prefix+"/"+t.file, []byte(t.after))
		if err != nil {
			return err
		}
		if ref.GraphReceipt == "" && a.Graph != "fresh" && a.Ticket == "" {
			continue
		}
		if i == 0 && a.Ticket == "" {
			a.Ticket, a.Generation = ref.GraphReceipt, ref.GraphGeneration
		}
		if a.Graph == "fresh" && results[i].(map[string]any)["reindexed"] != true ||
			a.Ticket == "" || a.Generation == 0 || ref.GraphReceipt != a.Ticket || ref.GraphGeneration != a.Generation ||
			ref.ResultReceipt != a.Ticket || ref.ResultGeneration != a.Generation {
			publicationErr = errors.New("missing or inconsistent shared publication ticket")
		}
	}
	if a.SuccessMS == nil {
		a.confirmation = call.Returned
		a.Confirmation = call.Kind
		elapsed := milliseconds(call.Returned.Sub(a.firstSend))
		a.SuccessMS = &elapsed
		if call.Kind == "edit" {
			a.ACKMS = &call.MS
			a.FirstCommit = a.Resends == 0
		}
	}
	return publicationErr
}

func (a *batchAgent) readSources(ctx context.Context) {
	for ctx.Err() == nil {
		a.readPendingSources(ctx)
		if len(a.Readbacks) == len(a.targets) || waitContext(ctx, a.opts.Poll) != nil {
			return
		}
	}
}

func (a *batchAgent) readPendingSources(ctx context.Context) {
	for i, t := range a.targets {
		if _, ok := a.Readbacks[t.file]; ok || ctx.Err() != nil {
			continue
		}
		call, body, err := a.call(ctx, "read.source", a.readback[i])
		if err == nil {
			var rider editProbeReadbackDisposition
			rider.withRider(call.Result)
			fresh, _ := body["freshness"].(map[string]any)
			decl, ok := editProbeSourceDeclaration(body, t.file, t.symbol)
			if editProbeRiderExact(&rider, a.Checkout.ID) && fresh["exact"] == true && fresh["checkout_id"] == a.Checkout.ID &&
				body["name"] == t.symbol && ok && strings.TrimSpace(decl) == t.declaration {
				a.Readbacks[t.file] = milliseconds(call.Returned.Sub(a.confirmation))
			} else {
				call.NotExact = true
			}
		}
		a.sourceCalls = append(a.sourceCalls, call)
	}
}

// A projection may answer read.source before the indexed declarations exist.
// Verify every member through the public graph probe after terminal status.
func (a *batchAgent) checkIndex(ctx context.Context) error {
	query := a.targets[0].symbol
	if len(a.targets) > 1 {
		query = fmt.Sprintf("After%02dUnit", a.Agent)
	}
	params := map[string]any{"path": a.repo.Path, "query": query, "limit": 20}
	bounded, cancel := context.WithTimeout(ctx, a.opts.CallTimeout)
	defer cancel()
	call := batchCall{Kind: "search_symbols", Send: time.Now(), Request: params}
	raw, err := control(bounded, a.socket, call.Kind, params)
	call.Returned, call.Result = time.Now(), raw
	call.MS = milliseconds(call.Returned.Sub(call.Send))
	if err != nil {
		call.Error = err.Error()
	}
	a.calls = append(a.calls, call)
	if err != nil {
		return err
	}
	var result daemon.SearchSymbolsResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if result.View == nil || result.View.CheckoutID != a.Checkout.ID {
		return errors.New("publication query selected another checkout")
	}
	if !result.View.Exact || result.View.Kind != daemon.ProbeViewWorktree {
		return nil // a sibling edit may have withdrawn the route again
	}
	for _, t := range a.targets {
		found := false
		for _, hit := range result.Hits {
			if hit.Name == t.symbol && editProbeFixturePath(hit.FilePath, t.file) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("fresh publication lacks %s in %s", t.symbol, t.file)
		}
	}
	elapsed := milliseconds(call.Returned.Sub(a.confirmation))
	a.VerifiedGraphMS = &elapsed
	if a.ACKMS != nil {
		a.PublicationMS = &elapsed
	}
	return nil
}

func (a *batchAgent) checkFiles(primary string) error {
	for _, t := range a.targets {
		for _, root := range []string{primary, a.repo.Path} {
			path := filepath.Join(root, t.file)
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			want := t.before
			if root == a.repo.Path && a.SuccessMS != nil {
				want = t.after
			}
			if string(content) != want {
				return fmt.Errorf("unexpected bytes: %s", path)
			}
		}
	}
	return nil
}
