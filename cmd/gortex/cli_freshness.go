package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

var cliRequireFresh bool

func applyCLIRequireFresh(args map[string]any) map[string]any {
	if cliRequireFresh {
		if args == nil {
			args = make(map[string]any)
		}
		args["require_fresh"] = true
	}
	return args
}

// freshnessSignal is one map's freshness verdict: a graph_freshness state
// with its scope and pending count, or the file-drift signal synthesised
// from stale/missing markers when the map carries no graph state.
type freshnessSignal struct {
	state string
	scope string
	count any
}

func freshnessSignalFrom(fields map[string]any) (freshnessSignal, bool) {
	if fields == nil {
		return freshnessSignal{}, false
	}
	if state, _ := fields["graph_freshness"].(string); state != "" {
		scope, _ := fields["freshness_scope"].(string)
		return freshnessSignal{state: state, scope: scope, count: fields["pending_file_count"]}, true
	}
	stale, _ := fields["stale_files"].([]any)
	missing, _ := fields["missing_files"].([]any)
	count := len(stale) + len(missing)
	if count > 0 || fields["stale"] == true || fields["missing"] == true || fields["index_frozen"] == true {
		return freshnessSignal{state: "pending", scope: "file", count: max(1, count)}, true
	}
	return freshnessSignal{}, false
}

// freshnessLine reads the top-level payload and the nested freshness
// rider together, conservatively: a nested rider that carries only
// selection metadata must not discard a pending/failed top level (the
// change.contract and preview answers pair exactly those shapes), and a
// non-fresh verdict in either map wins over a fresh or absent one in the
// other. A failed tier beats a pending one; otherwise the top level,
// which carries the tier producer's scope and count, wins.
func freshnessLine(top, nested map[string]any) string {
	var signals []freshnessSignal
	for _, fields := range []map[string]any{top, nested} {
		if sig, ok := freshnessSignalFrom(fields); ok {
			signals = append(signals, sig)
		}
	}
	pick := -1
	for i, sig := range signals {
		if sig.state == "failed" {
			pick = i
			break
		}
	}
	if pick < 0 {
		for i, sig := range signals {
			if sig.state != "fresh" {
				pick = i
				break
			}
		}
	}
	if pick < 0 {
		return ""
	}
	sig := signals[pick]
	scope, count := sig.scope, sig.count
	for i, other := range signals {
		if i == pick {
			continue
		}
		if scope == "" {
			scope = other.scope
		}
		if count == nil {
			count = other.count
		}
	}
	if scope == "" {
		scope = "relations"
	}
	if count == nil {
		count = 0
	}
	return fmt.Sprintf("%s: %s (%v files)", scope, sig.state, count)
}

// strictFreshnessError carries the additive _meta.freshness evidence the
// ModeMCP relay delivered beside a strict refusal's unchanged public
// text (see freshnessRefusalResult in internal/mcp, read back in
// extractToolResult). Its Error() is the refusal text verbatim, so every
// consumer that does not classify it sees the ordinary error.
type strictFreshnessError struct {
	msg            string
	graphFreshness string
	freshReason    string
	waitDeadline   string
	waitedMs       *int64
}

func (e *strictFreshnessError) Error() string { return e.msg }

// strictFreshnessRefusalLine classifies exactly two evidence pairs: an
// expired wait_deadline (graph still pending) and a failed publication
// (graph failed). Mismatched pairs, any other reason, and errors that
// arrived without _meta evidence — including the same refusal prose over
// a transport that drops _meta — never classify: no tier scope or file
// count is invented, and the wait's own deadline/elapsed ride along into
// the diagnostic when the evidence carries them.
func strictFreshnessRefusalLine(callErr error) string {
	var ev *strictFreshnessError
	if !errors.As(callErr, &ev) {
		return ""
	}
	var line string
	switch {
	case ev.graphFreshness == "pending" && ev.freshReason == "deadline_exceeded":
		line = "pending: deadline_exceeded"
	case ev.graphFreshness == "failed" && ev.freshReason == "publication_failed":
		line = "failed: publication_failed"
	default:
		return ""
	}
	var details []string
	if ev.waitDeadline != "" {
		details = append(details, "wait_deadline "+ev.waitDeadline)
	}
	if ev.waitedMs != nil {
		details = append(details, fmt.Sprintf("waited %dms", *ev.waitedMs))
	}
	if len(details) > 0 {
		line += " (" + strings.Join(details, ", ") + ")"
	}
	return line
}

func checkCLIFreshness(cmd *cobra.Command, raw json.RawMessage, callErr error) error {
	var top map[string]any
	_ = json.Unmarshal(raw, &top)
	var nested map[string]any
	if top != nil {
		nested, _ = top["freshness"].(map[string]any)
	}
	line := freshnessLine(top, nested)
	if line == "" && callErr != nil {
		line = strictFreshnessRefusalLine(callErr)
	}
	if line == "" {
		text := string(raw)
		if callErr != nil {
			var labelled bool
			text, labelled = strings.CutPrefix(callErr.Error(), "require_fresh: ")
			if !labelled {
				return callErr
			}
		} else if json.Valid(raw) {
			return nil // source strings inside JSON are not freshness metadata
		}
		text, _, _ = strings.Cut(text, "\n")
		for _, tier := range []string{"file", "relations", "derived"} {
			for _, status := range []string{"pending", "failed", "unknown"} {
				prefix := tier + ": " + status + " ("
				if tail, ok := strings.CutPrefix(text, prefix); ok {
					if count, _, closed := strings.Cut(tail, " files)"); closed {
						line = prefix + count + " files)"
					}
				}
			}
		}
	}
	if line == "" {
		return callErr
	}
	fmt.Fprintln(cmd.ErrOrStderr(), line)
	if cliRequireFresh {
		cmd.SilenceErrors = true
		return &exitCodeError{code: 4}
	}
	return callErr
}
