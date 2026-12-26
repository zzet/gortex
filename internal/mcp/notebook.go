package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/persistence"
)

// notebookEntry is a single repository-local persistent notebook
// record. Stored as a markdown file under .gortex/notebook/<id>.md
// with a YAML frontmatter header for metadata + a markdown body.
//
// The notebook is the third memory axis below session notes
// (per-session, expires) and cross-session memories (workspace-wide,
// in cache dir): notebook entries live in the repo working tree so
// they can be committed to git and reviewed in PRs.
type notebookEntry struct {
	ID        string
	Title     string
	Tags      []string
	Created   time.Time
	Updated   time.Time
	LastUsed  time.Time
	UsedCount uint64
	Body      string
}

// notebookManager owns the repository notebook store, now backed by
// the SQLite sidecar DB (the sidecar lives at <repoPath>/.gortex/
// sidecar.sqlite, co-located with the repo as the markdown layout was).
// A nil sidecar yields a no-op manager so test fixtures and
// single-shot CLI calls don't fail. The notebookEntry shape is
// unchanged; only the persistence layer moved from per-entry markdown
// files to sqlite rows.
type notebookManager struct {
	mu      sync.Mutex
	sidecar *persistence.SidecarStore
	repoKey string
	// sidecarPath is where the store lives; kept so a failed open can be
	// retried. Empty when the manager was built without a repo path.
	sidecarPath string
	// legacyDir is the historical <repoPath>/.gortex/notebook/ markdown
	// directory, kept so the one-shot migration can find + rename old
	// <id>.md files. Empty when uninitialised.
	legacyDir string
	// ttl applies to LastUsed when set: entries unused for longer
	// than ttl are pruned at save time. 0 disables pruning.
	ttl time.Duration

	openErr error
	logger  *zap.Logger
}

// errNotebookUninitialised is the no-disk manager's error: the manager was
// built without a repo path, so there is no store at all (distinct from a
// store that exists but could not be opened).
var errNotebookUninitialised = errors.New("notebook is not initialised")

// newNotebookManager returns a manager whose sidecar DB lives at
// <repoPath>/.gortex/sidecar.sqlite. Empty repoPath yields a no-disk
// manager (the methods are still safe to call, they just no-op the
// persistence and Save returns an honest "not initialised" error). Any
// legacy <repoPath>/.gortex/notebook/<id>.md files are imported once,
// then renamed to <id>.md.bak.
func newNotebookManager(repoPath string, logger *zap.Logger) *notebookManager {
	nm := &notebookManager{logger: logger}
	if repoPath == "" {
		return nm
	}
	gortexDir := filepath.Join(repoPath, ".gortex")
	nm.sidecarPath = persistence.DefaultSidecarPath(gortexDir)
	nm.repoKey = persistence.RepoCacheKey(repoPath)
	nm.legacyDir = filepath.Join(gortexDir, "notebook")
	nm.ttl = 30 * 24 * time.Hour
	// The error is kept on nm.openErr so the first caller surfaces it.
	_ = nm.openLocked()
	return nm
}

// openLocked makes sure the store is open, retrying an open that failed at
// construction. OpenSidecar caches only successful opens, so a transient
// failure — another process holding the file during the rollback→WAL
// conversion, which is routine on Windows — otherwise leaves the manager
// unwritable until the process restarts. Callers hold nm.mu (or are the
// constructor, before the manager is shared).
func (nm *notebookManager) openLocked() error {
	if nm.sidecar != nil {
		return nil
	}
	if nm.sidecarPath == "" {
		if nm.openErr != nil {
			return nm.openErr
		}
		return errNotebookUninitialised
	}
	sidecar, err := persistence.OpenSidecar(nm.sidecarPath)
	if err != nil || sidecar == nil {
		if err == nil {
			err = fmt.Errorf("notebook sidecar unavailable at %s", nm.sidecarPath)
		}
		if nm.openErr == nil {
			nm.warn("open notebook sidecar failed", zap.String("path", nm.sidecarPath), zap.Error(err))
		}
		nm.openErr = err
		return err
	}
	nm.sidecar = sidecar
	nm.openErr = nil
	if err := sidecar.MigrateLegacyNotebook(nm.repoKey, nm.legacyDir, importLegacyNotebookMD); err != nil {
		nm.warn("migrate legacy notebook failed", zap.Error(err))
	}
	return nil
}

func (nm *notebookManager) warn(msg string, fields ...zap.Field) {
	if nm.logger != nil {
		nm.logger.Warn(msg, fields...)
	}
}

// importLegacyNotebookMD parses a markdown notebook file's contents
// into a sidecar NotebookRow for the one-shot migration.
func importLegacyNotebookMD(id, contents string) (persistence.NotebookRow, bool) {
	e, err := notebookUnmarshal(contents)
	if err != nil {
		return persistence.NotebookRow{}, false
	}
	return persistence.NotebookRow{
		ID:        id,
		Title:     e.Title,
		Body:      e.Body,
		Tags:      e.Tags,
		UsedCount: e.UsedCount,
		LastUsed:  e.LastUsed,
		Created:   e.Created,
		Updated:   e.Updated,
	}, true
}

// rowToEntry / entryToRow convert between the public notebookEntry and
// the sidecar NotebookRow.
func rowToEntry(r persistence.NotebookRow) notebookEntry {
	return notebookEntry{
		ID:        r.ID,
		Title:     r.Title,
		Tags:      r.Tags,
		Created:   r.Created,
		Updated:   r.Updated,
		LastUsed:  r.LastUsed,
		UsedCount: r.UsedCount,
		Body:      r.Body,
	}
}

func entryToRow(e notebookEntry) persistence.NotebookRow {
	return persistence.NotebookRow{
		ID:        e.ID,
		Title:     e.Title,
		Body:      e.Body,
		Tags:      e.Tags,
		UsedCount: e.UsedCount,
		LastUsed:  e.LastUsed,
		Created:   e.Created,
		Updated:   e.Updated,
	}
}

// Save persists a notebook entry. Generates an ID when missing.
// Returns the entry as it landed in the sidecar (id + timestamps set).
//
// Errors when the manager has no backing sidecar — the daemon's
// multi-repo path historically called InitNotebook("") which left the
// manager empty, and the old behaviour was to *silently succeed*: the
// caller got an ID and timestamps back but no entry ever persisted, so
// notebook_list / notebook_find / notebook_show / notebook_used all
// returned empty afterwards. Honest failure beats phantom success.
func (nm *notebookManager) Save(entry notebookEntry) (notebookEntry, error) {
	nm.mu.Lock()
	defer nm.mu.Unlock()

	if err := nm.openLocked(); err != nil {
		return notebookEntry{}, fmt.Errorf("notebook storage unavailable: %w", err)
	}

	if entry.ID == "" {
		entry.ID = newNotebookID()
	}
	now := time.Now().UTC()
	if entry.Created.IsZero() {
		entry.Created = now
	}
	entry.Updated = now

	if err := nm.sidecar.UpsertNotebook(nm.repoKey, entryToRow(entry)); err != nil {
		return entry, fmt.Errorf("write notebook: %w", err)
	}
	// Best-effort TTL prune. Failures don't fail the save — the
	// next call will retry.
	nm.pruneLocked()
	return entry, nil
}

// Get loads a single entry by id. Returns (entry, true) on hit,
// (zero, false) when the entry is missing or the store could not be read.
func (nm *notebookManager) Get(id string) (notebookEntry, bool) {
	entry, ok, _ := nm.GetChecked(id)
	return entry, ok
}

// GetChecked is Get with a store read error kept separate from a miss.
func (nm *notebookManager) GetChecked(id string) (notebookEntry, bool, error) {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	if err := nm.openLocked(); err != nil {
		return notebookEntry{}, false, err
	}
	row, ok, err := nm.sidecar.GetNotebookRowChecked(nm.repoKey, id)
	if err != nil {
		nm.warn("read notebook entry failed", zap.String("id", id), zap.Error(err))
		return notebookEntry{}, false, err
	}
	if !ok {
		return notebookEntry{}, false, nil
	}
	return rowToEntry(row), true, nil
}

// Delete removes an entry. Missing entries are not errors — callers
// can use Delete unconditionally. A store that failed to open is, like every
// other method here, reported rather than passed off as a successful delete.
func (nm *notebookManager) Delete(id string) error {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	if err := nm.openLocked(); err != nil {
		if errors.Is(err, errNotebookUninitialised) {
			// No-disk manager: nothing was ever persisted, so nothing to delete.
			return nil
		}
		return err
	}
	return nm.sidecar.DeleteNotebook(nm.repoKey, id)
}

// List returns every entry sorted by Updated DESC. Cheap enough for
// typical notebook sizes (hundreds of entries); the cap at the call
// site keeps responses bounded.
func (nm *notebookManager) List() []notebookEntry {
	out, _ := nm.ListChecked()
	return out
}

// ListChecked is List with a store read error surfaced instead of being
// reported as an empty notebook.
func (nm *notebookManager) ListChecked() ([]notebookEntry, error) {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	return nm.listLocked()
}

func (nm *notebookManager) listLocked() ([]notebookEntry, error) {
	if err := nm.openLocked(); err != nil {
		return nil, err
	}
	rows, err := nm.sidecar.LoadNotebookRows(nm.repoKey)
	if err != nil {
		nm.warn("load notebook entries failed", zap.Error(err))
		return nil, err
	}
	out := make([]notebookEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, rowToEntry(r))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Updated.After(out[j].Updated)
	})
	return out, nil
}

// Find runs a case-insensitive substring scan over Title / Body /
// Tags. Returns matches sorted by Updated DESC. Empty query returns
// every entry (same as List).
func (nm *notebookManager) Find(query string) []notebookEntry {
	out, _ := nm.FindChecked(query)
	return out
}

// FindChecked is Find with a store read error surfaced.
func (nm *notebookManager) FindChecked(query string) ([]notebookEntry, error) {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	all, err := nm.listLocked()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(query) == "" {
		return all, nil
	}
	q := strings.ToLower(query)
	out := make([]notebookEntry, 0, len(all))
	for _, e := range all {
		if strings.Contains(strings.ToLower(e.Title), q) ||
			strings.Contains(strings.ToLower(e.Body), q) {
			out = append(out, e)
			continue
		}
		for _, t := range e.Tags {
			if strings.Contains(strings.ToLower(t), q) {
				out = append(out, e)
				break
			}
		}
	}
	return out, nil
}

// MarkUsed bumps UsedCount + LastUsed for the named entry and
// persists the change. The semantic is "the agent just consulted
// this entry"; that signal also resets the TTL pruner's clock so
// load-bearing entries don't age out.
func (nm *notebookManager) MarkUsed(id string) (notebookEntry, error) {
	nm.mu.Lock()
	defer nm.mu.Unlock()
	if err := nm.openLocked(); err != nil {
		return notebookEntry{}, err
	}
	row, ok, err := nm.sidecar.GetNotebookRowChecked(nm.repoKey, id)
	if err != nil {
		return notebookEntry{}, err
	}
	if !ok {
		return notebookEntry{}, fmt.Errorf("notebook entry %q not found", id)
	}
	entry := rowToEntry(row)
	entry.UsedCount++
	entry.LastUsed = time.Now().UTC()
	if err := nm.sidecar.UpsertNotebook(nm.repoKey, entryToRow(entry)); err != nil {
		return notebookEntry{}, err
	}
	return entry, nil
}

// pruneLocked removes entries whose LastUsed (or Updated, when never
// used) is older than the TTL via a bounded DELETE on the sidecar.
// Best-effort — a failure is silent so the next call retries.
func (nm *notebookManager) pruneLocked() {
	if nm.sidecar == nil || nm.ttl <= 0 {
		return
	}
	cutoff := time.Now().UTC().Add(-nm.ttl)
	if err := nm.sidecar.NotebookPrune(nm.repoKey, cutoff); err != nil {
		nm.warn("prune notebook entries failed", zap.Error(err))
	}
}

// newNotebookID returns a short random hex string suitable for an
// entry id. 16 chars = 8 bytes = ample collision resistance
// for a per-repo notebook.
func newNotebookID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "nb" + hex.EncodeToString(buf[:])
}

// notebookFrontmatterRe matches the YAML-ish frontmatter block at
// the top of a notebook file. The block opens with --- on its own
// line and closes with --- on its own line; everything after is the
// body.
var notebookFrontmatterRe = regexp.MustCompile(`(?s)^---\n(.*?)\n---\n?`)

// notebookMarshal renders an entry as a markdown file: YAML
// frontmatter for metadata + the verbatim body below. Field order
// is stable so re-saves produce byte-identical output when nothing
// material changed.
func notebookMarshal(e notebookEntry) string {
	var b strings.Builder
	b.WriteString("---\n")
	if e.Title != "" {
		fmt.Fprintf(&b, "title: %s\n", yamlEscapeOneLine(e.Title))
	}
	if len(e.Tags) > 0 {
		fmt.Fprintf(&b, "tags: [%s]\n", strings.Join(e.Tags, ", "))
	}
	if !e.Created.IsZero() {
		fmt.Fprintf(&b, "created: %s\n", e.Created.UTC().Format(time.RFC3339Nano))
	}
	if !e.Updated.IsZero() {
		fmt.Fprintf(&b, "updated: %s\n", e.Updated.UTC().Format(time.RFC3339Nano))
	}
	if !e.LastUsed.IsZero() {
		fmt.Fprintf(&b, "last_used: %s\n", e.LastUsed.UTC().Format(time.RFC3339Nano))
	}
	if e.UsedCount > 0 {
		fmt.Fprintf(&b, "used_count: %d\n", e.UsedCount)
	}
	b.WriteString("---\n\n")
	b.WriteString(e.Body)
	if !strings.HasSuffix(e.Body, "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

// notebookUnmarshal parses the frontmatter + body shape written by
// notebookMarshal. Unknown fields are ignored; malformed dates are
// silently skipped (zero-valued in the result).
func notebookUnmarshal(s string) (notebookEntry, error) {
	m := notebookFrontmatterRe.FindStringSubmatchIndex(s)
	if m == nil {
		// No frontmatter — treat entire content as Body.
		return notebookEntry{Body: s}, nil
	}
	header := s[m[2]:m[3]]
	body := s[m[1]:]
	body = strings.TrimLeft(body, "\n")

	entry := notebookEntry{Body: body}
	for _, line := range strings.Split(header, "\n") {
		line = strings.TrimRight(line, "\r")
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "title":
			entry.Title = yamlUnescapeOneLine(v)
		case "tags":
			entry.Tags = parseYAMLInlineList(v)
		case "created":
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				entry.Created = t
			}
		case "updated":
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				entry.Updated = t
			}
		case "last_used":
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				entry.LastUsed = t
			}
		case "used_count":
			var n uint64
			_, _ = fmt.Sscanf(v, "%d", &n)
			entry.UsedCount = n
		}
	}
	return entry, nil
}

// yamlEscapeOneLine quotes a value when it contains characters that
// would break the simple `key: value` shape on read.
func yamlEscapeOneLine(s string) string {
	if strings.ContainsAny(s, ":#\"\n") {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return s
}

func yamlUnescapeOneLine(s string) string {
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2 {
		s = s[1 : len(s)-1]
		return strings.ReplaceAll(s, `\"`, `"`)
	}
	return s
}

// parseYAMLInlineList parses the `[a, b, c]` form we emit for tags.
// Tolerates surrounding spaces, missing brackets, and empty strings.
func parseYAMLInlineList(s string) []string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}
