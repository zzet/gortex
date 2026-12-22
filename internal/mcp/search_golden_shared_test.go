package mcp

import (
	"bytes"
	"encoding/json"
	"flag"
	"regexp"
	"strings"

	wire "github.com/gortexhq/gcx-go"
)

var updateSearchGolden = flag.Bool("update-search-golden", false, "rewrite the search_symbols / search_text goldens")

// searchGoldenCursor matches a page cursor, which names a sequence minted at
// random on every call.
var searchGoldenCursor = regexp.MustCompile(`"next_cursor":"[A-Za-z0-9_-]+"`)

var searchGoldenAbsolutePath = regexp.MustCompile(`("absolute_file_path"\s*:\s*)("(?:\\.|[^"\\])*")`)

func normalizeSearchGoldenRoots(got string, roots []string) string {
	// Rewrite only the path string token, retaining field order, whitespace,
	// exact numeric spelling and every unrelated source string byte.
	if json.Valid([]byte(got)) {
		return searchGoldenAbsolutePath.ReplaceAllStringFunc(got, func(match string) string {
			parts := searchGoldenAbsolutePath.FindStringSubmatch(match)
			var path string
			if json.Unmarshal([]byte(parts[2]), &path) != nil {
				return match
			}
			normalized := normalizeSearchGoldenPath(path, roots)
			if normalized == path {
				return match
			}
			encoded, err := json.Marshal(normalized)
			if err != nil {
				return match
			}
			return parts[1] + string(encoded)
		})
	}
	if strings.HasPrefix(got, "GCX1 ") {
		lines := strings.Split(got, "\n")
		column := -1
		for _, word := range strings.Fields(lines[0]) {
			if fields, ok := strings.CutPrefix(word, "fields="); ok {
				for i, name := range strings.Split(fields, ",") {
					if name == "path_abs" {
						column = i
					}
				}
			}
		}
		if column >= 0 {
			for i, line := range lines[1:] {
				if strings.HasPrefix(line, "#") {
					continue
				}
				fields := strings.Split(line, "\t")
				if column < len(fields) {
					fields[column] = normalizeSearchGoldenGCXPath(fields[column], roots)
					lines[i+1] = strings.Join(fields, "\t")
				}
			}
		}
		return strings.Join(lines, "\n")
	}
	for _, root := range roots {
		got = strings.ReplaceAll(got, root, "$ROOT")
	}
	return got
}

func normalizeSearchGoldenGCXPath(field string, roots []string) string {
	// A GCX cell escapes backslashes itself. Decode ONLY this declared path
	// cell; rebuilding the row would rewrite unrelated source/signature bytes.
	decoder := wire.NewDecoder(strings.NewReader("GCX1 tool=golden fields=path_abs\n" + field + "\n"))
	if row, err := decoder.NextRow(); err == nil {
		path := row["path_abs"]
		if normalized := normalizeSearchGoldenPath(path, roots); normalized != path {
			var encoded bytes.Buffer
			encoder := wire.NewEncoder(&encoded, wire.Header{Tool: "golden", Fields: []string{"path_abs"}})
			if encoder.WriteRow(normalized) == nil && encoder.Close() == nil {
				if _, row, ok := strings.Cut(encoded.String(), "\n"); ok {
					return strings.TrimSuffix(row, "\n")
				}
			}
		}
	}
	// Retain compatibility with older hand-written raw-path fixtures. A
	// non-owned path keeps its original escaped spelling byte for byte.
	return normalizeSearchGoldenPath(field, roots)
}

func normalizeSearchGoldenPath(path string, roots []string) string {
	original := path
	path = strings.ReplaceAll(path, `\`, "/")
	for _, root := range roots {
		root = strings.TrimSuffix(strings.ReplaceAll(root, `\`, "/"), "/")
		if path == root {
			return "$ROOT"
		}
		if strings.HasPrefix(path, root+"/") {
			return "$ROOT" + strings.TrimPrefix(path, root)
		}
	}
	return original
}
