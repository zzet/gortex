package zed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
)

// jsonEntry records the byte offsets of one key/value pair in a JSONC
// object. Offsets point into the original file bytes so a merge can
// splice in our entry while leaving every other byte — including
// comments and formatting — untouched.
type jsonEntry struct {
	key        string
	keyStart   int
	valueStart int
	valueEnd   int
}

func gortexServerEntry() map[string]any {
	return map[string]any{
		"source":  "custom",
		"command": "gortex",
		"args":    []string{"mcp"},
	}
}

// utf8BOM is the byte-order mark some editors write at the head of a
// settings file. It is not JSON, so it is skipped rather than being
// mistaken for a broken file.
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// skipJSONSpace returns the first index at or after i that is not
// whitespace or a JSONC comment.
func skipJSONSpace(data []byte, i int) int {
	if i == 0 && bytes.HasPrefix(data, utf8BOM) {
		i = len(utf8BOM)
	}
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
			i++
			continue
		case '/':
			if i+1 < len(data) && data[i+1] == '/' {
				i += 2
				for i < len(data) && data[i] != '\n' {
					i++
				}
				continue
			}
			if i+1 < len(data) && data[i+1] == '*' {
				i += 2
				for i+1 < len(data) && (data[i] != '*' || data[i+1] != '/') {
					i++
				}
				if i+1 < len(data) {
					i += 2
				} else {
					i = len(data)
				}
				continue
			}
		}
		break
	}
	return i
}

func scanJSONString(data []byte, i int) (int, bool) {
	if i >= len(data) || data[i] != '"' {
		return i, false
	}
	i++
	for i < len(data) {
		switch data[i] {
		case '\\':
			i += 2
		case '"':
			return i + 1, true
		default:
			i++
		}
	}
	return i, false
}

func scanJSONValue(data []byte, i int) (int, bool) {
	i = skipJSONSpace(data, i)
	if i >= len(data) {
		return i, false
	}
	switch data[i] {
	case '"':
		return scanJSONString(data, i)
	case '{', '[':
		open := data[i]
		closeCh := byte('}')
		if open == '[' {
			closeCh = ']'
		}
		i++
		for {
			i = skipJSONSpace(data, i)
			if i >= len(data) {
				return i, false
			}
			if data[i] == closeCh {
				return i + 1, true
			}
			if open == '{' {
				_, ok := scanJSONString(data, i)
				if !ok {
					return i, false
				}
				i, _ = scanJSONString(data, i)
				i = skipJSONSpace(data, i)
				if i >= len(data) || data[i] != ':' {
					return i, false
				}
				i++
			}
			var ok bool
			i, ok = scanJSONValue(data, i)
			if !ok {
				return i, false
			}
			i = skipJSONSpace(data, i)
			if i >= len(data) {
				return i, false
			}
			if data[i] == ',' {
				i++
				continue
			}
			if data[i] == closeCh {
				return i + 1, true
			}
			return i, false
		}
	default:
		start := i
		for i < len(data) {
			c := data[i]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',' || c == '}' || c == ']' {
				break
			}
			if c == '/' && i+1 < len(data) && (data[i+1] == '/' || data[i+1] == '*') {
				break
			}
			i++
		}
		return i, i > start
	}
}

func rootObjectOpen(data []byte) (int, bool) {
	i := skipJSONSpace(data, 0)
	if i < len(data) && data[i] == '{' {
		return i, true
	}
	return 0, false
}

func scanObjectEntries(data []byte, open int) ([]jsonEntry, int, bool) {
	if open < 0 || open >= len(data) || data[open] != '{' {
		return nil, 0, false
	}
	entries := make([]jsonEntry, 0)
	i := open + 1
	for {
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return nil, 0, false
		}
		if data[i] == '}' {
			return entries, i, true
		}
		if data[i] != '"' {
			return nil, 0, false
		}
		keyStart := i
		keyEnd, ok := scanJSONString(data, i)
		if !ok {
			return nil, 0, false
		}
		var key string
		if err := json.Unmarshal(data[keyStart:keyEnd], &key); err != nil {
			return nil, 0, false
		}
		i = skipJSONSpace(data, keyEnd)
		if i >= len(data) || data[i] != ':' {
			return nil, 0, false
		}
		i = skipJSONSpace(data, i+1)
		valueStart := i
		valueEnd, ok := scanJSONValue(data, i)
		if !ok {
			return nil, 0, false
		}
		entries = append(entries, jsonEntry{
			key:        key,
			keyStart:   keyStart,
			valueStart: valueStart,
			valueEnd:   valueEnd,
		})
		i = skipJSONSpace(data, valueEnd)
		if i >= len(data) {
			return nil, 0, false
		}
		if data[i] == ',' {
			i++
			continue
		}
		if data[i] == '}' {
			return entries, i, true
		}
		return nil, 0, false
	}
}

// lineIndent returns the whitespace indentation on the line containing
// pos, when pos is preceded only by that indentation.
func lineIndent(data []byte, pos int) string {
	if pos > len(data) {
		pos = len(data)
	}
	start := pos
	for start > 0 && data[start-1] != '\n' {
		start--
	}
	end := start
	for end < pos && (data[end] == ' ' || data[end] == '\t') {
		end++
	}
	if end == pos {
		return string(data[start:end])
	}
	return ""
}

func formatJSONValue(v any, indent string) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		b, _ = json.Marshal(v)
	}
	return strings.ReplaceAll(string(b), "\n", "\n"+indent)
}

func insertMember(data []byte, entries []jsonEntry, close int, key string, val any) []byte {
	indent := ""
	if len(entries) > 0 {
		indent = lineIndent(data, entries[0].keyStart)
	} else {
		indent = lineIndent(data, close) + "  "
	}
	if indent == "" {
		indent = "  "
	}
	member := indent + `"` + key + `": ` + formatJSONValue(val, indent)
	trailingComma := false
	if len(entries) > 0 {
		idx := skipJSONSpace(data, entries[len(entries)-1].valueEnd)
		trailingComma = idx < close && data[idx] == ','
	}
	sep := "\n"
	if len(entries) > 0 && !trailingComma {
		sep = ",\n"
	}
	insert := sep + member + "\n" + lineIndent(data, close)
	if bytes.Contains(data, []byte("\r\n")) {
		// Keep a CRLF file's line endings rather than mixing in LFs.
		insert = strings.ReplaceAll(insert, "\n", "\r\n")
	}
	out := make([]byte, 0, len(data)+len(insert))
	out = append(out, data[:close]...)
	out = append(out, insert...)
	out = append(out, data[close:]...)
	return out
}

func removeMember(data []byte, entries []jsonEntry, idx int) []byte {
	e := entries[idx]
	i := skipJSONSpace(data, e.valueEnd)
	if i < len(data) && data[i] == ',' {
		out := make([]byte, 0, len(data))
		out = append(out, data[:e.keyStart]...)
		out = append(out, data[i+1:]...)
		return out
	}
	if idx > 0 {
		comma := skipJSONSpace(data, entries[idx-1].valueEnd)
		if comma < len(data) && data[comma] == ',' {
			out := make([]byte, 0, len(data))
			out = append(out, data[:comma]...)
			out = append(out, data[e.valueEnd:]...)
			return out
		}
	}
	out := make([]byte, 0, len(data))
	out = append(out, data[:e.keyStart]...)
	out = append(out, data[e.valueEnd:]...)
	return out
}

func findEntry(entries []jsonEntry, key string) int {
	for i, e := range entries {
		if e.key == key {
			return i
		}
	}
	return -1
}

// upsertGortexText merges the gortex context_servers entry into a JSONC
// document at the byte level, preserving comments and every unrelated
// setting. Returns changed=false when the entry already exists and force
// is not set.
func upsertGortexText(data []byte, entry map[string]any, force bool) ([]byte, bool, error) {
	open, ok := rootObjectOpen(data)
	if !ok {
		return nil, false, errors.New("settings root is not a JSON object")
	}
	entries, close, ok := scanObjectEntries(data, open)
	if !ok {
		return nil, false, errors.New("could not parse settings object")
	}
	csIdx := findEntry(entries, "context_servers")
	if csIdx < 0 {
		val := map[string]any{"gortex": entry}
		return insertMember(data, entries, close, "context_servers", val), true, nil
	}
	cs := entries[csIdx]
	if cs.valueStart < len(data) && data[cs.valueStart] == '{' {
		inner, innerClose, ok := scanObjectEntries(data, cs.valueStart)
		if !ok {
			return nil, false, errors.New("could not parse context_servers object")
		}
		gIdx := findEntry(inner, "gortex")
		if gIdx < 0 {
			return insertMember(data, inner, innerClose, "gortex", entry), true, nil
		}
		if !force {
			return data, false, nil
		}
		indent := lineIndent(data, inner[gIdx].valueStart)
		repl := formatJSONValue(entry, indent)
		out := make([]byte, 0, len(data)+len(repl))
		out = append(out, data[:inner[gIdx].valueStart]...)
		out = append(out, repl...)
		out = append(out, data[inner[gIdx].valueEnd:]...)
		return out, true, nil
	}
	indent := lineIndent(data, cs.valueStart)
	repl := formatJSONValue(map[string]any{"gortex": entry}, indent)
	out := make([]byte, 0, len(data)+len(repl))
	out = append(out, data[:cs.valueStart]...)
	out = append(out, repl...)
	out = append(out, data[cs.valueEnd:]...)
	return out, true, nil
}

// removeGortexText strips the gortex context_servers entry from a JSONC
// document, preserving comments and unrelated keys. If context_servers
// becomes empty it is removed too.
func removeGortexText(data []byte) ([]byte, bool, error) {
	open, ok := rootObjectOpen(data)
	if !ok {
		return data, false, nil
	}
	entries, _, ok := scanObjectEntries(data, open)
	if !ok {
		return data, false, nil
	}
	csIdx := findEntry(entries, "context_servers")
	if csIdx < 0 {
		return data, false, nil
	}
	cs := entries[csIdx]
	if cs.valueStart >= len(data) || data[cs.valueStart] != '{' {
		return data, false, nil
	}
	inner, _, ok := scanObjectEntries(data, cs.valueStart)
	if !ok {
		return data, false, nil
	}
	gIdx := findEntry(inner, "gortex")
	if gIdx < 0 {
		return data, false, nil
	}
	out := removeMember(data, inner, gIdx)

	// Re-scan after the splice so an emptied context_servers object can
	// be removed from the root as well.
	open2, ok := rootObjectOpen(out)
	if !ok {
		return out, true, nil
	}
	entries2, _, ok := scanObjectEntries(out, open2)
	if !ok {
		return out, true, nil
	}
	csIdx2 := findEntry(entries2, "context_servers")
	if csIdx2 < 0 {
		return out, true, nil
	}
	cs2 := entries2[csIdx2]
	inner2, _, ok := scanObjectEntries(out, cs2.valueStart)
	if ok && len(inner2) == 0 {
		out = removeMember(out, entries2, csIdx2)
	}
	return out, true, nil
}

func parseJSONCMap(data []byte) (map[string]any, bool) {
	var root map[string]any
	if err := json.Unmarshal(agents.StripJSONComments(bytes.TrimPrefix(data, utf8BOM)), &root); err != nil {
		return nil, false
	}
	if root == nil {
		root = make(map[string]any)
	}
	return root, true
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func mergeZedSettings(w io.Writer, path string, opts agents.ApplyOpts) (agents.FileAction, error) {
	entry := gortexServerEntry()
	var data []byte
	// original holds the bytes as they were on disk, kept for a .bak
	// whenever zed's write would drop content we could not preserve.
	var original []byte
	backupReason := ""
	existed := false
	existingPerm := os.FileMode(0)

	if info, err := os.Stat(path); err == nil {
		existed = true
		existingPerm = info.Mode().Perm()
	}
	read, err := os.ReadFile(path)
	switch {
	case err == nil:
		existed = true
		original = read
		if len(bytes.TrimSpace(read)) == 0 {
			data = []byte("{}")
		} else if root, ok := parseJSONCMap(read); !ok {
			backupReason = "was malformed"
			data = []byte("{}")
		} else {
			data = read
			if servers, ok := root["context_servers"].(map[string]any); ok {
				if _, exists := servers["gortex"]; exists && !opts.Force {
					return agents.FileAction{Path: path, Action: agents.ActionSkip, Reason: "already-configured"}, nil
				}
			} else if root["context_servers"] != nil {
				return agents.FileAction{}, fmt.Errorf("context_servers in %s is not a JSON object; the file was left unchanged", path)
			}
		}
	case errors.Is(err, os.ErrNotExist):
		data = []byte("{}")
	default:
		return agents.FileAction{}, fmt.Errorf("read %s: %w", path, err)
	}

	out, changed, err := upsertGortexText(data, entry, opts.Force)
	if err != nil {
		// A file that parsed as JSONC but confused the span scanner is
		// rewritten as plain JSON rather than left half-merged. That
		// rewrite drops the file's comments, so keep the original.
		if backupReason == "" && original != nil {
			backupReason = "could not be merged in place"
		}
		root, _ := parseJSONCMap(data)
		if root == nil {
			root = make(map[string]any)
		}
		servers, _ := root["context_servers"].(map[string]any)
		if servers == nil {
			servers = make(map[string]any)
		}
		if _, exists := servers["gortex"]; exists && !opts.Force {
			return agents.FileAction{Path: path, Action: agents.ActionSkip, Reason: "already-configured"}, nil
		}
		servers["gortex"] = entry
		root["context_servers"] = servers
		marshaled, mErr := json.MarshalIndent(root, "", "  ")
		if mErr != nil {
			return agents.FileAction{}, fmt.Errorf("marshal %s: %w", path, mErr)
		}
		out = marshaled
		changed = true
	}
	if !changed {
		return agents.FileAction{Path: path, Action: agents.ActionSkip, Reason: "already-configured"}, nil
	}

	newRoot, ok := parseJSONCMap(out)
	keys := []string{"context_servers"}
	if ok {
		keys = sortedKeys(newRoot)
	}

	if opts.DryRun {
		action := agents.ActionWouldCreate
		if existed {
			action = agents.ActionWouldMerge
		}
		return agents.FileAction{Path: path, Action: action, Keys: keys}, nil
	}
	if backupReason != "" && original != nil {
		// Never overwrite the user's file when we could not first keep
		// a copy of what we are about to drop.
		if err := agents.AtomicWriteFile(path+".bak", original, 0o600); err != nil {
			return agents.FileAction{}, fmt.Errorf("backup %s: %w", path+".bak", err)
		}
	}
	perm := os.FileMode(0o644)
	if existed && existingPerm != 0 {
		perm = existingPerm
	}
	if err := agents.AtomicWriteFile(path, out, perm); err != nil {
		return agents.FileAction{}, err
	}
	action := agents.ActionCreate
	if existed {
		action = agents.ActionMerge
	}
	internalutil.Logf(w, "[gortex init] %s Zed settings %s", actionVerb(action), path)
	if backupReason != "" && original != nil {
		internalutil.Logf(w, "[gortex init] %s %s; backup saved to %s", path, backupReason, path+".bak")
	}
	return agents.FileAction{Path: path, Action: action, Keys: keys}, nil
}

func actionVerb(action agents.ActionKind) string {
	if action == agents.ActionMerge {
		return "merged"
	}
	return "created"
}

// isEmptyJSONObject reports whether data holds nothing but an empty JSON
// object and whitespace. Comments deliberately count as content: a file
// whose only other bytes are comments is kept, so they are not lost.
func isEmptyJSONObject(data []byte) bool {
	i := 0
	skipSpace := func() {
		for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\n' || data[i] == '\r') {
			i++
		}
	}
	skipSpace()
	if i >= len(data) || data[i] != '{' {
		return false
	}
	i++
	skipSpace()
	if i >= len(data) || data[i] != '}' {
		return false
	}
	i++
	skipSpace()
	return i == len(data)
}

// cleanupLegacySettings removes the gortex context_servers entry from
// the pre-fix macOS settings file. When nothing but an empty object and
// whitespace would be left the file is deleted; otherwise it is rewritten
// with the entry removed and the rest of its contents (including comments)
// preserved.
func cleanupLegacySettings(w io.Writer, legacy string, opts agents.ApplyOpts) (*agents.FileAction, error) {
	data, err := os.ReadFile(legacy)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	root, ok := parseJSONCMap(data)
	if !ok {
		return nil, nil
	}
	servers, ok := root["context_servers"].(map[string]any)
	if !ok {
		return nil, nil
	}
	if _, exists := servers["gortex"]; !exists {
		return nil, nil
	}
	delete(servers, "gortex")
	if len(servers) == 0 {
		delete(root, "context_servers")
	} else {
		root["context_servers"] = servers
	}

	out, changed, err := removeGortexText(data)
	backup := false
	if err != nil || !changed {
		// Falling back to a plain JSON rewrite drops the file's
		// comments, so it keeps a copy of the original.
		out, err = json.MarshalIndent(root, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("marshal %s: %w", legacy, err)
		}
		backup = true
	}
	if isEmptyJSONObject(out) {
		if opts.DryRun {
			return &agents.FileAction{Path: legacy, Action: agents.ActionWouldDelete}, nil
		}
		if err := os.Remove(legacy); err != nil {
			return nil, err
		}
		internalutil.Logf(w, "[gortex init] removed legacy Zed settings %s", legacy)
		return &agents.FileAction{Path: legacy, Action: agents.ActionDelete}, nil
	}
	if opts.DryRun {
		return &agents.FileAction{Path: legacy, Action: agents.ActionWouldMerge, Keys: []string{"context_servers"}}, nil
	}
	if backup {
		if err := agents.AtomicWriteFile(legacy+".bak", data, 0o600); err != nil {
			return nil, fmt.Errorf("backup %s: %w", legacy+".bak", err)
		}
		internalutil.Logf(w, "[gortex init] %s could not be merged in place; backup saved to %s", legacy, legacy+".bak")
	}
	perm := os.FileMode(0o644)
	if info, statErr := os.Stat(legacy); statErr == nil && info.Mode().Perm() != 0 {
		perm = info.Mode().Perm()
	}
	if err := agents.AtomicWriteFile(legacy, out, perm); err != nil {
		return nil, err
	}
	internalutil.Logf(w, "[gortex init] removed gortex entry from legacy Zed settings %s", legacy)
	return &agents.FileAction{Path: legacy, Action: agents.ActionMerge, Keys: []string{"context_servers"}}, nil
}
