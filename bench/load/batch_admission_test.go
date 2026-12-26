package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

func TestBatchAdmissionMatrixAndTargets(t *testing.T) {
	type key struct {
		state, topology string
		agents, files   int
	}
	seen := map[key]bool{}
	for _, c := range batchMatrix(batchOptions{State: "both", Topology: "both"}) {
		k := key{c.State, c.Topology, c.Agents, c.Files}
		if seen[k] {
			t.Fatalf("duplicate cell %+v", k)
		}
		if want := c.Topology == "shared" && c.Agents > 1; c.Stress != want {
			t.Errorf("cell %+v: stress=%t, want %t", k, c.Stress, want)
		}
		seen[k] = true
	}
	for _, state := range []string{"first", "active"} {
		for _, topology := range []string{"independent", "shared"} {
			for _, agents := range []int{1, 8, 32} {
				for _, files := range []int{1, 10} {
					if !seen[key{state, topology, agents, files}] {
						t.Fatalf("missing %s/%s/%d/%d", state, topology, agents, files)
					}
				}
			}
		}
	}
	paths, markers := map[string]bool{}, map[string]bool{}
	size := len(batchTargetFor(0, 0).before)
	for agent := range 32 {
		for member := range 10 {
			target := batchTargetFor(agent, member)
			if paths[target.file] || markers[target.symbol] || target.before == target.after || len(target.before) != size || len(target.after) != size {
				t.Fatalf("overlap or size drift at %d/%d: %+v", agent, member, target)
			}
			paths[target.file], markers[target.symbol] = true, true
		}
	}
}

func TestBatchAdmissionBarrier(t *testing.T) {
	repos := []privateRepo{{Path: "primary"}, {Path: "one"}, {Path: "two"}}
	var catalog batchCatalog
	if err := json.Unmarshal([]byte(`{"families":[{"family_id":"f","primary_repo_prefix":"sample","primary_graph_id":"g","checkouts":[
		{"root_path":"primary","checkout_id":"p","incarnation":"ip","state":"checkout_ready","effective_mode":"dedicated"},
		{"root_path":"two","checkout_id":"b","incarnation":"ib","state":"checkout_ready","effective_mode":"automatic","coordinator_live":true,"route":{"state":"active","ready":true,"dirty_generation_id":17}},
		{"root_path":"one","checkout_id":"a","incarnation":"ia","state":"checkout_ready","effective_mode":"automatic","coordinator_live":true}
	]}]}`), &catalog); err != nil {
		t.Fatal(err)
	}
	counters, err := batchCounters(json.RawMessage(`{"views":{"counters":{"views_family_inventory_seconds{outcome=ok}|count":1}}}`))
	if err != nil {
		t.Fatal(err)
	}
	b := batchBarrier{Registered: 4, counters: counters}
	if _, ok := b.match(catalog, repos, "f", 3); ok {
		t.Fatal("live flags bypassed registry delta")
	}
	b.Registered = 5
	rows, ok := b.match(catalog, repos, "f", 3)
	if !ok || rows[1].ID != "a" || rows[2].ID != "b" || allBatchRoutesActive(rows[1:]) {
		t.Fatalf("bad registration or cold route: %+v", rows)
	}
	rows[1].Route = &batchRoute{Ready: true, State: "active"}
	if allBatchRoutesActive(rows[1:]) {
		t.Fatal("accepted active state without a published dirty generation")
	}
	rows[1].Route.Dirty = 1
	if !allBatchRoutesActive(rows[1:]) {
		t.Fatal("both routes should now be ready")
	}
	link := &catalog.Families[0].Checkouts[1]
	link.ID = "a"
	if _, ok := b.match(catalog, repos, "f", 3); ok {
		t.Fatal("duplicate checkout ID counted as independent")
	}
	link.ID, link.Root = "b", "sibling"
	if _, ok := b.match(catalog, repos, "f", 3); ok {
		t.Fatal("unrelated live sibling counted as expected root")
	}
	link.Root, link.Live = "two", false
	if _, ok := b.match(catalog, repos, "f", 3); ok {
		t.Fatal("registry count substituted for per-checkout liveness")
	}
}

func TestBatchAdmissionRefusalSafety(t *testing.T) {
	const physical = "view_read_only: physical batch admission refused; no files were changed: "
	const stale = "indexer: checkout mutation view is stale"
	const permission = ". Native read/edit is allowed for this checkout until a fresh view is ready. Wait for a fresh view and retry the Gortex edit, or reconnect the MCP session."
	for _, tc := range []struct {
		message string
		unknown bool
		reason  string
		native  bool
	}{
		{physical + "indexer: checkout mutation lane is busy; retry", false, "lane_busy", false},
		{physical + "indexer: checkout mutation lane is busy; retry: checkout coordinator is activating; retry admission", false, "coordinator_activating", false},
		{physical + "checkout coordinator is activating; retry recovery", false, "coordinator_activating", false},
		{physical + "new cause\nmore text", false, "", false},
		{physical + stale + permission, false, "proof_conflict", false},
		{checkoutNotAdmittedPrefix + stale + permission, false, "stale", true},
		{checkoutNotAdmittedPrefix + stale + permission, true, "", false},
		{byteNotAdmittedPrefix + stale, false, "", false},
		{checkoutNotRoutedPrefix + "other" + checkoutNotRoutedSuffix, false, "", false},
		{checkoutNotRoutedPrefix + "own" + checkoutNotRoutedSuffix, false, "view_building", false},
		{"transaction not found: no admission recorded", false, "", false},
		{"deadline; the batch outcome is unknown" + permission, false, "", false},
	} {
		remote := &rpcError{Code: -32000, Message: tc.message, Data: map[string]any{"delivery_unknown": tc.unknown}}
		reason, native := batchRefusal(remote, "own")
		if reason != tc.reason || native != tc.native {
			t.Errorf("%q: reason=%q native=%t", tc.message, reason, native)
		}
	}
	for _, unknown := range []bool{false, true} {
		reason, _ := batchRefusal(&rpcError{Code: -32002, Data: map[string]any{"outcome": "server_busy", "delivery_unknown": unknown}}, "own")
		if (reason == "server_busy") == unknown {
			t.Errorf("delivery_unknown=%t: %q", unknown, reason)
		}
	}
}

func TestBatchAdmissionUnclassifiedRefusals(t *testing.T) {
	const physical = "view_read_only: physical batch admission refused; no files were changed: "
	cell := batchCell{Trials: []batchTrial{{}}}
	trial := &cell.Trials[0]
	for i, prefix := range []string{physical, checkoutNotAdmittedPrefix} {
		message := prefix + "new admission policy"
		remote := &rpcError{Code: -32000, Message: message}
		if reason, resend := trial.recordRefusal(remote); reason != "unclassified" || !resend || trial.NativeAllowed {
			t.Fatalf("no-write refusal %q: reason=%q resend=%t native=%t", message, reason, resend, trial.NativeAllowed)
		}
		if len(trial.Unclassified) != i+1 || trial.Unclassified[i] != message {
			t.Fatalf("lost original message: %q", trial.Unclassified)
		}
		remote.Data = map[string]any{"delivery_unknown": true}
		if reason, resend := trial.recordRefusal(remote); reason != "" || resend {
			t.Fatalf("unknown delivery classified as %q, resend=%t", reason, resend)
		}
	}
	const mismatch = "indexer: physical batch checkout proof does not match"
	conflicts := []string{"indexer: checkout mutation view is stale", mismatch, mismatch + ": HEAD moved during capture"}
	for _, cause := range conflicts {
		conflict := &rpcError{Code: -32000, Message: physical + cause}
		if reason, resend := trial.recordRefusal(conflict); reason != "proof_conflict" || resend {
			t.Fatalf("%q: reason=%q resend=%t", cause, reason, resend)
		}
	}
	cell.summarize()
	if got := cell.Summary["not_ready"].Refusals; got["unclassified"] != 2 || got["proof_conflict"] != len(conflicts) || len(got) != 2 {
		t.Fatalf("wrong refusal counts: %v", got)
	}
}

func TestBatchAdmissionRequestCounts(t *testing.T) {
	sent := time.Unix(100, 0)
	busy := &rpcError{Code: -32002, Data: map[string]any{"outcome": "server_busy", "delivery_unknown": false}}
	raw := json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"view_building: not ready"}]}`)
	refused := checkToolResult(raw).(*rpcError)
	counts := make(batchRequests)
	counts.add([]batchCall{
		{Kind: "status", Send: sent, RPC: busy, Error: busy.Error()},
		{Kind: "read.source", Send: sent, RPC: refused, Result: raw, Error: refused.Error()},
		{Kind: "read.source", Send: sent, Error: "deadline exceeded"},
		{Kind: "read.source", Send: sent, NotExact: true},
	})
	counts.add([]batchCall{
		{Kind: "status", Error: "closed before write"},
		{Kind: "status", Send: sent},
		{Kind: "read.source", Send: sent},
	})
	if got := counts["status"]; got != (batchRequestCount{Attempts: 3, Refused: 1, NotSent: 1}) {
		t.Fatalf("status: %+v", got)
	}
	if got := counts["read.source"]; got != (batchRequestCount{Attempts: 4, Refused: 1, Failed: 1, NotExact: 1}) {
		t.Fatalf("read.source: %+v", got)
	}
}

func TestBatchAdmissionRecoveryAndClocks(t *testing.T) {
	root := t.TempDir()
	origin := time.Unix(100, 0)
	trial := batchTrial{Transaction: "tx", Checkout: batchCheckout{ID: "own", Incarnation: "inc", Root: filepath.ToSlash(root)}, firstSend: origin}
	a := batchAgent{batchTrial: &trial, opts: batchOptions{EditACK: "local"}, repo: privateRepo{Path: root, Prefix: "sample", Corpus: Corpus{Commit: "head"}}}
	body := map[string]any{"transaction_id": "tx", "checkout_id": "own", "checkout_incarnation": "inc", "checkout_root": root,
		"checkout_head_commit": "head", "ack_mode": "local", "fingerprint": "identity", "status": "prepared", "disk_status": "unknown"}
	if a.recoverable(nil) || !a.recoverable(body) {
		t.Fatal("missing admission and prepared/unknown require different recovery")
	}
	body["checkout_root"] = filepath.Join(root, "another")
	if a.recoverable(body) {
		t.Fatal("authorized replay for a different root")
	}
	body["checkout_root"] = root
	body["checkout_id"] = "sibling"
	if a.recoverable(body) {
		t.Fatal("authorized replay for a sibling")
	}
	body["checkout_id"], body["status"], body["disk_status"], body["graph_status"] = "own", "committed", "committed", "untracked"
	if !a.recoverable(body) {
		t.Fatal("lost ticket must allow identical replay")
	}
	body["graph_status"], a.Graph = "fresh", "fresh"
	if a.recoverable(body) {
		t.Fatal("fresh status authorized another write")
	}
	var files, results []any
	for i := range 2 {
		target := batchTargetFor(0, i)
		a.targets = append(a.targets, target)
		rel := "sample/" + target.file
		files = append(files, map[string]any{"path": filepath.Join(root, target.file), "relative_path": rel,
			"after_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(target.after))), "reindex_receipt": "shared", "reindex_generation": json.Number("4")})
		results = append(results, map[string]any{"op": "edit_file", "status": "applied", "path": rel,
			"reindexed": true, "reindex_receipt": "shared", "reindex_generation": json.Number("4")})
	}
	body["files"], body["results"] = files, results
	call := batchCall{Kind: "status", Returned: origin.Add(25 * time.Millisecond), MS: 2}
	if err := a.verifyCommit(body, call); err != nil {
		t.Fatal(err)
	}
	if a.FirstCommit || a.ACKMS != nil || a.SuccessMS == nil || *a.SuccessMS != 25 || a.Ticket != "shared" {
		t.Fatal("counted a status reconciliation as a fast edit ACK")
	}
	results[1].(map[string]any)["reindex_receipt"] = "different"
	if err := a.verifyCommit(body, call); err == nil {
		t.Fatal("accepted split publication")
	}
	results[1].(map[string]any)["reindex_receipt"] = "shared"
	files[1].(map[string]any)["after_sha256"] = files[0].(map[string]any)["after_sha256"]
	if err := a.verifyCommit(body, call); err == nil {
		t.Fatal("accepted wrong after-image on last member")
	}
}

func TestBatchAdmissionSuperseded(t *testing.T) {
	root := t.TempDir()
	cell := batchCell{Files: 1, Trials: []batchTrial{{Checkout: batchCheckout{ID: "own", Incarnation: "inc", Root: root}}}}
	a := batchAgent{batchTrial: &cell.Trials[0], opts: batchOptions{EditACK: "local", CallTimeout: time.Second, Poll: time.Millisecond},
		repo: privateRepo{Path: root, Prefix: "sample", Corpus: Corpus{Commit: "head"}}}
	a.prepare(1)
	target := a.targets[0]
	rel := "sample/" + target.file
	body := map[string]any{"transaction_id": a.Transaction, "checkout_id": "own", "checkout_incarnation": "inc", "checkout_root": root,
		"checkout_head_commit": "head", "ack_mode": "local", "fingerprint": "identity", "status": "committed", "disk_status": "committed",
		"files": []any{map[string]any{"path": filepath.Join(root, target.file), "relative_path": rel,
			"after_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(target.after)))}},
		"results": []any{map[string]any{"op": "edit_file", "status": "applied", "path": rel}}, "graph_status": "pending"}
	pending := stubContent(body)
	body["graph_status"] = "superseded"
	superseded := stubContent(body)
	a.client = searchSequenceClient(t, func(frame stubFrame) any {
		if frame.Params["name"] != "edit" {
			// Pending reads and their cancellation notifications carry no commit.
			return stubContent(map[string]any{})
		}
		args := frame.Params["arguments"].(map[string]any)
		if args["options"].(map[string]any)["status_only"] == true {
			return superseded
		}
		return pending
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := a.observe(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	cell.summarize()
	s := cell.Summary["not_ready"]
	if len(a.calls) != 2 || s.Superseded != 1 || s.Failed != 0 || s.Verified != 0 || s.Unpublished != 0 || s.Unread != 0 ||
		s.ACK.Count != 1 || s.Success.Count != 1 || s.Publication.Count != 0 || s.Readback.Count != 0 {
		t.Fatalf("superseded after ACK: %d calls, summary %+v", len(a.calls), s)
	}
}

func TestBatchAdmissionDenominators(t *testing.T) {
	ack, success, pub := 4.0, 31.0, 7.0
	cell := batchCell{Files: 1, State: "first", Trials: []batchTrial{
		{Refusals: []string{"view_building"}, Error: "refused"},
		{Timeouts: 1, Ambiguous: 1, SuccessMS: &success, Error: "pending"},
		{Resends: 1, Refusals: []string{"lane_busy"}, ACKMS: &ack, SuccessMS: &success, PublicationMS: &pub, VerifiedGraphMS: &pub, Readbacks: map[string]float64{"a.go": 2}},
		{Checkout: batchCheckout{Route: &batchRoute{State: "active", Ready: true, Dirty: 2}}, FirstCommit: true, ACKMS: &ack, SuccessMS: &ack, Error: "index missing"},
	}}
	cell.summarize()
	s := cell.Summary["not_ready"]
	if cell.Misses != 1 || cell.Summary["active"].FirstCommit != 1 || s.Offered != 3 || s.FirstCommit != 0 || s.Verified != 1 || s.Failed != 2 ||
		s.Unconfirmed != 1 || s.Unpublished != 1 || s.Unread != 1 || s.Resends != 1 || s.Timeouts != 1 || s.NativeExecuted != 0 || s.NativeAllowed != 0 ||
		s.ACK.Count != 1 || *s.ACK.P95.Value != 4 || s.Success.Count != 2 || *s.Success.P50.Value != 31 || s.Publication.Count != 1 || s.Readback.Count != 1 {
		t.Fatalf("mixed offers, misses or clocks: %+v", cell.Summary)
	}
}

func TestBatchAdmissionLaneHolds(t *testing.T) {
	origin := time.Unix(100, 0)
	at := func(ms int) time.Time { return origin.Add(time.Duration(ms) * time.Millisecond) }
	hold := func(kind, checkout string, since int64, held float64) *daemon.BuildLaneHolderStatus {
		return &daemon.BuildLaneHolderStatus{Kind: kind, CheckoutID: checkout, SinceUnixMS: since, HeldForMS: held}
	}
	var lane batchLane
	for _, sample := range []struct {
		sent, returned int
		holder         *daemon.BuildLaneHolderStatus
	}{
		{0, 2, nil},
		{30, 32, hold("undeclared", "", 10, 21)},
		{60, 64, hold("checkout_cycle", "burst", 10, 52)}, // the same hold, named late
		{90, 95, hold("checkout_cycle", "own", 80, 12)},   // no idle sample between two holders
		{120, 121, nil},
		{150, 151, nil},
	} {
		lane.observe(sample.holder, at(sample.sent), at(sample.returned))
	}
	lane.summarize("own")
	if lane.Samples != 6 || lane.MaxGapMS != 35 || len(lane.Holds) != 2 {
		t.Fatalf("samples: %+v", lane)
	}
	if h := lane.Longest; h == nil || h.Kind != "checkout_cycle" || h.Checkout != "burst" || h.HeldMS != 52 || h.AtMostMS != 87 {
		t.Fatalf("longest hold: %+v", h)
	}
	if h := lane.Neighbour; h == nil || h.Checkout != "own" || h.HeldMS != 12 || h.AtMostMS != 43 {
		t.Fatalf("neighbour hold: %+v", h)
	}
}
