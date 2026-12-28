package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/analysis"
)

// How a change report is written. The decisions, which are the verdict, the
// findings, the counts, the coverage and the next action, come first and are
// never cut: a budget that cannot hold them is an error. Everything else is a
// flat list of evidence rows that is paged. Later pages are read from the
// saved report, so a small budget never changes what was checked.

const (
	changeShownFindings = 3
	changeShownIntent   = 300
)

const changeStaleCursor changeErrorReason = "stale_cursor"

// changeOutput writes the answers of one call.
type changeOutput struct {
	owner   string
	budget  int // bytes; 0 is unlimited
	compact bool
}

// changeRiderReserve is the room the view middleware needs to say which view
// answered.
func changeRiderReserve(ctx context.Context, compact bool) int {
	if compact {
		return viewRiderReserveBytes(ctx)
	}
	view := requestViewFromContext(ctx)
	if view == nil || view.rider == nil {
		return 0
	}
	fields, err := json.Marshal(viewRiderFields(view))
	if err != nil {
		return 0
	}
	// The view can still learn that its base moved while the answer is written.
	return len(fields) + len(`,"freshness":`) + 128
}

// changeRow is one piece of evidence, in both forms.
type changeRow struct {
	section string
	value   any
	line    string
}

// changeFindings summarizes the reasons behind the verdict, worst first.
type changeFindings struct {
	Total    int            `json:"total"`
	Errors   int            `json:"errors"`
	Warnings int            `json:"warnings"`
	First    []changeReason `json:"first"`
}

// changeCoverageHead is a coverage entry whose items are evidence rows.
type changeCoverageHead struct {
	changeCoverage
	Items int `json:"items,omitempty"`
}

type changeReach struct {
	Seeds      int    `json:"seeds"`
	Affected   int    `json:"affected"`
	Inferred   int    `json:"inferred,omitempty"`
	LowerBound bool   `json:"lower_bound,omitempty"`
	Risk       string `json:"risk"`
}

// changeHead is on every page; it says which report the page is part of.
type changeHead struct {
	ID          string        `json:"change_id"`
	Revision    int           `json:"revision"`
	Observation string        `json:"observation"`
	ObservedAt  time.Time     `json:"observed_at"`
	Saved       bool          `json:"saved,omitempty"`
	Closed      bool          `json:"closed"`
	Verdict     changeVerdict `json:"verdict"`
	Complete    bool          `json:"complete"`
}

// changeDecisions is on the first page.
type changeDecisions struct {
	Mode            string               `json:"mode"`
	Intent          string               `json:"intent,omitempty"`
	IntentTruncated bool                 `json:"intent_truncated,omitempty"`
	Scope           string               `json:"scope"`
	BaseRef         string               `json:"base_ref,omitempty"`
	Risk            changeRisk           `json:"risk"`
	Findings        changeFindings       `json:"findings"`
	Counts          map[string]int       `json:"counts"`
	Planned         *changeReach         `json:"planned,omitempty"`
	Observed        *changeReach         `json:"observed,omitempty"`
	Coverage        []changeCoverageHead `json:"coverage"`
	Work            changeWork           `json:"work"`
	// CompilerAndTests never says anything else: Gortex runs neither.
	CompilerAndTests string `json:"compiler_and_tests"`
	NextAction       string `json:"next_action"`
}

type changePage struct {
	changeHead
	*changeDecisions
	Evidence   map[string][]any `json:"evidence"`
	HasMore    bool             `json:"has_more"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

// page writes the first page of a report, or the one a cursor names.
func (o changeOutput) page(r *changeReport, cursor string) (*mcp.CallToolResult, error) {
	rows, tag, start := changeEvidence(r), o.cursorTag(r), 0
	if cursor != "" {
		var given string
		if start, given = decodeTaggedCursor(cursor); given != tag || start >= len(rows) {
			return changeErrorResult(context.Background(), r.ID, &changeError{changeStaleCursor,
				"the cursor does not belong to the current report of this record", "read the first page with status and no cursor"})
		}
	}
	head := changePage{changeHead: changeHead{ID: r.ID, Revision: r.Revision, Observation: r.Observation, ObservedAt: r.ObservedAt,
		Saved: r.Saved, Closed: r.Closed, Verdict: r.Verdict, Complete: r.Complete}}
	if cursor == "" {
		head.changeDecisions = changeDecisionsOf(r, rows)
	}
	if o.budget <= 0 {
		return o.write(head, rows[start:], "")
	}

	// Fit the page without evidence first. It is measured with the longest
	// cursor it can carry.
	longest := encodeResumeCursor(len(rows), tag)
	size, err := o.size(head, nil, longest)
	for err == nil && size > o.budget && head.changeDecisions != nil && len(head.Findings.First) > 1 {
		head.Findings.First = head.Findings.First[:len(head.Findings.First)-1]
		size, err = o.size(head, nil, longest)
	}
	if err != nil {
		return nil, err
	}
	end, used, open := start, size, map[string]bool{}
	for ; end < len(rows); end++ {
		cost, err := o.rowSize(rows[end], !open[rows[end].section])
		if err != nil {
			return nil, err
		}
		if used+cost > o.budget {
			if end == start && (cursor != "" || size > o.budget) {
				size = used + cost
			}
			break
		}
		used, open[rows[end].section] = used+cost, true
	}
	if size > o.budget {
		return NewStructuredErrorResult(StructuredError{
			ErrorCode: ErrCodeBudgetTooSmall,
			Message:   "the smallest page of this change report does not fit the response budget",
			Data: map[string]any{"change_id": r.ID, "needed_bytes": size, "available_bytes": o.budget,
				"recovery": "the report is saved; read it with action status, this change_id and a larger max_bytes or max_tokens"},
		}), nil
	}
	next := ""
	if end < len(rows) {
		next = encodeResumeCursor(end, tag)
	}
	return o.write(head, rows[start:end], next)
}

// cursorTag binds a cursor to its owner, record and report revision.
func (o changeOutput) cursorTag(r *changeReport) string {
	sum := sha256.Sum256([]byte(o.owner + "\x00" + r.ID + "\x00" + strconv.Itoa(r.Revision)))
	return hex.EncodeToString(sum[:12])
}

func (o changeOutput) write(page changePage, rows []changeRow, next string) (*mcp.CallToolResult, error) {
	body, err := o.render(page, rows, next)
	if err != nil {
		return nil, err
	}
	return mcp.NewToolResultText(body), nil
}

func (o changeOutput) size(page changePage, rows []changeRow, next string) (int, error) {
	body, err := o.render(page, rows, next)
	return len(body), err
}

// rowSize is what a row adds to a page, at most.
func (o changeOutput) rowSize(row changeRow, first bool) (int, error) {
	if o.compact {
		return len(row.section) + len(": ") + len(row.line) + 1, nil
	}
	raw, err := json.Marshal(row.value)
	size := len(raw) + 1
	if first {
		size += len(row.section) + len(`"":[],`)
	}
	return size, err
}

func (o changeOutput) render(page changePage, rows []changeRow, next string) (string, error) {
	page.HasMore, page.NextCursor = next != "", next
	if o.compact {
		return compactChangePage(page, rows), nil
	}
	page.Evidence = make(map[string][]any)
	for _, row := range rows {
		page.Evidence[row.section] = append(page.Evidence[row.section], row.value)
	}
	raw, err := json.Marshal(page)
	return string(raw), err
}

func changeDecisionsOf(r *changeReport, rows []changeRow) *changeDecisions {
	d := &changeDecisions{Mode: r.Mode, Intent: r.Intent, Scope: r.Scope, BaseRef: r.BaseRef, Risk: r.Risk, Work: r.Work,
		Planned: changeReachOf(r.Planned), Observed: changeReachOf(r.Observed), Counts: map[string]int{"files": 0, "changed_symbols": 0},
		CompilerAndTests: "not_run", NextAction: r.NextAction}
	if cut := cutText(r.Intent, changeShownIntent); cut != r.Intent {
		d.Intent, d.IntentTruncated = cut, true
	}
	reasons := changeSortedReasons(r.Reasons)
	d.Findings = changeFindings{Total: len(reasons), First: reasons[:min(len(reasons), changeShownFindings)]}
	for _, reason := range reasons {
		switch reason.Severity {
		case "error":
			d.Findings.Errors++
		case "warn":
			d.Findings.Warnings++
		}
	}
	for _, row := range rows {
		d.Counts[row.section]++
	}
	d.Coverage = make([]changeCoverageHead, len(r.Coverage))
	for i, c := range r.Coverage {
		d.Coverage[i] = changeCoverageHead{changeCoverage: c, Items: len(c.Items)}
	}
	return d
}

func changeReachOf(impact *changeImpact) *changeReach {
	if impact == nil {
		return nil
	}
	return &changeReach{impact.Seeds, impact.Affected, impact.Inferred, impact.LowerBound, impact.Risk}
}

// cutText shortens s to at most limit bytes without splitting a character.
func cutText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "…"
}

// changeSortedReasons puts what decides the verdict first.
func changeSortedReasons(reasons []changeReason) []changeReason {
	rank := func(severity string) int { return slices.Index([]string{"info", "warn", "error"}, severity) }
	sorted := slices.Clone(reasons)
	slices.SortStableFunc(sorted, func(a, b changeReason) int { return rank(b.Severity) - rank(a.Severity) })
	return sorted
}

// changeProposalRow is a proposal whose call sites are rows of their own.
type changeProposalRow struct {
	Target       changeTarget `json:"target"`
	Signature    string       `json:"signature"`
	Indexed      string       `json:"indexed_signature,omitempty"`
	Preflight    string       `json:"preflight"`
	Detail       string       `json:"detail,omitempty"`
	Callers      int          `json:"checked_callers"`
	Implementors int          `json:"checked_implementors"`
	Outcome      string       `json:"outcome,omitempty"`
	Sites        int          `json:"sites"`
	Untouched    int          `json:"untouched_sites"`
	Unconfirmed  int          `json:"unconfirmed_sites"`
}

// changeSiteRow is one place a proposal conflicts with. State is conflict
// while the declaration is as it was; after that it is untouched, unconfirmed
// or cleared.
type changeSiteRow struct {
	Proposal string `json:"proposal"`
	State    string `json:"state"`
	analysis.ContractViolation
}

type changeItemRow struct {
	Check string `json:"check"`
	Item  string `json:"item"`
}

// changeEvidence lists a report's evidence, in the order it is paged.
func changeEvidence(r *changeReport) []changeRow {
	var rows []changeRow
	add := func(section string, value any, fields ...string) {
		kept := make([]string, 0, len(fields))
		for _, field := range fields {
			if field != "" {
				kept = append(kept, compactField(field))
			}
		}
		rows = append(rows, changeRow{section, value, strings.Join(kept, " ")})
	}
	at := func(file string, line int) string { return file + ":" + strconv.Itoa(line) }

	for _, reason := range changeSortedReasons(r.Reasons) {
		add("findings", reason, reason.Severity, reason.Family, reason.Message, reason.Symbol)
	}
	if len(r.Intent) > changeShownIntent {
		add("intent", r.Intent, r.Intent)
	}
	for _, command := range r.External {
		add("external_checks", command, command)
	}
	for _, target := range r.Targets {
		line := []string{target.Selector, target.ID, target.Status, target.Problem}
		if len(target.Candidates) > 0 {
			line = append(line, "candidates="+strings.Join(target.Candidates, ","))
		}
		add("targets", target, line...)
	}
	for _, c := range r.Candidates {
		add("candidates", c, strconv.Itoa(c.Rank), c.ID, c.Kind, at(c.File, c.Line), c.Signature, "("+c.Evidence+")")
	}
	for _, p := range r.Proposals {
		row := changeProposalRow{Target: p.Target, Signature: p.Signature, Indexed: p.Indexed, Preflight: changeUnverified,
			Outcome: p.Outcome, Untouched: len(p.Untouched), Unconfirmed: len(p.Unconfirmed)}
		if p.Check != nil {
			row.Preflight, row.Detail, row.Sites = p.Check.State, p.Check.Detail, len(p.Check.Sites)
			row.Callers, row.Implementors = p.Check.Callers, p.Check.Implementors
		}
		add("proposals", row, p.Target.Selector, "preflight="+row.Preflight, "outcome="+row.Outcome,
			fmt.Sprintf("sites=%d untouched=%d unconfirmed=%d", row.Sites, row.Untouched, row.Unconfirmed), row.Detail)
	}
	for _, p := range r.Proposals {
		if p.Check == nil {
			continue
		}
		open := make(map[analysis.ContractViolation]string, len(p.Untouched)+len(p.Unconfirmed))
		for _, site := range p.Untouched {
			open[site] = "untouched"
		}
		for _, site := range p.Unconfirmed {
			open[site] = "unconfirmed"
		}
		for _, site := range p.Check.Sites {
			state := open[site]
			switch {
			case state != "":
			case p.Edited && p.Outcome != changePending && p.Outcome != "":
				state = "cleared"
			default:
				state = "conflict"
			}
			add("proposal_sites", changeSiteRow{p.Target.Selector, state, site}, state, at(site.FilePath, site.Line), site.Name, site.Description)
		}
	}
	for _, f := range r.Files {
		add("files", f, f.Kind, f.Path, f.Class, f.Plan, f.Note)
	}
	for _, symbol := range r.Symbols {
		add("changed_symbols", symbol, symbol.ID, symbol.Kind)
	}
	for _, symbol := range r.Removed {
		add("removed_declarations", symbol, symbol.ID, symbol.Kind)
	}
	for _, reach := range []struct {
		name   string
		impact *changeImpact
	}{{"observed", r.Observed}, {"planned", r.Planned}} {
		if reach.impact == nil {
			continue
		}
		tests := reach.impact.Tests
		for _, target := range tests.Targets {
			add(reach.name+"_tests", target, target.File, strings.Join(target.Functions, ","))
		}
		for _, command := range tests.Commands {
			add(reach.name+"_test_commands", command, command)
		}
		for _, id := range tests.Uncovered {
			add(reach.name+"_without_tests", id, id)
		}
		for _, candidate := range tests.Candidates {
			raw, _ := json.Marshal(candidate)
			add(reach.name+"_inferred_tests", candidate, string(raw))
		}
		for _, command := range tests.InferredCommands {
			add(reach.name+"_inferred_test_commands", command, command)
		}
		for _, entry := range reach.impact.Direct {
			add(reach.name+"_dependents", entry, entry.ID, at(entry.FilePath, entry.Line))
		}
	}
	for _, c := range r.Coverage {
		for _, item := range c.Items {
			add("coverage_items", changeItemRow{c.Check, item}, c.Check, item)
		}
	}
	return rows
}

func compactChangePage(page changePage, rows []changeRow) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	state := "open"
	if page.Closed {
		state = "closed"
	}
	if page.Saved {
		state += " saved"
	}
	line("change %s revision=%d %s verdict=%s complete=%t observed_at=%s observation=%s", page.ID, page.Revision, state,
		page.Verdict, page.Complete, page.ObservedAt.Format(time.RFC3339), page.Observation)
	if d := page.changeDecisions; d != nil {
		scope := d.Scope
		if d.BaseRef != "" {
			scope += " " + compactField(d.BaseRef)
		}
		line("mode=%s scope=%s risk=%s(%d)", d.Mode, scope, d.Risk.Tier, d.Risk.Score)
		if d.Intent != "" {
			line("intent: %s", compactField(d.Intent))
		}
		line("findings: total=%d errors=%d warnings=%d", d.Findings.Total, d.Findings.Errors, d.Findings.Warnings)
		for _, reason := range d.Findings.First {
			line("finding: %s %s %s %s", reason.Severity, compactField(reason.Family), compactField(reason.Message), compactField(reason.Symbol))
		}
		counts := make([]string, 0, len(d.Counts))
		for section, n := range d.Counts {
			counts = append(counts, section+"="+strconv.Itoa(n))
		}
		slices.Sort(counts)
		line("counts: %s", strings.Join(counts, " "))
		for i, reach := range []*changeReach{d.Observed, d.Planned} {
			if reach != nil {
				line("reach_%s: seeds=%d affected=%d inferred=%d lower_bound=%t risk=%s", []string{"observed", "planned"}[i],
					reach.Seeds, reach.Affected, reach.Inferred, reach.LowerBound, reach.Risk)
			}
		}
		for _, c := range d.Coverage {
			total := "?"
			if c.Total != nil {
				total = strconv.Itoa(*c.Total)
			}
			entry := fmt.Sprintf("coverage: %s %s %d/%s %s", c.Check, c.State, c.Processed, total, c.Unit)
			if c.WaitingHelps {
				entry += " waiting_helps"
			}
			if c.Final {
				entry += " final"
			}
			if c.Detail != "" {
				entry += " - " + compactField(c.Detail)
			}
			line("%s", entry)
		}
		line("compiler_and_tests: %s", d.CompilerAndTests)
		line("next_action: %s", compactField(d.NextAction))
	}
	for _, row := range rows {
		line("%s: %s", row.section, row.line)
	}
	if page.HasMore {
		line("has_more: next_cursor=%s", page.NextCursor)
	}
	return b.String()
}

// list writes the session's records.
func (o changeOutput) list(records []changeSummary) (*mcp.CallToolResult, error) {
	for i := range records {
		records[i].Intent = cutText(records[i].Intent, changeShownIntent)
	}
	var b strings.Builder
	if o.compact {
		fmt.Fprintf(&b, "records: %d\n", len(records))
		for _, r := range records {
			fmt.Fprintf(&b, "%s %s scope=%s repo=%s complete=%t closed=%t busy=%t observed_at=%s %s\n", r.ID, r.Mode, r.Scope,
				compactField(r.Repo), r.Complete, r.Closed, r.Busy, r.ObservedAt.Format(time.RFC3339), compactField(r.Intent))
		}
	} else {
		raw, err := json.Marshal(map[string]any{"records": records, "count": len(records)})
		if err != nil {
			return nil, err
		}
		b.Write(raw)
	}
	return o.short(b.String())
}

func (o changeOutput) discarded(id string) (*mcp.CallToolResult, error) {
	if o.compact {
		return o.short("discarded " + compactField(id) + "\n")
	}
	raw, err := json.Marshal(map[string]any{"change_id": id, "discarded": true})
	if err != nil {
		return nil, err
	}
	return o.short(string(raw))
}

func (o changeOutput) short(body string) (*mcp.CallToolResult, error) {
	if o.budget > 0 && len(body) > o.budget {
		return NewStructuredErrorResult(StructuredError{ErrorCode: ErrCodeBudgetTooSmall,
			Message: "the answer does not fit the response budget",
			Data:    map[string]any{"needed_bytes": len(body), "available_bytes": o.budget, "recovery": "raise max_bytes or max_tokens"}}), nil
	}
	return mcp.NewToolResultText(body), nil
}
