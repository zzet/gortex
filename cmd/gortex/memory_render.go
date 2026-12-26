package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// memoryTextWidth caps the one-line body excerpt the text renderers print so
// a long note or memory cannot flood the terminal.
const memoryTextWidth = 96

// memoryNoteWire mirrors the daemon's noteEntryToWire shape. Only the fields
// the text renderer prints are declared; encoding/json ignores the rest.
type memoryNoteWire struct {
	ID        string   `json:"id"`
	Body      string   `json:"body"`
	SessionID string   `json:"session_id"`
	SymbolID  string   `json:"symbol_id"`
	FilePath  string   `json:"file_path"`
	Tags      []string `json:"tags"`
	Links     []string `json:"links"`
	Pinned    bool     `json:"pinned"`
	UpdatedAt string   `json:"updated_at"`
}

// memoryWire mirrors the daemon's memoryEntryToWire shape.
type memoryWire struct {
	ID         string            `json:"id"`
	Title      string            `json:"title"`
	Body       string            `json:"body"`
	Kind       string            `json:"kind"`
	Source     string            `json:"source"`
	Importance int               `json:"importance"`
	Confidence float64           `json:"confidence"`
	Pinned     bool              `json:"pinned"`
	Tags       []string          `json:"tags"`
	SymbolIDs  []string          `json:"symbol_ids"`
	FilePaths  []string          `json:"file_paths"`
	Scope      string            `json:"scope"`
	Origin     map[string]string `json:"origin"`
	Untrusted  bool              `json:"untrusted"`
	TrustNote  string            `json:"trust_note"`
	UpdatedAt  string            `json:"updated_at"`
}

// memorySurfaceHitWire mirrors the daemon's surfaceHit shape (a memory plus
// the ranking metadata the surface_memories tool adds).
type memorySurfaceHitWire struct {
	memoryWire
	Score        float64  `json:"score"`
	MatchReasons []string `json:"match_reasons"`
}

// memoryTextFallback keeps a --format text render honest when the daemon
// answers with a payload the renderer does not understand: rather than print
// an empty card, fall back to the pretty-printed JSON.
func memoryTextFallback(cmd *cobra.Command, raw json.RawMessage, err error) error {
	if err == nil {
		return nil
	}
	return emitDaemonJSON(cmd, raw)
}

// memoryExcerpt flattens a body to a single trimmed, rune-capped line.
func memoryExcerpt(body string) string {
	flat := strings.Join(strings.Fields(body), " ")
	runes := []rune(flat)
	if len(runes) > memoryTextWidth {
		flat = string(runes[:memoryTextWidth-1]) + "…"
	}
	return flat
}

// memoryTagSuffix renders "  [a, b]" for the tags a row carries.
func memoryTagSuffix(tags []string) string {
	if len(tags) == 0 {
		return ""
	}
	return "  [" + strings.Join(tags, ", ") + "]"
}

// renderMemoryNoteText renders one note (save_note) as a small key/value card.
func renderMemoryNoteText(cmd *cobra.Command, raw json.RawMessage) error {
	var n memoryNoteWire
	if err := json.Unmarshal(raw, &n); err != nil {
		return memoryTextFallback(cmd, raw, err)
	}
	w := cmd.OutOrStdout()
	head := "note"
	if n.ID != "" {
		head = "note " + n.ID
	}
	if n.Pinned {
		head += " · pinned"
	}
	fmt.Fprintln(w, head+memoryTagSuffix(n.Tags))
	if body := memoryExcerpt(n.Body); body != "" {
		fmt.Fprintln(w, "  "+body)
	}
	if n.SymbolID != "" {
		fmt.Fprintln(w, "  symbol: "+n.SymbolID)
	}
	if n.FilePath != "" {
		fmt.Fprintln(w, "  file: "+n.FilePath)
	}
	if len(n.Links) > 0 {
		fmt.Fprintln(w, "  links: "+strings.Join(n.Links, ", "))
	}
	if n.SessionID != "" {
		fmt.Fprintln(w, "  session: "+n.SessionID)
	}
	return nil
}

// renderMemoryNotesText renders a query_notes result as a one-line-per-note
// list.
func renderMemoryNotesText(cmd *cobra.Command, raw json.RawMessage) error {
	var payload struct {
		Notes []memoryNoteWire `json:"notes"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return memoryTextFallback(cmd, raw, err)
	}
	w := cmd.OutOrStdout()
	total := payload.Total
	if total == 0 {
		total = len(payload.Notes)
	}
	if total == 0 {
		fmt.Fprintln(w, "no notes")
		return nil
	}
	fmt.Fprintf(w, "%d note(s)\n", total)
	for _, n := range payload.Notes {
		row := "  " + n.ID
		if n.Pinned {
			row += "*"
		}
		row += memoryTagSuffix(n.Tags)
		if anchor := n.SymbolID; anchor != "" {
			row += "  " + anchor
		} else if n.FilePath != "" {
			row += "  " + n.FilePath
		}
		if body := memoryExcerpt(n.Body); body != "" {
			row += "  " + body
		}
		fmt.Fprintln(w, row)
	}
	return nil
}

// renderMemoryDistillText renders a distill_session digest: the counts, the
// top symbols, and the recent excerpts.
func renderMemoryDistillText(cmd *cobra.Command, raw json.RawMessage) error {
	var payload struct {
		SessionID  string `json:"session_id"`
		NoteCount  int    `json:"note_count"`
		Summary    string `json:"summary"`
		TopSymbols []struct {
			ID    string `json:"id"`
			Count int    `json:"count"`
		} `json:"top_symbols"`
		TopFiles []struct {
			Value string `json:"value"`
			Count int    `json:"count"`
		} `json:"top_files"`
		TopTags []struct {
			Value string `json:"value"`
			Count int    `json:"count"`
		} `json:"top_tags"`
		Decisions []struct {
			ID   string `json:"id"`
			Body string `json:"body"`
		} `json:"decisions"`
		PinnedNotes []struct {
			ID   string `json:"id"`
			Body string `json:"body"`
		} `json:"pinned_notes"`
		Recent []struct {
			ID   string `json:"id"`
			Body string `json:"body"`
		} `json:"recent"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return memoryTextFallback(cmd, raw, err)
	}
	w := cmd.OutOrStdout()
	head := fmt.Sprintf("%d note(s)", payload.NoteCount)
	if payload.SessionID != "" {
		head = "session " + payload.SessionID + " · " + head
	}
	fmt.Fprintln(w, head)
	if payload.Summary != "" {
		fmt.Fprintln(w, "  "+payload.Summary)
	}
	if len(payload.TopSymbols) > 0 {
		fmt.Fprintln(w, "  top symbols:")
		for _, s := range payload.TopSymbols {
			fmt.Fprintf(w, "    %s  (%d)\n", s.ID, s.Count)
		}
	}
	if len(payload.TopFiles) > 0 {
		fmt.Fprintln(w, "  top files:")
		for _, f := range payload.TopFiles {
			fmt.Fprintf(w, "    %s  (%d)\n", f.Value, f.Count)
		}
	}
	if len(payload.TopTags) > 0 {
		fmt.Fprintln(w, "  top tags:")
		for _, t := range payload.TopTags {
			fmt.Fprintf(w, "    %s  (%d)\n", t.Value, t.Count)
		}
	}
	if len(payload.Decisions) > 0 {
		fmt.Fprintln(w, "  decisions:")
		for _, n := range payload.Decisions {
			fmt.Fprintf(w, "    %s  %s\n", n.ID, memoryExcerpt(n.Body))
		}
	}
	if len(payload.PinnedNotes) > 0 {
		fmt.Fprintln(w, "  pinned:")
		for _, n := range payload.PinnedNotes {
			fmt.Fprintf(w, "    %s  %s\n", n.ID, memoryExcerpt(n.Body))
		}
	}
	if len(payload.Recent) > 0 {
		fmt.Fprintln(w, "  recent:")
		for _, n := range payload.Recent {
			fmt.Fprintf(w, "    %s  %s\n", n.ID, memoryExcerpt(n.Body))
		}
	}
	return nil
}

// renderMemoryStoredText renders one durable memory (store_memory).
func renderMemoryStoredText(cmd *cobra.Command, raw json.RawMessage) error {
	var m memoryWire
	if err := json.Unmarshal(raw, &m); err != nil {
		return memoryTextFallback(cmd, raw, err)
	}
	w := cmd.OutOrStdout()
	head := "memory"
	if m.ID != "" {
		head = "memory " + m.ID
	}
	if m.Kind != "" {
		head += " · " + m.Kind
	}
	if m.Importance > 0 {
		head += fmt.Sprintf(" · importance %d", m.Importance)
	}
	if m.Pinned {
		head += " · pinned"
	}
	fmt.Fprintln(w, head+memoryTagSuffix(m.Tags))
	if m.Title != "" {
		fmt.Fprintln(w, "  "+m.Title)
	}
	if body := memoryExcerpt(m.Body); body != "" {
		fmt.Fprintln(w, "  "+body)
	}
	if len(m.SymbolIDs) > 0 {
		fmt.Fprintln(w, "  symbols: "+strings.Join(m.SymbolIDs, ", "))
	}
	if len(m.FilePaths) > 0 {
		fmt.Fprintln(w, "  files: "+strings.Join(m.FilePaths, ", "))
	}
	if m.Scope != "" {
		fmt.Fprintln(w, "  scope: "+m.Scope)
	}
	if m.Untrusted {
		if note := memoryTrustMarker(m); note != "" {
			fmt.Fprintln(w, "  "+note)
		}
	}
	return nil
}

// renderMemoryRecallText renders a query_memories result.
func renderMemoryRecallText(cmd *cobra.Command, raw json.RawMessage) error {
	var payload struct {
		Memories []memoryWire `json:"memories"`
		Total    int          `json:"total"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return memoryTextFallback(cmd, raw, err)
	}
	w := cmd.OutOrStdout()
	total := payload.Total
	if total == 0 {
		total = len(payload.Memories)
	}
	if total == 0 {
		fmt.Fprintln(w, "no memories")
		return nil
	}
	fmt.Fprintf(w, "%d memory(ies)\n", total)
	for _, m := range payload.Memories {
		fmt.Fprintln(w, "  "+memoryRow(m))
	}
	return nil
}

// renderMemorySurfaceText renders a surface_memories result, keeping the
// ranking score and the reasons the row matched.
func renderMemorySurfaceText(cmd *cobra.Command, raw json.RawMessage) error {
	var payload struct {
		Task             string                 `json:"task"`
		Total            int                    `json:"total"`
		Truncated        bool                   `json:"truncated"`
		AnchorDiagnostic string                 `json:"anchor_diagnostic"`
		Memories         []memorySurfaceHitWire `json:"memories"`
		Anchors          []string               `json:"anchors"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return memoryTextFallback(cmd, raw, err)
	}
	w := cmd.OutOrStdout()
	total := payload.Total
	if total == 0 {
		total = len(payload.Memories)
	}
	if total == 0 {
		fmt.Fprintln(w, "no memories surfaced")
		if payload.AnchorDiagnostic != "" {
			fmt.Fprintln(w, "  note: "+payload.AnchorDiagnostic)
		}
		return nil
	}
	head := fmt.Sprintf("%d surfaced memory(ies)", total)
	if payload.Task != "" {
		head += " for " + memoryExcerpt(payload.Task)
	}
	if payload.Truncated {
		head += " (truncated)"
	}
	fmt.Fprintln(w, head)
	for _, hit := range payload.Memories {
		row := fmt.Sprintf("  %.2f  %s", hit.Score, memoryRow(hit.memoryWire))
		if len(hit.MatchReasons) > 0 {
			row += "  (" + strings.Join(hit.MatchReasons, ", ") + ")"
		}
		fmt.Fprintln(w, row)
	}
	if payload.AnchorDiagnostic != "" {
		fmt.Fprintln(w, "  note: "+payload.AnchorDiagnostic)
	}
	return nil
}

// memoryTrustMarker formats the cross-workspace provenance warning for global
// memories authored outside the current session's workspace.
func memoryTrustMarker(m memoryWire) string {
	ws := m.Origin["workspace"]
	switch {
	case ws != "" && m.TrustNote != "":
		return fmt.Sprintf("[untrusted: from workspace %s — %s]", ws, m.TrustNote)
	case ws != "":
		return fmt.Sprintf("[untrusted: from workspace %s]", ws)
	case m.TrustNote != "":
		return fmt.Sprintf("[untrusted: %s]", m.TrustNote)
	default:
		return "[untrusted: foreign workspace]"
	}
}

// memoryRow renders one memory as "id · kind · title — excerpt [tags]".
func memoryRow(m memoryWire) string {
	parts := make([]string, 0, 4)
	if m.ID != "" {
		parts = append(parts, m.ID)
	}
	if m.Kind != "" {
		parts = append(parts, m.Kind)
	}
	if m.Pinned {
		parts = append(parts, "pinned")
	}
	row := strings.Join(parts, " · ")
	if m.Title != "" {
		row += "  " + m.Title
	}
	if body := memoryExcerpt(m.Body); body != "" {
		row += "  " + body
	}
	row += memoryTagSuffix(m.Tags)
	if m.Untrusted {
		row += "  " + memoryTrustMarker(m)
	}
	return row
}
