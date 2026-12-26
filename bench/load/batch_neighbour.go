package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

const batchNeighbourIdleEdits = 5

// batchNeighbour is another agent in a checkout of its own. It makes one
// single-file edit after another while the batches run, each after the last one
// is in the index, and then a few more on the idle daemon to compare with.
type batchNeighbour struct {
	Checkout      batchCheckout                    `json:"checkout"`
	Edits         []batchNeighbourEdit             `json:"edits"`
	Lane          batchLane                        `json:"build_lane"`
	Summary       map[string]batchNeighbourSummary `json:"summary"`
	BurstRequests batchRequests                    `json:"burst_requests"`
	IdleRequests  batchRequests                    `json:"idle_requests"`
	edit          batchTarget
	calls         []batchCall
	opts          batchOptions
	client        *socketClient
	socket        string
	repo          privateRepo
	burstFrom     time.Time
}

type batchNeighbourEdit struct {
	Phase       string   `json:"phase"`
	StartMS     float64  `json:"sent_after_burst_start_ms"`
	Refusals    []string `json:"refusals,omitempty"`
	ACKMS       *float64 `json:"first_send_to_disk_ack_ms"`
	ReadbackMS  *float64 `json:"ack_to_exact_readback_ms"`
	PublishedMS *float64 `json:"ack_to_verified_publication_ms"`
	Error       string   `json:"error,omitempty"`
}

type batchNeighbourSummary struct {
	Edits       int          `json:"edits"`
	Failed      int          `json:"failed"`
	Refused     int          `json:"refused_attempts"`
	ACK         Distribution `json:"first_send_to_disk_ack"`
	Readback    Distribution `json:"ack_to_exact_readback"`
	Publication Distribution `json:"ack_to_verified_publication"`
}

// batchLane is what status polling saw of the build lane. The daemon reports
// how long the current holder has had the lane, so a hold is at least its last
// sighting and at most the time to the next sample more.
type batchLane struct {
	Attempts  int             `json:"attempts"`
	Samples   int             `json:"samples"`
	Failed    int             `json:"failed_samples"`
	MaxGapMS  float64         `json:"longest_time_between_samples_ms"`
	Longest   *batchLaneHold  `json:"longest_hold"`
	Neighbour *batchLaneHold  `json:"longest_hold_for_neighbour"`
	Holds     []batchLaneHold `json:"holds"`
	seenAt    time.Time
	open      bool
}

type batchLaneHold struct {
	Kind     string  `json:"kind"`
	Checkout string  `json:"checkout_id"`
	Priority string  `json:"priority"`
	Since    int64   `json:"since_unix_ms"`
	HeldMS   float64 `json:"held_ms"`
	AtMostMS float64 `json:"at_most_ms"`
}

// observe adds one status sample, requested at sent and answered at returned.
func (l *batchLane) observe(holder *daemon.BuildLaneHolderStatus, sent, returned time.Time) {
	if !l.seenAt.IsZero() {
		l.MaxGapMS = max(l.MaxGapMS, milliseconds(returned.Sub(l.seenAt)))
	}
	if n := len(l.Holds); l.open && n > 0 {
		last := &l.Holds[n-1]
		last.AtMostMS = last.HeldMS + milliseconds(returned.Sub(l.seenAt))
		if holder == nil || holder.SinceUnixMS != last.Since {
			l.open = false
		}
	}
	if holder != nil {
		if !l.open {
			l.Holds = append(l.Holds, batchLaneHold{Since: holder.SinceUnixMS})
			l.open = true
		}
		// The holder names itself after it got the lane.
		last := &l.Holds[len(l.Holds)-1]
		if last.Kind == "" || holder.Kind != "undeclared" {
			last.Kind, last.Checkout, last.Priority = holder.Kind, holder.CheckoutID, holder.Priority
		}
		last.HeldMS = holder.HeldForMS
		last.AtMostMS = max(last.AtMostMS, last.HeldMS)
	}
	l.Samples++
	l.seenAt = sent
}

func (l *batchLane) watch(ctx context.Context, socket string, poll time.Duration) {
	for ctx.Err() == nil {
		l.Attempts++
		sent := time.Now()
		raw, err := control(ctx, socket, "status", nil)
		var status struct {
			Lane *daemon.BuildLaneStatus `json:"build_lane"`
		}
		switch {
		case ctx.Err() != nil:
			return
		case err != nil || json.Unmarshal(raw, &status) != nil || status.Lane == nil:
			l.Failed++
		default:
			l.observe(status.Lane.Holder, sent, time.Now())
		}
		_ = waitContext(ctx, poll)
	}
}

func (l *batchLane) summarize(neighbour string) {
	for i := range l.Holds {
		h := &l.Holds[i]
		if l.Longest == nil || h.HeldMS > l.Longest.HeldMS {
			l.Longest = h
		}
		if h.Checkout == neighbour && (l.Neighbour == nil || h.HeldMS > l.Neighbour.HeldMS) {
			l.Neighbour = h
		}
	}
}

// run edits until the burst is over and its last edit is settled.
func (n *batchNeighbour) run(ctx context.Context, burst <-chan struct{}) error {
	n.burstFrom = time.Now()
	n.edit = batchTargetFor(0, 0)
	watch, stop := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		n.Lane.watch(watch, n.socket, n.opts.Poll)
	}()
	var err error
	for err == nil {
		err = n.step(ctx, "burst")
		select {
		case <-burst:
		default:
			continue
		}
		break
	}
	stop()
	<-watched
	n.Lane.summarize(n.Checkout.ID)
	return err
}

// The idle comparison must not contribute writes or requests to the burst.
func (n *batchNeighbour) finish(ctx context.Context, err error) error {
	start := len(n.calls)
	for range batchNeighbourIdleEdits {
		if err == nil {
			err = n.step(ctx, "idle")
		}
	}
	n.IdleRequests = make(batchRequests)
	n.IdleRequests.add(n.calls[start:])
	n.summarize()
	content, readErr := os.ReadFile(filepath.Join(n.repo.Path, n.edit.file))
	if readErr == nil && string(content) != n.edit.before {
		readErr = errors.New("neighbour file has unexpected bytes")
	}
	return errors.Join(err, readErr)
}

func (n *batchNeighbour) step(ctx context.Context, phase string) error {
	ctx, cancel := context.WithTimeout(ctx, n.opts.Deadline)
	defer cancel()
	ordinal := len(n.Edits)
	next := batchTarget{file: n.edit.file, before: n.edit.before}
	next.setAfter(fmt.Sprintf("Neighbour%04d", ordinal))
	trial := batchTrial{Agent: ordinal, Checkout: n.Checkout, Readbacks: make(map[string]float64)}
	a := batchAgent{batchTrial: &trial, opts: n.opts, client: n.client, socket: n.socket, repo: n.repo,
		targets: []batchTarget{next}, view: map[string]any{"kind": "worktree", "checkout_id": n.Checkout.ID}}
	a.readback = []map[string]any{a.params("read", "source", map[string]any{
		"target": map[string]any{"symbol": next.file + "::" + next.symbol}, "context": map[string]any{"context_lines": 0},
	})}
	params := a.params("edit", "file", map[string]any{"target": map[string]any{"file": next.file},
		"match": next.before, "replacement": next.after, "guard": map[string]any{"expected_occurrences": 1}})
	n.Edits = append(n.Edits, batchNeighbourEdit{Phase: phase, StartMS: milliseconds(time.Since(n.burstFrom))})
	e := &n.Edits[ordinal]
	err := n.commit(ctx, &a, e, params)
	n.calls = append(n.calls, a.calls...)
	if err == nil {
		n.edit.before = next.after
		a.calls = nil
		reads := make(chan struct{})
		go func() { defer close(reads); a.readSources(ctx) }()
		// The first exact answer may predate this edit; it lacks the new name.
		for a.VerifiedGraphMS == nil && ctx.Err() == nil {
			if err = a.checkIndex(ctx); a.VerifiedGraphMS == nil {
				_ = waitContext(ctx, n.opts.Poll)
			}
		}
		<-reads
		n.calls = append(append(n.calls, a.sourceCalls...), a.calls...)
		if ms, ok := a.Readbacks[next.file]; ok {
			e.ReadbackMS = &ms
		}
		e.PublishedMS = a.VerifiedGraphMS
		if err == nil && (e.ReadbackMS == nil || e.PublishedMS == nil) {
			err = errors.New("edit not read back in time")
		}
	}
	if err != nil {
		e.Error = err.Error()
		return fmt.Errorf("neighbour edit %d: %w", ordinal, err)
	}
	return nil
}

// commit sends the edit until it is on disk. Only a reply that says nothing was
// written permits another send.
func (n *batchNeighbour) commit(ctx context.Context, a *batchAgent, e *batchNeighbourEdit, params map[string]any) error {
	backoff := editProbeRetrySleep(1, a.Agent, 0)
	for {
		call, body, err := a.call(ctx, "edit.file", params)
		a.calls = append(a.calls, call)
		if a.firstSend.IsZero() {
			a.firstSend = call.Send
		}
		if err == nil {
			if body["status"] != "applied" || body["disk_status"] != "committed" {
				return fmt.Errorf("unconfirmed edit: status %v, disk %v", body["status"], body["disk_status"])
			}
			a.confirmation = call.Returned
			ms := milliseconds(call.Returned.Sub(a.firstSend))
			e.ACKMS = &ms
			return nil
		}
		reason := ""
		if call.RPC != nil {
			reason = editProbeNoMutationRefusal(Attempt{Outcome: "error", Code: call.RPC.Code, Error: call.RPC.Error(), ErrorData: call.RPC.Data})
			if code, ok := strings.CutPrefix(loopRPCFailure(call.RPC), "not_admitted:"); ok {
				reason = code
			}
		}
		delay := busyBackoff(len(e.Refusals))
		if reason == "" || !editProbeResendFits(ctx, call.Send, call.Returned, delay) || backoff(ctx, delay) != nil {
			return err
		}
		e.Refusals = append(e.Refusals, reason)
	}
}

func (n *batchNeighbour) summarize() {
	n.Summary = make(map[string]batchNeighbourSummary)
	for _, phase := range []string{"burst", "idle"} {
		var s batchNeighbourSummary
		var ack, read, pub []float64
		for _, e := range n.Edits {
			if e.Phase != phase {
				continue
			}
			s.Edits++
			s.Refused += len(e.Refusals)
			if e.Error != "" {
				s.Failed++
			}
			for value, into := range map[*float64]*[]float64{e.ACKMS: &ack, e.ReadbackMS: &read, e.PublishedMS: &pub} {
				if value != nil {
					*into = append(*into, *value)
				}
			}
		}
		s.ACK, s.Readback, s.Publication = distribution(ack, "ms"), distribution(read, "ms"), distribution(pub, "ms")
		n.Summary[phase] = s
	}
}
