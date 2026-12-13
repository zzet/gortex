package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/zzet/gortex/internal/tokens"
)

type loopSummary struct {
	Offered                int            `json:"offered"`
	Completed              int            `json:"completed"`
	GortexOnly             int            `json:"gortex_only"`
	GortexOnlyPercent      Metric         `json:"gortex_only_percent"`
	FallbackLoops          int            `json:"native_fallback_loops"`
	FallbackPercent        Metric         `json:"native_fallback_percent"`
	FallbackReasons        map[string]int `json:"native_fallback_reasons"`
	WrongSymbols           int            `json:"incorrect_symbol_attributions"`
	Steps                  int            `json:"logical_steps"`
	FirstCorrect           int            `json:"correct_first_responses"`
	FirstCorrectPercent    Metric         `json:"first_response_correct_percent"`
	FirstPassLoops         int            `json:"first_pass_loops"`
	ACKs                   int            `json:"edit_acks"`
	Censored               int            `json:"ack_to_semantic_censored"`
	EditResends            int            `json:"edit_resends"`
	ReadResends            int            `json:"read_resends"`
	ResendRecoveries       int            `json:"edits_recovered_by_resend"`
	ResendExhausted        int            `json:"edit_resend_budget_exhausted"`
	OnlyAfterResend        int            `json:"gortex_only_after_edit_resend"`
	RouteRefusals          int            `json:"route_moved_refusals"`
	RouteEdits             int            `json:"edits_with_route_moved"`
	RouteResent            int            `json:"route_moved_edits_resent"`
	RouteRecovered         int            `json:"route_moved_edits_recovered"`
	Semantic               Distribution   `json:"ack_to_semantic_ms"`
	ContextTokens          int            `json:"context_tokens"`
	TokensPerCompletedLoop Metric         `json:"tokens_per_completed_loop"`
	TokensPerGortexLoop    Metric         `json:"tokens_per_gortex_only_loop"`
	UnrelatedPublication   Metric         `json:"unrelated_publication_ms"`
	UnattributedPending    int            `json:"pending_without_unrelated_evidence"`
}

// Tokenization and artifact I/O happen after the agents finish, never in the
// ACK-to-read interval or in competition with an agent still being timed.
func (c *loopCell) recordAttempts() (resultErr error) {
	file, err := os.OpenFile(filepath.Join(c.Root, "attempts.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	enc := json.NewEncoder(file)
	if c.Topology == "independent" {
		c.attributePeerWaits()
	}
	for i := range c.Loops {
		row := &c.Loops[i]
		for j := range row.attempts {
			attempt := &row.attempts[j]
			var envelope struct {
				Content []struct{ Text string } `json:"content"`
			}
			if len(attempt.Raw) != 0 {
				if err := json.Unmarshal(attempt.Raw, &envelope); err != nil {
					return err
				}
			}
			for _, part := range envelope.Content {
				attempt.Tokens += tokens.Count(part.Text)
			}
			row.Tokens += attempt.Tokens
			if err := enc.Encode(attempt); err != nil {
				return err
			}
			attempt.Raw = nil
		}
	}
	return nil
}

// Loops are grouped by agent, then iteration. From an exact view until
// the next local edit, a pending ACK can only belong to another agent.
// Join timestamps here so no synchronization enters the timed workload.
func (c *loopCell) attributePeerWaits() {
	var acks []time.Time
	for _, row := range c.Loops {
		if !row.pendingACK.IsZero() {
			acks = append(acks, row.pendingACK)
		}
	}
	slices.SortFunc(acks, time.Time.Compare)
	next := len(acks)
	for _, row := range c.Loops {
		if row.Iteration == 1 {
			next = 0 // exact preflight
		}
		for j := range row.attempts {
			a := &row.attempts[j]
			switch {
			case a.Step == "edit.file":
				next = len(acks) // own publication may now be blocking
			case !a.exactAt.IsZero():
				next = sort.Search(len(acks), func(i int) bool { return acks[i].After(a.exactAt) })
			case a.Outcome == "view_building" && next < len(acks) && a.Started.After(acks[next]):
				a.UnrelatedMS = &a.RetryWaitMS
			}
		}
	}
}

func summarizeLoops(rows []loopResult) *loopSummary {
	s := &loopSummary{Offered: len(rows), FallbackReasons: make(map[string]int)}
	var semantic []float64
	var completedTokens, gortexTokens int
	var unrelated float64
	var observed bool
	for _, row := range rows {
		if row.Complete {
			s.Completed++
			completedTokens += row.Tokens
		}
		if row.GortexOnly {
			s.GortexOnly++
			gortexTokens += row.Tokens
		}
		if row.FirstPass {
			s.FirstPassLoops++
		}
		if row.ACK {
			s.ACKs++
		}
		if row.SemanticMS != nil {
			semantic = append(semantic, *row.SemanticMS)
		}
		s.ContextTokens += row.Tokens
		if len(row.Fallbacks) != 0 {
			s.FallbackLoops++
			for _, reason := range row.Fallbacks {
				s.FallbackReasons[reason]++
			}
		}
		// A loop has one logical edit, even if the route moves repeatedly.
		routeMoved, routeResent, editResent := false, false, false
		for _, a := range row.attempts {
			if a.Step == "edit.file" {
				if a.Outcome == "not_admitted:route_moved" {
					s.RouteRefusals++
					routeMoved = true
				}
				if a.ResendAfter != "" {
					s.EditResends++
					editResent = true
					routeResent = routeResent || a.ResendAfter == "not_admitted:route_moved"
				}
				if a.ResendExhausted {
					s.ResendExhausted++
				}
			} else if a.ResendAfter != "" {
				s.ReadResends++
			}
			if a.Try == 1 {
				s.Steps++
				if a.Outcome == "correct" {
					s.FirstCorrect++
				}
			}
			if a.Outcome == "wrong_symbol" {
				s.WrongSymbols++
			}
			if a.UnrelatedMS != nil {
				observed = true
				unrelated += *a.UnrelatedMS
			} else if a.Outcome == "publication_pending" || a.Outcome == "view_building" {
				s.UnattributedPending++
			}
		}
		if routeMoved {
			s.RouteEdits++
		}
		if routeResent {
			s.RouteResent++
			if row.ACK {
				s.RouteRecovered++
			}
		}
		if editResent && row.ACK {
			s.ResendRecoveries++
			if row.GortexOnly {
				s.OnlyAfterResend++
			}
		}
	}
	percent := func(n, total int) Metric {
		if total == 0 {
			return unavailable("%", "no observations")
		}
		return measured(100*float64(n)/float64(total), "%")
	}
	s.GortexOnlyPercent = percent(s.GortexOnly, s.Offered)
	s.FallbackPercent = percent(s.FallbackLoops, s.Offered)
	s.FirstCorrectPercent = percent(s.FirstCorrect, s.Steps)
	s.Semantic = distribution(semantic, "ms")
	s.Censored = s.ACKs - s.Semantic.Count
	s.TokensPerCompletedLoop = unavailable("tokens", "no completed loops")
	if s.Completed > 0 {
		s.TokensPerCompletedLoop = measured(float64(completedTokens)/float64(s.Completed), "tokens")
	}
	s.TokensPerGortexLoop = unavailable("tokens", "no Gortex-only completions")
	if s.GortexOnly > 0 {
		s.TokensPerGortexLoop = measured(float64(gortexTokens)/float64(s.GortexOnly), "tokens")
	}
	s.UnrelatedPublication = unavailable("ms", "no wait with disjoint publication evidence")
	if observed {
		s.UnrelatedPublication = measured(unrelated, "ms")
	}
	return s
}
