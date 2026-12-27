//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/secretredact"
)

// TestReadFile_LineWindow covers the offset/limit line-window added to
// read_file: a bounded read returns exactly the requested lines plus a
// window descriptor, instead of the whole file.
func TestReadFile_LineWindow(t *testing.T) {
	srv, dir := setupTestServer(t)
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		b.WriteString("line")
		b.WriteByte(byte('0' + i%10))
		b.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lines.txt"), []byte(b.String()), 0o644))

	// offset + limit: lines 3..5 inclusive.
	r := callTool(t, srv, "read_file", map[string]any{
		"path":   "lines.txt",
		"offset": 3,
		"limit":  3,
	})
	m := extractTextResult(t, r)
	assert.Equal(t, "line3\nline4\nline5", m["content"],
		"offset/limit must return exactly the requested line window")
	win, ok := m["window"].(map[string]any)
	require.True(t, ok, "windowed read must carry a window descriptor")
	assert.EqualValues(t, 3, win["start_line"])
	assert.EqualValues(t, 5, win["end_line"])
	assert.EqualValues(t, 10, win["total_lines"])

	// limit-only starts at line 1.
	r = callTool(t, srv, "read_file", map[string]any{"path": "lines.txt", "limit": 2})
	m = extractTextResult(t, r)
	assert.Equal(t, "line1\nline2", m["content"])

	// offset-only reads to EOF.
	r = callTool(t, srv, "read_file", map[string]any{"path": "lines.txt", "offset": 9})
	m = extractTextResult(t, r)
	assert.Equal(t, "line9\nline0", m["content"])
	win, _ = m["window"].(map[string]any)
	assert.EqualValues(t, 10, win["end_line"])

	// offset past EOF yields an empty window, not an error.
	r = callTool(t, srv, "read_file", map[string]any{"path": "lines.txt", "offset": 99})
	m = extractTextResult(t, r)
	assert.Equal(t, "", m["content"])

	// No offset/limit => whole file, no window descriptor.
	r = callTool(t, srv, "read_file", map[string]any{"path": "lines.txt"})
	m = extractTextResult(t, r)
	assert.Contains(t, m["content"], "line1\n")
	assert.Contains(t, m["content"], "line0")
	_, has := m["window"]
	assert.False(t, has, "a full read must not carry a window descriptor")
}

// TestWindowFileLines unit-tests the slicing helper directly, including the
// trailing-newline phantom-line handling.
func TestWindowFileLines(t *testing.T) {
	content := []byte("a\nb\nc\nd\n") // 4 lines + trailing newline

	out, applied, start, end, total := windowFileLines(content, 2, 2)
	assert.True(t, applied)
	assert.Equal(t, "b\nc", string(out))
	assert.Equal(t, 2, start)
	assert.Equal(t, 3, end)
	assert.Equal(t, 4, total, "trailing newline must not inflate the line count")

	// Unset => no window.
	out, applied, _, _, _ = windowFileLines(content, 0, 0)
	assert.False(t, applied)
	assert.Equal(t, content, out)

	// limit past EOF clamps to the last line.
	out, _, start, end, total = windowFileLines(content, 3, 99)
	assert.Equal(t, "c\nd", string(out))
	assert.Equal(t, 3, start)
	assert.Equal(t, 4, end)
	assert.Equal(t, 4, total)
}

func TestReadFileWindow_MultilineSecretRedactionBoundsAndPerWindowBinary(t *testing.T) {
	hasOmissionKind := func(m map[string]any, kind string) bool {
		raw, ok := m["omissions"].([]any)
		if !ok {
			return false
		}
		for _, item := range raw {
			if om, ok := item.(map[string]any); ok && om["kind"] == kind {
				return true
			}
		}
		return false
	}

	t.Run("k8s_secret_yaml_window_skips_kind_header", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		const b64Secret = "c3VwZXJzZWNyZXRkYnBhc3N3b3JkMTIzNDU2"
		const plainSecret = "k8s-super-secret-plaintext-token-998877"
		var yamlBuf strings.Builder
		yamlBuf.WriteString("apiVersion: v1\nkind: Secret\nmetadata:\n  name: app-creds\n  annotations:\n")
		for i := 1; i <= 100; i++ {
			fmt.Fprintf(&yamlBuf, "    note-%03d: \"padding-%03d\"\n", i, i)
		}
		yamlBuf.WriteString("data:\n  db_password: " + b64Secret + "\nstringData:\n  api_token: " + plainSecret + "\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "k8s_secret.yaml"), []byte(yamlBuf.String()), 0o644))
		wantTotal := strings.Count(yamlBuf.String(), "\n")

		// Window 1 (non-secret header/annotations): no false secrets_withheld omission.
		rHead := callTool(t, srv, "read_file", map[string]any{
			"path":   "k8s_secret.yaml",
			"offset": 1,
			"limit":  10,
		})
		mHead := extractTextResult(t, rHead)
		assert.False(t, hasOmissionKind(mHead, "secrets_withheld"))

		// Window 2 (past `kind: Secret` header): data/stringData must still be redacted.
		rData := callTool(t, srv, "read_file", map[string]any{
			"path":   "k8s_secret.yaml",
			"offset": 105,
			"limit":  10,
		})
		mData := extractTextResult(t, rData)
		body, _ := mData["content"].(string)
		assert.NotContains(t, body, b64Secret)
		assert.NotContains(t, body, plainSecret)
		assert.Contains(t, body, secretredact.Placeholder)
		assert.True(t, hasOmissionKind(mData, "secrets_withheld"))
		win, _ := mData["window"].(map[string]any)
		assert.EqualValues(t, 105, win["start_line"])
		assert.EqualValues(t, wantTotal, win["total_lines"])
	})

	t.Run("pem_private_key_crossing_window_boundary", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		var pemBuf strings.Builder
		pemBuf.WriteString("package creds\n\nconst key = `\n-----BEGIN RSA PRIVATE KEY-----\n")
		for i := 1; i <= 20; i++ {
			fmt.Fprintf(&pemBuf, "MIIEpAIBAAKCAQEA_SECRET_BODY_%02d\n", i)
		}
		pemBuf.WriteString("-----END RSA PRIVATE KEY-----\n`\nconst afterPEM = true\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pem_key.go"), []byte(pemBuf.String()), 0o644))
		wantTotal := strings.Count(pemBuf.String(), "\n")

		// Window starts inside the PEM body, skipping BEGIN marker on line 4.
		r := callTool(t, srv, "read_file", map[string]any{
			"path":   "pem_key.go",
			"offset": 12,
			"limit":  8,
		})
		m := extractTextResult(t, r)
		body, _ := m["content"].(string)
		assert.NotContains(t, body, "MIIEpAIBAAKCAQEA_SECRET_BODY_")
		assert.True(t, hasOmissionKind(m, "secrets_withheld"))
		win, _ := m["window"].(map[string]any)
		assert.EqualValues(t, 12, win["start_line"])
		assert.EqualValues(t, 19, win["end_line"])
		assert.EqualValues(t, wantTotal, win["total_lines"])

		// Line after the PEM block keeps its exact disk line number (no drift).
		rAfter := callTool(t, srv, "read_file", map[string]any{
			"path":   "pem_key.go",
			"offset": wantTotal,
			"limit":  1,
		})
		mAfter := extractTextResult(t, rAfter)
		assert.Equal(t, "const afterPEM = true", mAfter["content"])
	})

	t.Run("multiline_toml_secret_preserves_disk_line_numbers", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		tomlSrc := strings.Join([]string{
			`name = "svc"`,
			`api_secret = """`,
			`multiline-secret-line-1`,
			`multiline-secret-line-2`,
			`"""`,
			`marker = "exact-line-6"`,
		}, "\n") + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "app.toml"), []byte(tomlSrc), 0o644))

		r := callTool(t, srv, "read_file", map[string]any{
			"path":   "app.toml",
			"offset": 6,
			"limit":  1,
		})
		m := extractTextResult(t, r)
		assert.Equal(t, `marker = "exact-line-6"`, m["content"],
			"multi-line secret redaction must not shift later line numbers")
		win, _ := m["window"].(map[string]any)
		assert.EqualValues(t, 6, win["start_line"])
		assert.EqualValues(t, 6, win["total_lines"])
	})

	t.Run("early_nul_keeps_per_window_binary_detection_and_redacts_later_text_window", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		var buf strings.Builder
		buf.WriteString("BIN\x00HEADER\x00DATA\nline2\nline3\n")
		for i := 4; i <= 15; i++ {
			fmt.Fprintf(&buf, "note_%02d=ok\n", i)
		}
		buf.WriteString("DB_PASSWORD=SuperSecretAfterNul99\n")
		buf.WriteString("TAIL=done\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "mixed.env"), []byte(buf.String()), 0o644))

		// Windowing into the text region past the early NUL must not be marked
		// binary and must still redact DB_PASSWORD.
		r := callTool(t, srv, "read_file", map[string]any{
			"path":   "mixed.env",
			"offset": 15,
			"limit":  3,
		})
		m := extractTextResult(t, r)
		body, _ := m["content"].(string)
		assert.False(t, hasOmissionKind(m, "binary"), "text window after early NUL must not be labelled binary")
		assert.NotContains(t, body, "SuperSecretAfterNul99")
		assert.Contains(t, body, secretredact.Placeholder)
		assert.True(t, hasOmissionKind(m, "secrets_withheld"))
	})

	t.Run("size_bound_refuses_partial_reads_with_multiline_secrets", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		origLimit := maxReadFileWholeFileRedactionBytes
		maxReadFileWholeFileRedactionBytes = 512
		t.Cleanup(func() { maxReadFileWholeFileRedactionBytes = origLimit })

		const dataVal = "c3VwZXJzZWNyZXRkYXRhdmFsdWUxMjM0NTY="
		const apiSecret = "window-local-secret-value-5566"
		var yamlBuf strings.Builder
		yamlBuf.WriteString("apiVersion: v1\nkind: Secret\nmetadata:\n  name: oversized\n  annotations:\n")
		for i := 1; i <= 30; i++ {
			fmt.Fprintf(&yamlBuf, "    pad-%02d: \"%s\"\n", i, strings.Repeat("p", 30))
		}
		yamlBuf.WriteString("data:\n  opaque_entry: " + dataVal + "\n  api_secret: " + apiSecret + "\n")
		require.Greater(t, yamlBuf.Len(), 1024)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "large_secret.yaml"), []byte(yamlBuf.String()), 0o644))

		// Above the whole-file cap, the `kind: Secret` header above the window
		// can't be taken into account, so the read is refused.
		rCapped := callTool(t, srv, "read_file", map[string]any{
			"path":   "large_secret.yaml",
			"offset": 35,
			"limit":  5,
		})
		require.True(t, rCapped.IsError)
		assert.NotContains(t, fmt.Sprint(rCapped.Content), dataVal)
		assert.NotContains(t, fmt.Sprint(rCapped.Content), apiSecret)

		// Raising the cap back above file size re-enables whole-file context redaction.
		maxReadFileWholeFileRedactionBytes = int64(yamlBuf.Len() + 64)
		rUncapped := callTool(t, srv, "read_file", map[string]any{
			"path":   "large_secret.yaml",
			"offset": 35,
			"limit":  5,
		})
		mUncapped := extractTextResult(t, rUncapped)
		uncappedBody, _ := mUncapped["content"].(string)
		assert.NotContains(t, uncappedBody, dataVal, "within cap, whole-file redaction must withhold Secret data entries")
		assert.NotContains(t, uncappedBody, apiSecret)
	})

	t.Run("yaml_multiline_credential_key_above_window_is_redacted", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		var yamlBuf strings.Builder
		yamlBuf.WriteString("service:\n  db_password: |\n")
		for i := 1; i <= 12; i++ {
			fmt.Fprintf(&yamlBuf, "    secret-block-line-%02d-xyz987\n", i)
		}
		yamlBuf.WriteString("  port: 8080\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "app.yaml"), []byte(yamlBuf.String()), 0o644))

		// Window starts deep inside the block scalar, well below `db_password: |`.
		r := callTool(t, srv, "read_file", map[string]any{
			"path":   "app.yaml",
			"offset": 10,
			"limit":  6,
		})
		m := extractTextResult(t, r)
		body, _ := m["content"].(string)
		assert.NotContains(t, body, "secret-block-line-")
		assert.Contains(t, body, secretredact.Placeholder)
		assert.Contains(t, body, "port: 8080")
		assert.True(t, hasOmissionKind(m, "secrets_withheld"))
	})

	t.Run("plain_source_window_redacts_single_line_token_without_whole_file_context", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		const tok = "ghp_0123456789abcdef0123456789abcdef0123"
		var src strings.Builder
		src.WriteString("package demo\n\n")
		for i := 1; i <= 40; i++ {
			fmt.Fprintf(&src, "const pad%02d = %d\n", i, i)
		}
		fmt.Fprintf(&src, "const leaked = %q\n", tok)
		src.WriteString("const tail = true\n")
		require.False(t, secretredact.NeedsWholeFileRedaction("demo.go", []byte(src.String()), false))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "demo.go"), []byte(src.String()), 0o644))

		r := callTool(t, srv, "read_file", map[string]any{
			"path":   "demo.go",
			"offset": 42,
			"limit":  4,
		})
		m := extractTextResult(t, r)
		body, _ := m["content"].(string)
		assert.NotContains(t, body, tok)
		assert.Contains(t, body, secretredact.Placeholder)
		assert.True(t, hasOmissionKind(m, "secrets_withheld"))
	})
}

func splitReadFileTextOutput(t *testing.T, res *mcplib.CallToolResult) (string, string, string) {
	t.Helper()
	require.False(t, res.IsError, "unexpected error: %s", toolResultText(res))
	require.Nil(t, res.StructuredContent, "text read_file must not duplicate payload in StructuredContent")
	require.Len(t, res.Content, 1, "session notes must not be joined to file content")
	raw, ok := singleTextContent(res)
	require.True(t, ok)
	header, body, hasSep := strings.Cut(raw, "\n---\n")
	require.True(t, hasSep, "text read_file must carry --- separator:\n%s", raw)
	return raw, header, body
}

func TestReadFileTextMode_MomentumNotesStayOutOfSource(t *testing.T) {
	srv, dir := setupTestServer(t)
	const source = "first\nlast"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "lines.txt"), []byte(source), 0o644))

	legacy := srv.wrapToolHandler(srv.handleReadFile)
	for _, tool := range []string{"read", "read_file"} {
		t.Run(tool, func(t *testing.T) {
			sessionID := "file_momentum_" + tool
			if tool == "read" {
				srv.NoteSessionClient(sessionID, "antigravity-client", "1.0")
			}
			ctx := WithSessionID(t.Context(), sessionID)
			for i := 1; i <= momentumEscalateStreak+1; i++ {
				var res *mcplib.CallToolResult
				if tool == "read" {
					res = callFacadeThroughMiddleware(t, srv, ctx, tool, map[string]any{
						"operation": "file",
						"target":    map[string]any{"file": "lines.txt"},
					})
				} else {
					var err error
					res, err = legacy(ctx, makeReq(tool, map[string]any{"path": "lines.txt", "format": "text"}))
					require.NoError(t, err)
				}
				_, header, body := splitReadFileTextOutput(t, res)
				require.Equal(t, "1-2/2", readHeaderField(header, "lines"))
				require.Equal(t, source, body, "read %d", i)

				var diagnostics any
				if res.Meta != nil {
					diagnostics = res.Meta.AdditionalFields["diagnostics"]
				}
				switch i {
				case momentumReadThreshold:
					require.Equal(t, []string{momentumNote(i)}, diagnostics)
				case momentumEscalateStreak:
					require.Equal(t, []string{momentumEscalationNote(i, false)}, diagnostics)
				default:
					require.Nil(t, diagnostics, "unexpected note on read %d", i)
				}
			}
		})
	}
}

func readHeaderField(header, key string) string {
	prefix := key + ": "
	for _, line := range strings.Split(header, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	return ""
}

// TestReadFileTextMode_WalkWindowsAndSpillUsability exercises AC-1 end-to-end:
// 20 KB multiline TS/Vue fixture with <, >, &, quotes, literal \n, UTF-8, CRLF
// ending in \r\n, blank lines on window boundaries, a heterogeneous 6.5 KB line
// near the top, and an importing file producing a non-empty dependents header.
func TestReadFileTextMode_WalkWindowsAndSpillUsability(t *testing.T) {
	srv, dir := setupTestServer(t)

	var src strings.Builder
	src.WriteString("export function renderWidget(title: string): string {\r\n")
	src.WriteString("  const tpl = `<section data-kind=\"αβγ\">&amp; <span>${title}</span></section>\\n`;\r\n")
	src.WriteString("\r\n") // line 3: blank line
	// Line 4: heterogeneous ~6.5 KB line near the top followed by many short lines.
	src.WriteString("  const widePayload = \"" + strings.Repeat("alpha<beta>&\"γ\"\\n", 360) + "\";\r\n")
	var blankLines []int
	blankLines = append(blankLines, 3)
	for i := 5; i <= 260; i++ {
		if i%12 == 0 {
			src.WriteString("\r\n")
			blankLines = append(blankLines, i)
			continue
		}
		fmt.Fprintf(&src, "  const item_%03d = `<li id=\"%d\">αβγ & <val>%d</val>\\n</li>`; // row %03d\r\n", i, i, i, i)
	}
	src.WriteString("  return tpl + widePayload;\r\n")
	src.WriteString("}\r\n")

	expectedBytes := src.String()
	require.Greater(t, len(expectedBytes), 18_000, "fixture should exceed 18 KB")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "widget.ts"), []byte(expectedBytes), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "importer.ts"),
		[]byte("import { renderWidget } from \"./widget\";\nexport const out = renderWidget(\"ok\");\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blank_lf.ts"), []byte("line1\n\nline3\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "empty.ts"), nil, 0o644))

	_, err := srv.indexer.Index(dir)
	require.NoError(t, err)

	srv.NoteSessionClient("ag_ac1", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_ac1")
	require.NotEmpty(t, srv.fileDependents(ctx, "widget.ts"),
		"importer.ts must produce a real dependents header for widget.ts")

	var assembled strings.Builder
	var firstETag string
	var firstRaw string
	offset := 0
	windows := 0
	for {
		windows++
		require.LessOrEqual(t, windows, 12, "window walk must stay O(totalBytes/budget) and never loop")
		args := map[string]any{
			"operation": "file",
			"target":    map[string]any{"file": "widget.ts"},
		}
		if offset > 0 {
			args["options"] = map[string]any{"offset": offset}
		}
		res := callFacadeThroughMiddleware(t, srv, ctx, "read", args)
		raw, header, body := splitReadFileTextOutput(t, res)
		require.LessOrEqual(t, len(raw), antigravityTextMaxBytes,
			"window %d exceeded antigravity budget (%d bytes)", windows, len(raw))
		require.Contains(t, header, "dependents: ↑ 1 file imports this file: importer.ts")
		require.NotContains(t, raw, `\u003c`, "text mode must not HTML-escape '<'")
		require.NotContains(t, body, `\"`, "text mode must not JSON-escape quotes")
		require.Contains(t, body, "αβγ", "UTF-8 must remain literal")
		require.Contains(t, body, `\n`, "literal backslash-n in source must stay literal")
		// Every CRLF window must have intact \r\n endings (zero dangling \r).
		for idx := 0; idx < len(body); idx++ {
			if body[idx] == '\r' {
				require.True(t, idx+1 < len(body) && body[idx+1] == '\n',
					"window %d left dangling CR at byte %d", windows, idx)
			}
		}

		if windows == 1 {
			firstETag = readHeaderField(header, "etag")
			firstRaw = raw
			require.NotEmpty(t, firstETag)
		}
		assembled.WriteString(body)

		nextLine := readHeaderField(header, "next")
		if nextLine == "" {
			break
		}
		require.Contains(t, nextLine, `read(operation:"file", target:{file:"widget.ts"}`)
		require.NotContains(t, nextLine, "limit:", "budget-windowed next: must omit limit so later windows pack full budget")
		require.NotContains(t, nextLine, `format:"text"`, "default text session must not bloat next: with format:\"text\"")
		m := reNextOffset.FindStringSubmatch(nextLine)
		require.Len(t, m, 2, "next: missing offset: %s", nextLine)
		nextOffset, convErr := strconv.Atoi(m[1])
		require.NoError(t, convErr)
		require.Greater(t, nextOffset, offset, "next offset must strictly advance")
		offset = nextOffset
	}
	require.LessOrEqual(t, windows, 6,
		"heterogeneous early long line must not latch small window count; got %d windows", windows)
	require.Equal(t, expectedBytes, assembled.String(),
		"direct concatenation of window bodies must reproduce exact authorized bytes")

	// 1-line blank-line windows preserve the blank line on both CRLF and LF files.
	blankRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "widget.ts"},
		"options":   map[string]any{"offset": blankLines[0], "limit": 1},
	})
	_, blankHdr, blankBody := splitReadFileTextOutput(t, blankRes)
	require.Equal(t, "\r\n", blankBody)
	require.Contains(t, readHeaderField(blankHdr, "lines"), fmt.Sprintf("%d-%d/", blankLines[0], blankLines[0]))

	lfBlankRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "blank_lf.ts"},
		"options":   map[string]any{"offset": 2, "limit": 1},
	})
	_, _, lfBlankBody := splitReadFileTextOutput(t, lfBlankRes)
	require.Equal(t, "\n", lfBlankBody)

	// Simulate a 4 KB spill of window 1: payload is 1 source line per output line,
	// so middle lines are directly addressable by line range without byte offsets.
	spilledLines := strings.Split(firstRaw, "\n")
	require.Greater(t, len(spilledLines), 10, "spilled text payload must be multi-line, not a 1-line JSON blob")
	midRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "widget.ts"},
		"options":   map[string]any{"offset": 120, "limit": 5},
	})
	_, midHdr, midBody := splitReadFileTextOutput(t, midRes)
	require.Contains(t, readHeaderField(midHdr, "lines"), "120-124/")
	require.Contains(t, midBody, "item_121")
	require.Contains(t, readHeaderField(midHdr, "next"), "offset:125, limit:5")

	// Repeat call 1 with if_none_match: <etag> -> not_modified (dependents_header
	// must not break ETag window stability).
	revalRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "widget.ts"},
		"options":   map[string]any{"if_none_match": firstETag},
	})
	require.False(t, revalRes.IsError, toolResultText(revalRes))
	revalText, ok := singleTextContent(revalRes)
	require.True(t, ok)
	var notMod map[string]any
	require.NoError(t, json.Unmarshal([]byte(revalText), &notMod))
	require.Equal(t, true, notMod["not_modified"])
	require.Equal(t, firstETag, notMod["etag"])

	// Explicit output:{format:"text"} on an unknown client propagates format:"text"
	// (and NOT max_bytes:0) in next:.
	srv.NoteSessionClient("unknown_ac1", "some-editor", "1.0")
	unknownCtx := WithSessionID(t.Context(), "unknown_ac1")
	uRes := callFacadeThroughMiddleware(t, srv, unknownCtx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "widget.ts"},
		"output":    map[string]any{"format": "text", "max_bytes": 4000},
	})
	_, uHdr, _ := splitReadFileTextOutput(t, uRes)
	uNext := readHeaderField(uHdr, "next")
	require.Contains(t, uNext, `output:{format:"text"}`)
	require.NotContains(t, uNext, "max_bytes:0")

	// Empty file reports 0-0/0.
	emptyRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "empty.ts"},
	})
	_, emptyHdr, emptyBody := splitReadFileTextOutput(t, emptyRes)
	require.Equal(t, "0-0/0", readHeaderField(emptyHdr, "lines"))
	require.Equal(t, "0/0", readHeaderField(emptyHdr, "bytes"))
	require.Empty(t, emptyBody)
}

// TestReadFileTextMode_SingleOverBudgetLine exercises AC-2: a 15 KB single line
// flanked by normal lines stays bounded, avoids false max_chars=0 warnings,
// provides retrieve_full_line (max_bytes:0) and next: (L+1), and both work.
func TestReadFileTextMode_SingleOverBudgetLine(t *testing.T) {
	srv, dir := setupTestServer(t)

	hugeLine := "const giant = \"" + strings.Repeat("<tag>&αβγ_", 1250) + "\";"
	require.Greater(t, len(hugeLine), 14_000)
	fullText := strings.Join([]string{
		"// line 1",
		"// line 2",
		"// line 3",
		hugeLine,
		"// line 5",
		"// line 6",
		"// line 7",
		"// line 8",
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "huge.ts"), []byte(fullText), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "huge_first.ts"), []byte(hugeLine+"\n// line 2\n"), 0o644))

	srv.NoteSessionClient("ag_ac2", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_ac2")

	// Call 1 returns lines 1-3 cleanly with next: pointing to line 4.
	res1 := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "huge.ts"},
	})
	raw1, hdr1, body1 := splitReadFileTextOutput(t, res1)
	require.LessOrEqual(t, len(raw1), antigravityTextMaxBytes)
	require.Equal(t, "// line 1\n// line 2\n// line 3\n", body1)
	require.Contains(t, readHeaderField(hdr1, "next"), "offset:4")

	// Call 2 targets line 4 (15 KB > 9 KB budget): single-line overflow path.
	res2 := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "huge.ts"},
		"options":   map[string]any{"offset": 4},
	})
	raw2, hdr2, body2 := splitReadFileTextOutput(t, res2)
	require.LessOrEqual(t, len(raw2), antigravityTextMaxBytes)
	require.True(t, utf8.ValidString(body2), "truncated prefix must be valid UTF-8")
	require.Equal(t, "4-4/8 (line 4 truncated)", readHeaderField(hdr2, "lines"))
	require.Contains(t, readHeaderField(hdr2, "truncated_line"), "4 (")
	require.Contains(t, hdr2, "warning: [line_truncated]")
	require.NotContains(t, raw2, "max_chars=0", "single-line overflow must never emit false max_chars=0")

	retrieveLine := readHeaderField(hdr2, "retrieve_full_line")
	require.Contains(t, retrieveLine, "offset:4, limit:1")
	require.Contains(t, retrieveLine, "output:{max_bytes:0}")
	nextLine := readHeaderField(hdr2, "next")
	require.Contains(t, nextLine, "offset:5")
	require.NotContains(t, nextLine, "limit:")

	// Follow retrieve_full_line -> returns complete 15 KB line 4.
	fullRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "huge.ts"},
		"options":   map[string]any{"offset": 4, "limit": 1},
		"output":    map[string]any{"max_bytes": 0},
	})
	_, fullHdr, fullBody := splitReadFileTextOutput(t, fullRes)
	require.Equal(t, hugeLine+"\n", fullBody)
	require.Equal(t, "4-4/8 (windowed)", readHeaderField(fullHdr, "lines"))

	// Follow next: (offset:5) -> reads lines 5-8 cleanly to EOF.
	afterRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "huge.ts"},
		"options":   map[string]any{"offset": 5},
	})
	_, afterHdr, afterBody := splitReadFileTextOutput(t, afterRes)
	require.Equal(t, "// line 5\n// line 6\n// line 7\n// line 8\n", afterBody)
	require.Empty(t, readHeaderField(afterHdr, "next"))

	// First call on a file whose line 1 itself is 15 KB hits AC-2 immediately.
	firstRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "huge_first.ts"},
	})
	firstRaw, firstHdr, _ := splitReadFileTextOutput(t, firstRes)
	require.LessOrEqual(t, len(firstRaw), antigravityTextMaxBytes)
	require.Equal(t, "1-1/2 (line 1 truncated)", readHeaderField(firstHdr, "lines"))
	require.Contains(t, readHeaderField(firstHdr, "retrieve_full_line"), "offset:1, limit:1")
	require.Contains(t, readHeaderField(firstHdr, "next"), "offset:2")
}

// TestReadFileTextMode_ConcurrentEditAndRoutedViewProvenance exercises AC-6:
// concurrent disk edits, >9 KB stale file walk with freshness rider & _meta,
// git_ref view (normal + physical_evidence refusal), multi-window worktree
// view preserving selector on next:, and editor overlay read.
func TestReadFileTextMode_ConcurrentEditAndRoutedViewProvenance(t *testing.T) {
	t.Run("concurrent_edit_and_stale_walk", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		var initBuf strings.Builder
		for i := 1; i <= 180; i++ {
			fmt.Fprintf(&initBuf, "export const v1_%03d = %q; // initial payload padding %03d\n", i, strings.Repeat("a", 40), i)
		}
		target := filepath.Join(dir, "live.ts")
		require.NoError(t, os.WriteFile(target, []byte(initBuf.String()), 0o644))
		_, err := srv.indexer.Index(dir)
		require.NoError(t, err)

		srv.NoteSessionClient("ag_ac6_live", "antigravity-client", "1.0")
		ctx := WithSessionID(t.Context(), "ag_ac6_live")

		// Window 1 before disk edit.
		res1 := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
			"operation": "file",
			"target":    map[string]any{"file": "live.ts"},
		})
		_, hdr1, _ := splitReadFileTextOutput(t, res1)
		etag1 := readHeaderField(hdr1, "etag")
		require.Contains(t, readHeaderField(hdr1, "lines"), "/180")
		next1 := readHeaderField(hdr1, "next")
		m1 := reNextOffset.FindStringSubmatch(next1)
		require.Len(t, m1, 2)
		nextOffset, _ := strconv.Atoi(m1[1])

		// Modify file on disk (different content + more lines + bumped mtime so stale fires).
		var editedBuf strings.Builder
		for i := 1; i <= 210; i++ {
			fmt.Fprintf(&editedBuf, "export const v2_%03d = %q; // updated payload padding %03d\n", i, strings.Repeat("b", 40), i)
		}
		editedText := editedBuf.String()
		require.Greater(t, len(editedText), 12_000)
		require.NoError(t, os.WriteFile(target, []byte(editedText), 0o644))
		future := time.Now().Add(3 * time.Second)
		require.NoError(t, os.Chtimes(target, future, future))

		// Window 2 sees updated total_lines and updated content.
		res2 := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
			"operation": "file",
			"target":    map[string]any{"file": "live.ts"},
			"options":   map[string]any{"offset": nextOffset},
		})
		_, hdr2, body2 := splitReadFileTextOutput(t, res2)
		require.Contains(t, readHeaderField(hdr2, "lines"), "/210")
		require.Contains(t, body2, "v2_")

		// Stale if_none_match retry returns fresh content with a new ETag.
		reval := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
			"operation": "file",
			"target":    map[string]any{"file": "live.ts"},
			"options":   map[string]any{"if_none_match": etag1},
		})
		_, revalHdr, revalBody := splitReadFileTextOutput(t, reval)
		require.NotEqual(t, etag1, readHeaderField(revalHdr, "etag"))
		require.Contains(t, revalBody, "v2_001")

		// Walk the entire >12 KB stale file to EOF: every window <= 9,000 B, carries
		// visible freshness line + _meta.freshness, zero trimBudgetMarker, zero lost lines.
		var staleAssembled strings.Builder
		off := 0
		for step := 0; step < 10; step++ {
			args := map[string]any{
				"operation": "file",
				"target":    map[string]any{"file": "live.ts"},
			}
			if off > 0 {
				args["options"] = map[string]any{"offset": off}
			}
			wRes := callFacadeThroughMiddleware(t, srv, ctx, "read", args)
			wRaw, wHdr, wBody := splitReadFileTextOutput(t, wRes)
			require.LessOrEqual(t, len(wRaw), antigravityTextMaxBytes, "stale window %d exceeded budget", step+1)
			require.True(t, strings.HasPrefix(wRaw, "file: pending (1 files)\n"),
				"stale text read must lead with visible freshness line; got:\n%s", wRaw[:min(200, len(wRaw))])
			require.NotContains(t, wRaw, trimBudgetMarker, "stale read must reserve freshness bytes up front")
			require.NotNil(t, wRes.Meta)
			freshMeta, ok := wRes.Meta.AdditionalFields["freshness"].(map[string]any)
			require.True(t, ok, "stale text read must populate _meta.freshness")
			require.Equal(t, "exact", freshMeta["content_freshness"])
			require.NotContains(t, freshMeta, "stale")
			require.Equal(t, "pending", freshMeta["graph_freshness"])
			require.Equal(t, "file", freshMeta["freshness_scope"])
			require.Equal(t, false, freshMeta["complete"])

			staleAssembled.WriteString(wBody)
			nextCall := readHeaderField(wHdr, "next")
			if nextCall == "" {
				break
			}
			mm := reNextOffset.FindStringSubmatch(nextCall)
			require.Len(t, mm, 2)
			off, _ = strconv.Atoi(mm[1])
		}
		require.Equal(t, editedText, staleAssembled.String(), "stale walk must lose zero lines across boundaries")
	})

	t.Run("git_ref_view_and_physical_evidence_refusal", func(t *testing.T) {
		stack := newRefStack(t)
		stack.awaitRefViewReady(t, graphview.SelectorGitRef, "refs/heads/feature")
		stack.srv.NoteSessionClient(refTestSession, "antigravity-client", "1.0")

		ctx := WithSessionCWD(WithSessionID(t.Context(), refTestSession), stack.repo)
		refView := map[string]any{
			"kind":     "git_ref",
			"value":    "refs/heads/feature",
			"graph_id": stack.graphID,
		}
		res := callFacadeThroughMiddleware(t, stack.srv, ctx, "read", map[string]any{
			"operation": "file",
			"target":    map[string]any{"file": "repo/edit.go"},
			"view":      refView,
		})
		raw, hdr, body := splitReadFileTextOutput(t, res)
		require.LessOrEqual(t, len(raw), antigravityTextMaxBytes)
		require.True(t, strings.HasPrefix(raw, "view: "), "routed git_ref text read must start with visible view: line:\n%s", raw)
		require.Contains(t, hdr, "resolved_ref=refs/heads/feature")
		require.Contains(t, hdr, "served_from: view")
		require.Contains(t, hdr, "view_uri: ")
		require.Contains(t, body, "func ")
		require.NotNil(t, res.Meta)
		freshMeta, ok := res.Meta.AdditionalFields["freshness"].(map[string]any)
		require.True(t, ok, "routed git_ref text read must populate _meta.freshness")
		require.Equal(t, "refs/heads/feature", freshMeta["resolved_ref"])

		// physical_evidence:true on git_ref must still refuse cleanly.
		refused := callFacadeThroughMiddleware(t, stack.srv, ctx, "read", map[string]any{
			"operation": "file",
			"target":    map[string]any{"file": "repo/edit.go"},
			"options":   map[string]any{"physical_evidence": true},
			"view":      refView,
		})
		require.True(t, refused.IsError, "physical_evidence:true on git_ref must be refused")
		require.Contains(t, toolResultText(refused), "physical_evidence")
	})

	t.Run("multi_window_worktree_view_preserves_selector", func(t *testing.T) {
		stack := newViewStack(t)
		routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RouteActive)

		var wtBuf strings.Builder
		for i := 1; i <= 190; i++ {
			fmt.Fprintf(&wtBuf, "// worktree-only line %03d: %s\n", i, strings.Repeat("w", 50))
		}
		wtText := wtBuf.String()
		require.Greater(t, len(wtText), 13_000)
		require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "multi.go"), []byte(wtText), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(stack.repoRoot, "multi.go"), []byte("// primary copy must not be served\n"), 0o644))

		stack.srv.NoteSessionClient(viewTestSession, "antigravity-client", "1.0")
		// Intentionally set CWD to primary repoRoot so reading the worktree depends on explicit view selector.
		ctx := WithSessionCWD(WithSessionID(t.Context(), viewTestSession), stack.repoRoot)
		wtView := map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree}

		var assembled strings.Builder
		off := 0
		windows := 0
		for {
			windows++
			require.LessOrEqual(t, windows, 8)
			args := map[string]any{
				"operation": "file",
				"target":    map[string]any{"file": "repo/multi.go"},
				"view":      wtView,
			}
			if off > 0 {
				args["options"] = map[string]any{"offset": off}
			}
			res := callFacadeThroughMiddleware(t, stack.srv, ctx, "read", args)
			raw, hdr, body := splitReadFileTextOutput(t, res)
			require.LessOrEqual(t, len(raw), antigravityTextMaxBytes, "worktree window %d exceeded budget", windows)
			require.True(t, strings.HasPrefix(raw, "view: "), "worktree read must carry visible view: provenance:\n%s", raw[:min(200, len(raw))])
			require.NotContains(t, raw, trimBudgetMarker)
			require.NotNil(t, res.Meta)
			_, hasFresh := res.Meta.AdditionalFields["freshness"].(map[string]any)
			require.True(t, hasFresh, "worktree read must populate _meta.freshness")
			require.NotContains(t, body, "primary copy", "must read worktree copy, not primary")

			assembled.WriteString(body)
			nextCall := readHeaderField(hdr, "next")
			if nextCall == "" {
				break
			}
			require.Contains(t, nextCall, fmt.Sprintf(`view:{kind:"worktree", checkout_id:%q}`, viewTestWorktree),
				"next: must preserve explicit worktree view selector")
			mm := reNextOffset.FindStringSubmatch(nextCall)
			require.Len(t, mm, 2)
			off, _ = strconv.Atoi(mm[1])
		}
		require.GreaterOrEqual(t, windows, 2, "worktree file >13 KB must span multiple windows")
		require.Equal(t, wtText, assembled.String(), "worktree walk must reproduce exact worktree file bytes")
	})

	t.Run("overlay_read_provenance", func(t *testing.T) {
		srv, _, targetFile, _ := setupOverlayServer(t)
		data, err := os.ReadFile(targetFile)
		require.NoError(t, err)
		h := sha1.New()
		fmt.Fprintf(h, "blob %d\x00", len(data))
		_, _ = h.Write(data)
		baseSHA := hex.EncodeToString(h.Sum(nil))

		sessID := "ag_overlay_ac6"
		srv.NoteSessionClient(sessID, "antigravity-client", "1.0")
		require.NoError(t, srv.OverlayManager().RegisterWithID(sessID, ""))
		overlayBody := "package main\n\nfunc OverlayTextView() {}\n"
		require.NoError(t, srv.OverlayManager().Push(sessID, daemon.OverlayFile{
			Path:    targetFile,
			Content: overlayBody,
			BaseSHA: baseSHA,
		}, nil))

		ctx := WithSessionID(t.Context(), sessID)
		res := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
			"operation": "file",
			"target":    map[string]any{"file": filepath.Base(targetFile)},
		})
		_, hdr, body := splitReadFileTextOutput(t, res)
		require.Equal(t, "overlay", readHeaderField(hdr, "served_from"))
		require.Contains(t, hdr, "warning: [overlay]")
		require.Equal(t, overlayBody, body)
	})
}

// TestReadFileTextMode_SecurityAndRedaction exercises AC-5: out-of-repo refusal,
// .env physical_evidence refusal with zero leaked bytes/SHA, default redaction
// notice, allow_secrets:true opt-in, and continued normal reads in the session.
func TestReadFileTextMode_SecurityAndRedaction(t *testing.T) {
	srv, dir := setupTestServer(t)
	outside := filepath.Join(filepath.Dir(dir), "outside_secret_ac5.txt")
	require.NoError(t, os.WriteFile(outside, []byte("OUTSIDE_SECRET_TOKEN=must-not-leak\n"), 0o644))
	t.Cleanup(func() { _ = os.Remove(outside) })

	const secretVal = "sk-live-super-secret-value-9876543210"
	envBody := "APP_NAME=demo\nAPI_KEY=" + secretVal + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(envBody), 0o644))

	srv.NoteSessionClient("ag_ac5", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_ac5")

	// 1. Out-of-repo traversal refused.
	outRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "../outside_secret_ac5.txt"},
	})
	require.True(t, outRes.IsError, "out-of-repo path must be refused")
	require.NotContains(t, toolResultText(outRes), "must-not-leak")

	// 2. .env with physical_evidence:true refused with zero leaked secret bytes or SHA.
	evRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": ".env"},
		"options":   map[string]any{"physical_evidence": true},
	})
	require.True(t, evRes.IsError, "physical_evidence on redacted .env must be refused")
	evText := toolResultText(evRes)
	require.Contains(t, evText, "allow_secrets=true")
	require.NotContains(t, evText, secretVal)
	require.NotContains(t, evText, "content_sha256")

	// 3. .env without allow_secrets shows keys, redacts secret value, emits warning.
	redRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": ".env"},
	})
	_, redHdr, redBody := splitReadFileTextOutput(t, redRes)
	require.Contains(t, redHdr, "warning: [secrets_withheld]")
	require.Contains(t, redBody, "API_KEY=")
	require.NotContains(t, redBody, secretVal)

	// 4. .env with allow_secrets:true returns secret verbatim.
	allowRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": ".env"},
		"options":   map[string]any{"allow_secrets": true},
	})
	_, _, allowBody := splitReadFileTextOutput(t, allowRes)
	require.Contains(t, allowBody, secretVal)

	// 5. Subsequent normal read in same session succeeds cleanly.
	okRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "main.go"},
	})
	_, _, okBody := splitReadFileTextOutput(t, okRes)
	require.Contains(t, okBody, "func main()")
}

// TestReadFileTextMode_WarmupDoesNotCorruptOrWipePayload verifies Fix 2:
// during daemon warmup, text-mode routed and unrouted stale read_file calls
// stay multiline, carry visible warming:/view:/file: headers and _meta.warming,
// never emit `"view: ...\n{\"results\":"` hybrids or trimBudgetMarker, and stay
// strictly <= 9,000 bytes.
func TestReadFileTextMode_WarmupDoesNotCorruptOrWipePayload(t *testing.T) {
	t.Run("routed_small_and_large_during_warmup", func(t *testing.T) {
		stack := newViewStack(t)
		routeViewCheckout(t, stack.store, stack.graphID, stack.commit, stack.dirty, store_sqlite.RouteActive)
		stack.srv.readinessBroadcaster = newReadinessBroadcaster(&fakeSpecificSender{}, zap.NewNop())
		stack.srv.readinessBroadcaster.publish(map[string]any{"phase": "parallel_parse", "ready": false})

		require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "small.go"),
			[]byte("package wt\n\nfunc SmallWarmup() string { return \"<ok>\" }\n"), 0o644))
		var large strings.Builder
		large.WriteString("package wt\n\n")
		for i := 1; i <= 180; i++ {
			fmt.Fprintf(&large, "// warmup large line %03d: %s\n", i, strings.Repeat("w", 50))
		}
		require.Greater(t, large.Len(), 11_000)
		require.NoError(t, os.WriteFile(filepath.Join(stack.worktreeRoot, "large.go"), []byte(large.String()), 0o644))

		stack.srv.NoteSessionClient(viewTestSession, "antigravity-client", "1.0")
		ctx := WithSessionCWD(WithSessionID(t.Context(), viewTestSession), stack.repoRoot)
		wtView := map[string]any{"kind": "worktree", "checkout_id": viewTestWorktree}

		for _, file := range []string{"repo/small.go", "repo/large.go"} {
			res := callFacadeThroughMiddleware(t, stack.srv, ctx, "read", map[string]any{
				"operation": "file",
				"target":    map[string]any{"file": file},
				"view":      wtView,
			})
			raw, hdr, body := splitReadFileTextOutput(t, res)
			require.LessOrEqual(t, len(raw), antigravityTextMaxBytes, "%s exceeded budget during warmup", file)
			require.True(t, strings.HasPrefix(raw, "view: "), "%s missing leading view: line:\n%s", file, raw[:min(250, len(raw))])
			require.Contains(t, hdr, "warming: phase=parallel_parse")
			require.NotContains(t, raw, `{"results":`, "%s must not JSON-wrap text read during warmup", file)
			require.NotContains(t, raw, trimBudgetMarker, "%s must not inject trimBudgetMarker", file)
			require.Contains(t, body, "package wt\n", "%s body must preserve literal multiline source", file)
			require.NotNil(t, res.Meta)
			_, hasWarming := res.Meta.AdditionalFields["warming"]
			require.True(t, hasWarming, "%s must populate _meta.warming", file)
		}
	})

	t.Run("unrouted_stale_legacy_read_file_during_warmup", func(t *testing.T) {
		srv, dir := setupTestServer(t)
		var initBuf strings.Builder
		for i := 1; i <= 180; i++ {
			fmt.Fprintf(&initBuf, "// stale warmup line %03d: %s\n", i, strings.Repeat("x", 50))
		}
		target := filepath.Join(dir, "stale_warm.go")
		require.NoError(t, os.WriteFile(target, []byte(initBuf.String()), 0o644))
		_, err := srv.indexer.Index(dir)
		require.NoError(t, err)
		// Modify on disk and advance mtime so freshnessRiderFor marks file stale.
		edited := strings.ReplaceAll(initBuf.String(), "xxx", "yyy")
		require.NoError(t, os.WriteFile(target, []byte(edited), 0o644))
		future := time.Now().Add(3 * time.Second)
		require.NoError(t, os.Chtimes(target, future, future))

		srv.readinessBroadcaster = newReadinessBroadcaster(&fakeSpecificSender{}, zap.NewNop())
		srv.readinessBroadcaster.publish(map[string]any{"phase": "parallel_parse", "ready": false})

		srv.NoteSessionClient("ag_warm_legacy", "antigravity-client", "1.0")
		srv.NoteSessionToolPolicy("ag_warm_legacy", "full", "")
		ctx := WithSessionID(t.Context(), "ag_warm_legacy")
		handler := srv.wrapToolHandler(srv.handleReadFile)
		res, callErr := handler(ctx, makeReq("read_file", map[string]any{"path": "stale_warm.go"}))
		require.NoError(t, callErr)

		raw, hdr, body := splitReadFileTextOutput(t, res)
		require.LessOrEqual(t, len(raw), antigravityTextMaxBytes)
		require.Contains(t, hdr, "file: pending (1 files)")
		require.Contains(t, hdr, "warming: phase=parallel_parse")
		require.NotContains(t, raw, `{"results":`)
		require.NotContains(t, raw, trimBudgetMarker)
		require.Contains(t, body, "// stale warmup line 001:")
		require.NotNil(t, res.Meta)
		_, hasWarming := res.Meta.AdditionalFields["warming"]
		require.True(t, hasWarming)
		_, hasFresh := res.Meta.AdditionalFields["freshness"]
		require.True(t, hasFresh)
	})
}

// TestReadFileTextMode_LateFreshnessTrimPreservesCoordinatesAndExtraContent
// verifies Fix 4: late overflow trimming in fitToolFreshnessBudgetForServer
// drops complete trailing source lines, updates lines:/bytes:/next: exactly,
// never injects trimBudgetMarker, loses zero lines across continuation, and
// preserves Content[1:] riders intact.
func TestReadFileTextMode_LateFreshnessTrimPreservesCoordinatesAndExtraContent(t *testing.T) {
	srv, dir := setupTestServer(t)
	var src strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&src, "const row_%02d = %q; // line %02d\r\n", i, strings.Repeat("k", 30), i)
	}
	fullSource := src.String()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "trim_target.ts"), []byte(fullSource), 0o644))

	srv.NoteSessionClient("ag_late_trim", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_late_trim")

	const capBytes = 1200
	res := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "trim_target.ts"},
		"output":    map[string]any{"max_bytes": capBytes},
	})
	origRaw, origHdr, _ := splitReadFileTextOutput(t, res)
	require.LessOrEqual(t, len(origRaw), capBytes)
	require.NotEmpty(t, readHeaderField(origHdr, "etag"), "initial read_file response must carry an etag before late trimming")

	// Simulate a late freshness line pushing Content[0] ~24 bytes over budget
	// alongside a Content[1] warning rider block.
	const lateFreshLine = "file: pending (1 files)\n"
	const extraRider = "(ignored options: bogus_flag)"
	overflowed := &mcplib.CallToolResult{
		Content: []mcplib.Content{
			mcplib.NewTextContent(lateFreshLine + origRaw),
			mcplib.NewTextContent(extraRider),
		},
		Meta: res.Meta,
	}
	// Make sure it actually overflows capBytes so trimming executes.
	fitCap := len(lateFreshLine) + len(origRaw) - 20
	fitReq := makeReq("read_file", map[string]any{"path": "trim_target.ts", "max_bytes": float64(fitCap)})

	trimmed := srv.fitToolFreshnessBudgetForServer(ctx, fitReq, overflowed)
	require.False(t, trimmed.IsError)
	require.Nil(t, trimmed.StructuredContent)
	require.Len(t, trimmed.Content, 2, "Content[1:] rider must survive late freshness trim")
	c1, ok := mcplib.AsTextContent(trimmed.Content[1])
	require.True(t, ok)
	require.Equal(t, extraRider, c1.Text)

	trimmedRaw, ok := singleTextContent(trimmed)
	require.True(t, ok)
	require.LessOrEqual(t, len(trimmedRaw), fitCap, "trimmed Content[0] must fit <= budget")
	require.True(t, strings.HasPrefix(trimmedRaw, lateFreshLine))
	require.NotContains(t, trimmedRaw, trimBudgetMarker, "coordinate-preserving trim must not inject trimBudgetMarker")

	hdr, body1, hasSep := strings.Cut(trimmedRaw, "\n---\n")
	require.True(t, hasSep)
	require.Empty(t, readHeaderField(hdr, "etag"), "stale etag: must be dropped after late trimming so if_none_match cannot return false not_modified: true")
	require.NotContains(t, hdr, "etag: ")
	linesField := readHeaderField(hdr, "lines")
	start, end, total, parsed := parseReadFileLinesHeader(linesField)
	require.True(t, parsed, "lines header malformed: %q", linesField)
	require.Equal(t, 1, start)
	require.Equal(t, 40, total)
	require.Equal(t, end, strings.Count(body1, "\n"), "lines endLine must match exact returned line count")

	nextCall := readHeaderField(hdr, "next")
	require.Contains(t, nextCall, fmt.Sprintf("offset:%d", end+1))
	require.Contains(t, nextCall, `read(operation:"file"`)

	// Follow the rewritten next: offset with max_bytes:0 and verify zero lost lines.
	restRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "trim_target.ts"},
		"options":   map[string]any{"offset": end + 1},
		"output":    map[string]any{"max_bytes": 0},
	})
	_, _, body2 := splitReadFileTextOutput(t, restRes)
	require.Equal(t, fullSource, body1+body2, "rewritten next: offset must reproduce exact bytes with zero lost lines")
}

// TestReadFileTextMode_MaxCharsTrailingNewlineAndWindowSync verifies Fix 5:
// transformed reads preserve trailing newlines accurately and keep winEnd in
// sync when max_chars truncates an explicit offset/limit window.
func TestReadFileTextMode_MaxCharsTrailingNewlineAndWindowSync(t *testing.T) {
	srv, dir := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "three.txt"), []byte("line1\nline2\nline3\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blanks.txt"), []byte("\n\n\n"), 0o644))

	srv.NoteSessionClient("ag_fix5", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_fix5")

	// 1. "line1\nline2\nline3\n" with max_chars: 6 -> exact "line1\n" (6 bytes).
	res1 := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "three.txt"},
		"options":   map[string]any{"max_chars": 6},
	})
	_, hdr1, body1 := splitReadFileTextOutput(t, res1)
	require.Equal(t, "line1\n", body1)
	require.Equal(t, "6/18", readHeaderField(hdr1, "bytes"))
	require.Equal(t, "1-1/3 (partial)", readHeaderField(hdr1, "lines"))

	// 2. "\n\n\n" with max_chars: 1 -> exact "\n" (1 byte).
	res2 := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "blanks.txt"},
		"options":   map[string]any{"max_chars": 1},
	})
	_, hdr2, body2 := splitReadFileTextOutput(t, res2)
	require.Equal(t, "\n", body2)
	require.Equal(t, "1/3", readHeaderField(hdr2, "bytes"))
	require.Equal(t, "1-1/3 (partial)", readHeaderField(hdr2, "lines"))

	// 3. offset:1, limit:3, max_chars:6 -> accurate lines: 1-1/3 and synced winEnd.
	res3 := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "three.txt"},
		"options":   map[string]any{"offset": 1, "limit": 3, "max_chars": 6},
	})
	_, hdr3, body3 := splitReadFileTextOutput(t, res3)
	require.Equal(t, "line1\n", body3)
	require.Equal(t, "6/18", readHeaderField(hdr3, "bytes"))
	require.Equal(t, "1-1/3 (partial)", readHeaderField(hdr3, "lines"))

	// Direct unit check on fitReadFileTextWindow winEnd sync.
	fitted := fitReadFileTextWindow(readFileTextFitInput{
		relPath:           "three.txt",
		content:           []byte("line1\n"),
		originalBytes:     18,
		windowed:          true,
		winStart:          1,
		winEnd:            3,
		winTotal:          3,
		maxCharsTruncated: true,
		budget:            antigravityTextMaxBytes,
		displayBudget:     antigravityTextMaxBytes,
	})
	require.Equal(t, 1, fitted.winEnd, "fitReadFileTextWindow must sync out.winEnd on windowed + max_chars")
	require.Equal(t, "line1\n", string(fitted.content))

	// Fix Round 2 Item 7: windowed + compress_bodies/max_lines preserves winEnd
	// when the compressed representation fits in budget.
	var compressedBuf strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&compressedBuf, "func Compressed%02d() { /* ... */ }\n", i)
	}
	for _, tc := range []struct {
		name     string
		elided   bool
		salience bool
	}{
		{name: "bodies_elided", elided: true},
		{name: "salience_truncated", salience: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compFit := fitReadFileTextWindow(readFileTextFitInput{
				relPath:           "compressed.go",
				content:           []byte(compressedBuf.String()),
				originalBytes:     8000,
				windowed:          true,
				winStart:          1,
				winEnd:            100,
				winTotal:          200,
				bodiesElided:      tc.elided,
				salienceTruncated: tc.salience,
				budget:            antigravityTextMaxBytes,
				displayBudget:     antigravityTextMaxBytes,
			})
			require.Equal(t, 100, compFit.header.endLine, "compressed windowed read must preserve winEnd in header")
			require.Equal(t, 100, compFit.winEnd, "compressed windowed read must preserve out.winEnd")
			require.Contains(t, formatReadFileTextHeader(compFit.header), "lines: 1-100/200 (windowed, compressed; 30 rendered lines)")
		})
	}
}

// TestReadFileTextMode_LiteralLocalizationContractInSourceNotCorrupted verifies
// Fix Round 2 Item 4: a plain source file literally ending with
// `\n\n{"completion":{},"terminal":true}` (with Meta == nil and
// StructuredContent == nil) is NOT misclassified as carrying a localization
// completion envelope during late freshness/warming trimming.
func TestReadFileTextMode_LiteralLocalizationContractInSourceNotCorrupted(t *testing.T) {
	srv, dir := setupTestServer(t)
	var src strings.Builder
	for i := 1; i <= 120; i++ {
		fmt.Fprintf(&src, "row_%03d := %q\n", i, strings.Repeat("x", 45))
	}
	src.WriteString("\n{\"completion\":{},\"terminal\":true}")
	fullSource := src.String()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "literal_contract.txt"), []byte(fullSource), 0o644))

	srv.NoteSessionClient("ag_lit_contract", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_lit_contract")

	origRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "literal_contract.txt"},
		"output":    map[string]any{"max_bytes": 0},
	})
	origRaw, origHdr, origBody := splitReadFileTextOutput(t, origRes)
	require.Equal(t, fullSource, origBody)
	require.NotEmpty(t, readHeaderField(origHdr, "etag"))

	// Feed a plain text result (Meta == nil, StructuredContent == nil) with a
	// warming: header overflow into fitToolFreshnessBudgetForServer.
	const warmLine = "warming: phase=parallel_parse percent=15% (partial)\n"
	plainRes := &mcplib.CallToolResult{
		Content: []mcplib.Content{mcplib.NewTextContent(warmLine + origRaw)},
	}
	const fitCap = 2200
	fitReq := makeReq("read_file", map[string]any{"path": "literal_contract.txt", "max_bytes": float64(fitCap)})
	trimmed := srv.fitToolFreshnessBudgetForServer(ctx, fitReq, plainRes)
	require.False(t, trimmed.IsError)
	require.Nil(t, trimmed.StructuredContent)

	trimmedRaw, ok := singleTextContent(trimmed)
	require.True(t, ok)
	require.LessOrEqual(t, len(trimmedRaw), fitCap)
	require.True(t, strings.HasPrefix(trimmedRaw, warmLine))
	require.NotContains(t, trimmedRaw, trimBudgetMarker)

	hdr, body1, hasSep := strings.Cut(trimmedRaw, "\n---\n")
	require.True(t, hasSep)
	require.Empty(t, readHeaderField(hdr, "etag"), "late trim must omit stale etag:")
	require.NotContains(t, body1, `{"completion":{},"terminal":true}`, "literal trailing JSON from line 122 must not be spliced onto truncated early window")

	start, end, total, parsed := parseReadFileLinesHeader(readHeaderField(hdr, "lines"))
	require.True(t, parsed)
	require.Equal(t, 1, start)
	require.Equal(t, 122, total)
	require.Greater(t, end, 1)
	require.Less(t, end, 120)
	require.Equal(t, end, strings.Count(body1, "\n"))

	// Every line 1..end must be contiguous with zero skipped lines.
	bodyLines := strings.Split(strings.TrimSuffix(body1, "\n"), "\n")
	require.Len(t, bodyLines, end)
	for i, line := range bodyLines {
		require.True(t, strings.HasPrefix(line, fmt.Sprintf("row_%03d := ", i+1)), "unexpected line %d: %q", i+1, line)
	}

	nextCall := readHeaderField(hdr, "next")
	require.Contains(t, nextCall, fmt.Sprintf("offset:%d", end+1))

	// Following next: offset reproduces the exact file bytes with zero gaps.
	restRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "literal_contract.txt"},
		"options":   map[string]any{"offset": end + 1},
		"output":    map[string]any{"max_bytes": 0},
	})
	_, _, body2 := splitReadFileTextOutput(t, restRes)
	require.Equal(t, fullSource, body1+body2)
}

// TestReadFileTextMode_AnswerReadyReplayPreservedDuringWarmup verifies Fix
// Round 2 Item 5: when an answer_ready localization state intercepts
// read(operation:"file", ..., output:{max_bytes:500}) during daemon warmup,
// overlay.go must NOT misclassify the LOCALIZATION: replay as a rendered text
// read or truncate it with trimBudgetMarker.
func TestReadFileTextMode_AnswerReadyReplayPreservedDuringWarmup(t *testing.T) {
	srv, _ := setupTestServer(t)
	srv.readinessBroadcaster = newReadinessBroadcaster(&fakeSpecificSender{}, zap.NewNop())
	srv.readinessBroadcaster.publish(map[string]any{"phase": "parallel_parse", "ready": false})

	const sessID = "ag_warm_answer_ready"
	srv.NoteSessionClient(sessID, "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), sessID)

	finalResp := "LOCALIZATION: primary implementation at main.go:1\n" +
		strings.Repeat("- corroborated evidence row for handler dispatch path\n", 30) +
		"\n" + localizationAnswerReadyDirective
	require.Greater(t, len(finalResp), 1500)

	comp := newLocalizationCompletion(true, "")
	comp.digest = &localizationEvidenceDigest{finalResponse: finalResp}
	srv.localizationFor(ctx).armForTask(comp, "locate handler dispatch in main.go")

	res := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "main.go"},
		"output":    map[string]any{"max_bytes": 500},
	})
	require.False(t, res.IsError, toolResultText(res))
	raw, ok := singleTextContent(res)
	require.True(t, ok)
	require.NotContains(t, raw, trimBudgetMarker, "answer_ready replay must not be cut by trimBudgetMarker during warmup")
	require.False(t, strings.HasPrefix(raw, "warming: "), "LOCALIZATION replay must not be treated as a rendered text read")

	// Extract replay text directly or from the standard warmup JSON wrapper.
	visible := raw
	var wrapped map[string]any
	if json.Unmarshal([]byte(raw), &wrapped) == nil {
		if s, ok := wrapped["results"].(string); ok {
			visible = s
		}
	}
	require.Contains(t, visible, "LOCALIZATION: primary implementation at main.go:1")
	require.Contains(t, visible, localizationAnswerReadyDirective)
}

// TestReadFileTextMode_CollapseZeroRowsOnTightLocalizationBudget verifies Fix
// Round 3 Item 1b: when a rendered read_file text response with a localization
// contract overflows a tight budget and collapses to 0 lines, lines: is
// rewritten to 0-0/<total> (partial), bytes: to 0/<orig>, stale etag:/next:/
// budget_windowed headers are dropped, physical_evidence flips
// same_buffer_as_content=false, warning: [budget_truncated] is emitted, the
// trailing localization contract survives, and repeated collapse is idempotent.
func TestReadFileTextMode_CollapseZeroRowsOnTightLocalizationBudget(t *testing.T) {
	srv, _ := setupTestServer(t)
	srv.NoteSessionClient("ag_collapse_read", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_collapse_read")

	rendered := strings.Join([]string{
		"path: sample.go",
		"lines: 1-20/40 (partial)",
		"bytes: 900/1800",
		"etag: abcdef0123456789",
		"physical_evidence: file_sha256=deadbeef read_at=2026-01-01T00:00:00Z same_buffer_as_content=true",
		"warning: [budget_windowed] response bounded to 9000-byte display budget (lines 1-20 of 40); follow next call or pass max_bytes:0",
		`next: read(operation:"file", target:{file:"sample.go"}, options:{offset:21})`,
		"---",
		strings.Repeat("func SampleLine() {}\n", 20),
	}, "\n")

	baseRes := decorateLocalizationReadResult(mcplib.NewToolResultText(rendered), newLocalizationRecoveryCompletion())
	baseText, ok := singleTextContent(baseRes)
	require.True(t, ok)
	riderRes := replaceFirstTextContent(baseRes, "file: pending (1 files)\n"+baseText)

	req := makeReq("read_file", map[string]any{"path": "sample.go", "max_bytes": float64(500)})
	fitted := srv.fitToolFreshnessBudgetForServer(ctx, req, riderRes)
	require.False(t, fitted.IsError)
	outText, ok := singleTextContent(fitted)
	require.True(t, ok)
	require.NotContains(t, outText, trimBudgetMarker)
	require.True(t, strings.HasPrefix(outText, "file: pending (1 files)\n"))

	core, trailing := splitTrailingLocalizationContract(outText)
	require.NotEmpty(t, trailing, "trailing localization contract must survive tight read.file collapse")
	var contract map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(trailing)), &contract))
	require.Contains(t, contract, "completion")
	require.Contains(t, contract, "terminal")

	hdr, body, hasSep := strings.Cut(core, "\n---\n")
	require.True(t, hasSep)
	require.Empty(t, body, "collapsed read.file body must be empty")
	require.Equal(t, "0-0/40 (partial)", readHeaderField(hdr, "lines"))
	require.Equal(t, "0/1800", readHeaderField(hdr, "bytes"))
	require.Empty(t, readHeaderField(hdr, "etag"), "stale etag: must be dropped on 0-row collapse")
	require.Empty(t, readHeaderField(hdr, "next"), "stale next: must be dropped on 0-row collapse so callers never skip lines 1..20")
	require.NotContains(t, hdr, "warning: [budget_windowed]")
	require.Contains(t, hdr, "same_buffer_as_content=false")
	require.Contains(t, hdr, "warning: [budget_truncated]")

	structured, ok := fitted.StructuredContent.(map[string]any)
	require.True(t, ok)
	require.Contains(t, structured, "completion")
	require.Contains(t, structured, "terminal")

	// Idempotence: second collapse pass returns identical text and does not duplicate warning.
	require.Equal(t, core, collapseRenderedTextToZeroRows(core))
	require.Equal(t, 1, strings.Count(core, "warning: [budget_truncated]"))

	// Genuine empty file (0-0/0) stays untouched (keeps valid etag, no fake budget_truncated).
	emptyFile := "path: empty.go\nlines: 0-0/0\nbytes: 0/0\netag: deadbeef00000000\n---\n"
	require.Equal(t, emptyFile, collapseRenderedTextToZeroRows(emptyFile))
}

// TestFreshnessFit_CompactNonReadLocalizationPreservesBody verifies Fix Round 3
// Item 2: non-read_file/non-search_text compact:true tools carrying a
// localization contract preserve and trim their compact body cleanly under
// fitToolFreshnessBudgetForServer instead of wiping the body to empty.
func TestFreshnessFit_CompactNonReadLocalizationPreservesBody(t *testing.T) {
	srv, _ := setupTestServer(t)
	srv.NoteSessionClient("ag_compact_loc", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_compact_loc")

	var body strings.Builder
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&body, "func Sym%02d(arg string) error // pkg/sym_%02d.go:%d\n", i, i, i*10)
	}
	require.Greater(t, body.Len(), 1100)

	decorated := decorateLocalizationReadResult(mcplib.NewToolResultText(body.String()), newLocalizationRecoveryCompletion())
	decText, ok := singleTextContent(decorated)
	require.True(t, ok)
	const rider = "relations: pending (1 files)\n"
	overflowed := replaceFirstTextContent(decorated, rider+decText)

	req := makeReq("search_symbols", map[string]any{
		"query":     "Sym",
		"compact":   true,
		"max_bytes": float64(1500),
	})
	fitted := srv.fitToolFreshnessBudgetForServer(ctx, req, overflowed)
	require.False(t, fitted.IsError)
	outText, ok := singleTextContent(fitted)
	require.True(t, ok)
	require.True(t, strings.HasPrefix(outText, rider))

	core, trailing := splitTrailingLocalizationContract(outText)
	require.NotEmpty(t, trailing, "localization contract must survive compact non-read trim")
	var contract map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(trailing)), &contract))
	require.Contains(t, contract, "completion")
	require.Contains(t, contract, "terminal")

	// Compact body must remain non-empty (trimmed to fit alongside contract, never wiped).
	require.Contains(t, core, "func Sym01(arg string) error")
	require.LessOrEqual(t, len(outText), 1500)

	structured, ok := fitted.StructuredContent.(map[string]any)
	require.True(t, ok)
	require.Contains(t, structured, "completion")
	require.Contains(t, structured, "terminal")
}

// TestReadFileTextMode_RetrieveFullPreservesReadOptions verifies PR review
// point 3: when a compressed/transformed read hits the byte budget, the
// emitted retrieve_full: hint preserves compress_bodies, keep, max_lines,
// fidelity_globs, offset, and limit instead of returning the uncompressed file.
func TestReadFileTextMode_RetrieveFullPreservesReadOptions(t *testing.T) {
	srv, dir := setupTestServer(t)
	var src strings.Builder
	src.WriteString("package comp\n\n")
	src.WriteString("func KeepMe(v int) int {\n")
	for i := 1; i <= 15; i++ {
		fmt.Fprintf(&src, "\tv += %d // keep line %02d\n", i, i)
	}
	src.WriteString("\treturn v\n}\n\n")
	for fn := 1; fn <= 35; fn++ {
		fmt.Fprintf(&src, "func Helper%02d(x int) int {\n", fn)
		for l := 1; l <= 6; l++ {
			fmt.Fprintf(&src, "\tx += %d // body_%02d_%02d %s\n", l, fn, l, strings.Repeat("b", 40))
		}
		src.WriteString("\treturn x\n}\n\n")
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "comp.go"), []byte(src.String()), 0o644))
	_, err := srv.indexer.Index(dir)
	require.NoError(t, err)

	srv.NoteSessionClient("ag_comp_retrieve_full", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_comp_retrieve_full")

	res := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "comp.go"},
		"options": map[string]any{
			"compress_bodies": true,
			"keep":            "KeepMe",
			"max_lines":       120,
			"fidelity_globs":  "*.go:compress",
		},
		"output": map[string]any{"max_bytes": 900},
	})
	raw, hdr, _ := splitReadFileTextOutput(t, res)
	require.LessOrEqual(t, len(raw), 900)
	retrieveFull := readHeaderField(hdr, "retrieve_full")
	require.NotEmpty(t, retrieveFull)
	require.Contains(t, retrieveFull, `compress_bodies:true`)
	require.Contains(t, retrieveFull, `keep:"KeepMe"`)
	require.Contains(t, retrieveFull, `max_lines:120`)
	require.Contains(t, retrieveFull, `fidelity_globs:"*.go:compress"`)
	require.Contains(t, retrieveFull, `output:{max_bytes:0}`)

	// Smaller item 2: non-windowed compressed header reports original source
	// line span alongside rendered compressed line counts (never raw 1-N/N).
	linesHdr := readHeaderField(hdr, "lines")
	require.Contains(t, linesHdr, "(compressed, partial;")
	require.Contains(t, linesHdr, "rendered lines)")

	// Full compressed read with max_bytes:0 also reports original source span.
	fullComp := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "comp.go"},
		"options": map[string]any{
			"compress_bodies": true,
			"keep":            "KeepMe",
		},
		"output": map[string]any{"max_bytes": 0},
	})
	_, fullHdr, fullBody := splitReadFileTextOutput(t, fullComp)
	fullLinesHdr := readHeaderField(fullHdr, "lines")
	origLines := strings.Count(src.String(), "\n")
	require.True(t, strings.HasPrefix(fullLinesHdr, fmt.Sprintf("1-%d/%d (compressed; ", origLines, origLines)),
		"compressed non-windowed header must state source span 1-%d/%d, got: %s", origLines, origLines, fullLinesHdr)
	require.Contains(t, fullLinesHdr, "rendered lines)")
	require.Contains(t, fullBody, "keep line 01")
	require.Contains(t, fullBody, "elided")
}

// TestReadFileTextMode_BoundedRangeNextCarriesRemainingLimit verifies PR review
// point 4: when the caller requests an explicit bounded window (offset:100,
// limit:50 -> lines 100..149) that exceeds the display budget, next: carries
// the remaining limit so walking next: stops at line 149 instead of running to EOF.
func TestReadFileTextMode_BoundedRangeNextCarriesRemainingLimit(t *testing.T) {
	srv, dir := setupTestServer(t)
	var b strings.Builder
	for i := 1; i <= 250; i++ {
		fmt.Fprintf(&b, "line_%03d: %s\n", i, strings.Repeat("x", 50))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bounded.txt"), []byte(b.String()), 0o644))

	srv.NoteSessionClient("ag_bounded_next", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_bounded_next")

	reLimit := regexp.MustCompile(`limit:(\d+)`)
	offset, limit := 100, 50
	var collected strings.Builder
	var lastEnd int
	pages := 0
	for {
		pages++
		require.LessOrEqual(t, pages, 10)
		res := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
			"operation": "file",
			"target":    map[string]any{"file": "bounded.txt"},
			"options":   map[string]any{"offset": offset, "limit": limit},
			"output":    map[string]any{"max_bytes": 1200},
		})
		raw, hdr, body := splitReadFileTextOutput(t, res)
		require.LessOrEqual(t, len(raw), 1200)
		collected.WriteString(body)

		wStart, wEnd, wTotal, ok := parseReadFileLinesHeader(readHeaderField(hdr, "lines"))
		require.True(t, ok)
		require.Equal(t, offset, wStart)
		require.Equal(t, 250, wTotal)
		require.LessOrEqual(t, wEnd, 149, "bounded read must never run past requested end line 149")
		lastEnd = wEnd

		nextCall := readHeaderField(hdr, "next")
		require.NotEmpty(t, nextCall)
		mo := reNextOffset.FindStringSubmatch(nextCall)
		ml := reLimit.FindStringSubmatch(nextCall)
		require.Len(t, mo, 2)
		require.Len(t, ml, 2, "bounded range next: must carry remaining limit: %s", nextCall)
		nextOff, _ := strconv.Atoi(mo[1])
		nextLim, _ := strconv.Atoi(ml[1])
		require.Equal(t, wEnd+1, nextOff)

		if wEnd == 149 {
			break
		}
		require.Equal(t, 149-wEnd, nextLim, "next: must carry exact remaining limit to stop at line 149")
		offset = nextOff
		limit = nextLim
	}
	require.GreaterOrEqual(t, pages, 2)
	require.Equal(t, 149, lastEnd)
	got := collected.String()
	require.Contains(t, got, "line_100:")
	require.Contains(t, got, "line_149:")
	require.NotContains(t, got, "line_099:")
	require.NotContains(t, got, "line_150:")

	// Late freshness trim of a bounded read must also preserve remaining limit.
	fitRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "bounded.txt"},
		"options":   map[string]any{"offset": 100, "limit": 50},
		"output":    map[string]any{"max_bytes": 1500},
	})
	fitRaw, _, _ := splitReadFileTextOutput(t, fitRes)
	const lateRider = "file: pending (1 files)\n"
	lateReq := makeReq("read_file", map[string]any{
		"path":      "bounded.txt",
		"offset":    float64(100),
		"limit":     float64(50),
		"max_bytes": float64(len(fitRaw)),
	})
	lateTrimmed := srv.fitToolFreshnessBudgetForServer(ctx, lateReq, replaceFirstTextContent(fitRes, lateRider+fitRaw))
	_, lateHdr, _ := splitReadFileTextOutput(t, lateTrimmed)
	_, lateEnd, _, ok := parseReadFileLinesHeader(readHeaderField(lateHdr, "lines"))
	require.True(t, ok)
	require.Less(t, lateEnd, 149)
	lateNext := readHeaderField(lateHdr, "next")
	require.Contains(t, lateNext, fmt.Sprintf("offset:%d", lateEnd+1))
	require.Contains(t, lateNext, fmt.Sprintf("limit:%d", 149-lateEnd))
}

func TestCountSourceLinesZeroCopyEquivalence(t *testing.T) {
	cases := []struct {
		name               string
		content            string
		hasTrailingNewline bool
		want               int
	}{
		{name: "empty", content: "", hasTrailingNewline: false, want: 0},
		{name: "empty_trailing_flag", content: "", hasTrailingNewline: true, want: 0},
		{name: "single_no_nl", content: "alpha", hasTrailingNewline: false, want: 1},
		{name: "single_no_nl_trailing_flag", content: "alpha", hasTrailingNewline: true, want: 1},
		{name: "single_with_nl_trailing_true", content: "alpha\n", hasTrailingNewline: true, want: 1},
		{name: "single_with_nl_trailing_false", content: "alpha\n", hasTrailingNewline: false, want: 2},
		{name: "only_nl_trailing_true", content: "\n", hasTrailingNewline: true, want: 1},
		{name: "only_nl_trailing_false", content: "\n", hasTrailingNewline: false, want: 2},
		{name: "crlf_two_lines", content: "one\r\ntwo\r\n", hasTrailingNewline: true, want: 2},
		{name: "multi_no_trailing", content: "one\ntwo\nthree", hasTrailingNewline: false, want: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, countSourceLines([]byte(tc.content), tc.hasTrailingNewline))
		})
	}
	buf := []byte(strings.Repeat("line content here\n", 1000))
	allocs := testing.AllocsPerRun(20, func() {
		if countSourceLines(buf, true) != 1000 {
			t.Fatal("unexpected line count")
		}
	})
	require.Equal(t, float64(0), allocs, "countSourceLines must not copy or allocate")
}

func TestRenderFreshnessLine_MetaGatedToTextReadAndSearch(t *testing.T) {
	pending := map[string]any{
		"freshness_scope":    "file",
		"graph_freshness":    "pending",
		"pending_file_count": 1,
	}
	metaOnly := map[string]any{
		"exact":       true,
		"actual_view": "worktree:test",
	}

	// GCX response keeps header meta only and does not gain _meta.freshness.
	gcxIn := mcplib.NewToolResultText("GCX1 tool=search_symbols fields=name\nfoo\n")
	gcxOut := decorateResultWithFreshness(gcxIn, pending)
	require.Nil(t, gcxOut.Meta, "GCX response must not gain duplicate _meta.freshness")
	gcxBody, ok := singleTextContent(gcxOut)
	require.True(t, ok)
	require.Contains(t, gcxBody, "# file: pending (1 files)")

	// TOON response gets its leading freshness line but does not gain _meta.freshness
	// (even if its first key happens to be "path:").
	for _, toonBody := range []string{
		"matches[1]{name}:\n  foo\n",
		"path: a.go\ntotal: 1\n",
	} {
		toonIn := mcplib.NewToolResultText(toonBody)
		toonOut := decorateResultWithFreshness(toonIn, pending)
		require.Nil(t, toonOut.Meta, "TOON response %q must not gain _meta.freshness", toonBody)
		gotToon, ok := singleTextContent(toonOut)
		require.True(t, ok)
		require.True(t, strings.HasPrefix(gotToon, "file: pending (1 files)\n"))
	}

	// Rendered text-mode read_file gains _meta.freshness for both line-bearing and metadata-only riders.
	readText := "path: a.go\nlines: 1-1/1\nbytes: 3/3\n---\nhi\n"
	readOut := decorateResultWithFreshness(mcplib.NewToolResultText(readText), pending)
	require.NotNil(t, readOut.Meta)
	require.Contains(t, readOut.Meta.AdditionalFields, "freshness")
	gotRead, ok := singleTextContent(readOut)
	require.True(t, ok)
	require.True(t, strings.HasPrefix(gotRead, "file: pending (1 files)\n"))

	readMetaOnly := decorateResultWithFreshness(mcplib.NewToolResultText(readText), metaOnly)
	require.NotNil(t, readMetaOnly.Meta)
	require.Contains(t, readMetaOnly.Meta.AdditionalFields, "freshness")
	gotMetaOnly, ok := singleTextContent(readMetaOnly)
	require.True(t, ok)
	require.Equal(t, readText, gotMetaOnly)

	// Rendered text-mode search_text with a leading warming: rider still gains _meta.freshness.
	searchText := "warming: index building\nquery: foo\nmatches: 1/1\n---\na.go:1 foo\n"
	searchOut := decorateResultWithFreshness(mcplib.NewToolResultText(searchText), pending)
	require.NotNil(t, searchOut.Meta)
	require.Contains(t, searchOut.Meta.AdditionalFields, "freshness")
	gotSearch, ok := singleTextContent(searchOut)
	require.True(t, ok)
	require.True(t, strings.HasPrefix(gotSearch, "file: pending (1 files)\nwarming: index building\n"))
}

func TestFitToolFreshnessBudget_NonTextRiderDetectionUnchanged(t *testing.T) {
	srv, _ := setupTestServer(t)
	ctx := t.Context()

	// Over-budget TOON response with declarations: pending (not file:/relations:/derived:)
	// must pass through unchanged just like main.
	toonBody := "declarations: pending (2 files)\nmatches[2]{name}:\n  " + strings.Repeat("alpha_", 30) + "\n"
	toonReq := makeReq("search_symbols", map[string]any{"query": "alpha", "max_bytes": float64(64)})
	toonOut := srv.fitToolFreshnessBudgetForServer(ctx, toonReq, mcplib.NewToolResultText(toonBody))
	require.False(t, toonOut.IsError, "TOON declarations: rider must keep main pass-through behavior")
	gotToon, ok := singleTextContent(toonOut)
	require.True(t, ok)
	require.Equal(t, toonBody, gotToon)

	// Over-budget TOON response with file: pending retains main's labelled refusal.
	toonFileBody := "file: pending (1 files)\nmatches[2]{name}:\n  " + strings.Repeat("alpha_", 30) + "\n"
	toonFileOut := srv.fitToolFreshnessBudgetForServer(ctx, toonReq, mcplib.NewToolResultText(toonFileBody))
	require.True(t, toonFileOut.IsError)
	gotErr, ok := singleTextContent(toonFileOut)
	require.True(t, ok)
	require.Equal(t, "file: pending (1 files)", gotErr)

	// Over-budget text-mode read_file with declarations: + view: riders trims cleanly inside budget.
	var lines strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&lines, "line_%02d: %s\n", i, strings.Repeat("x", 40))
	}
	textBody := "declarations: pending (2 files)\nview: worktree:test (exact=false)\npath: sample.txt\nlines: 1-20/20\nbytes: 1000/1000\n---\n" + lines.String()
	textReq := makeReq("read_file", map[string]any{"path": "sample.txt", "format": "text", "max_bytes": float64(420)})
	textOut := srv.fitToolFreshnessBudgetForServer(ctx, textReq, mcplib.NewToolResultText(textBody))
	require.False(t, textOut.IsError)
	gotText, ok := singleTextContent(textOut)
	require.True(t, ok)
	require.LessOrEqual(t, len(gotText), 420)
	require.True(t, strings.HasPrefix(gotText, "declarations: pending (2 files)\nview: worktree:test (exact=false)\n"))
}

func TestReadFileTextMode_BoundedSingleLineOverflowOmitsNext(t *testing.T) {
	srv, dir := setupTestServer(t)
	var b strings.Builder
	b.WriteString("line_01\nline_02\n")
	b.WriteString("LONG_LINE_3_" + strings.Repeat("z", 15000) + "\n")
	for i := 4; i <= 10; i++ {
		fmt.Fprintf(&b, "line_%02d\n", i)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "single_long.txt"), []byte(b.String()), 0o644))

	srv.NoteSessionClient("ag_single_bound", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_single_bound")

	// limit:1 on over-budget line 3 exhausts the requested range -> no next:.
	res := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "single_long.txt"},
		"options":   map[string]any{"offset": 3, "limit": 1},
		"output":    map[string]any{"max_bytes": 1200},
	})
	raw, hdr, _ := splitReadFileTextOutput(t, res)
	require.LessOrEqual(t, len(raw), 1200)
	require.Equal(t, "3-3/10 (line 3 truncated)", readHeaderField(hdr, "lines"))
	require.NotEmpty(t, readHeaderField(hdr, "retrieve_full_line"))
	require.Empty(t, readHeaderField(hdr, "next"), "single-line overflow with exhausted limit:1 must omit next:")
	require.Contains(t, hdr, "follow retrieve_full_line")
	require.NotContains(t, hdr, "follow retrieve_full_line or next")

	// Late freshness trim of the already single-line-truncated limit:1 response keeps next: omitted.
	const lateRider = "file: pending (1 files)\n"
	lateReq := makeReq("read_file", map[string]any{
		"path":      "single_long.txt",
		"offset":    float64(3),
		"limit":     float64(1),
		"max_bytes": float64(len(raw)),
	})
	lateTrimmed := srv.fitToolFreshnessBudgetForServer(ctx, lateReq, replaceFirstTextContent(res, lateRider+raw))
	_, lateHdr, _ := splitReadFileTextOutput(t, lateTrimmed)
	require.NotEmpty(t, readHeaderField(lateHdr, "retrieve_full_line"))
	require.Empty(t, readHeaderField(lateHdr, "next"))

	// Late freshness trim degrading an initially fitting limit:1 line into single-line truncation also omits next:.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "medium_line.txt"), []byte("line1\n"+strings.Repeat("m", 400)+"\nline3\n"), 0o644))
	fitRes := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "medium_line.txt"},
		"options":   map[string]any{"offset": 2, "limit": 1},
		"output":    map[string]any{"max_bytes": 1200},
	})
	fitRaw, _, _ := splitReadFileTextOutput(t, fitRes)
	degradeReq := makeReq("read_file", map[string]any{
		"path":      "medium_line.txt",
		"offset":    float64(2),
		"limit":     float64(1),
		"max_bytes": float64(len(fitRaw)),
	})
	degraded := srv.fitToolFreshnessBudgetForServer(ctx, degradeReq, replaceFirstTextContent(fitRes, lateRider+fitRaw))
	_, degHdr, _ := splitReadFileTextOutput(t, degraded)
	require.Equal(t, "2-2/3 (line 2 truncated)", readHeaderField(degHdr, "lines"))
	require.NotEmpty(t, readHeaderField(degHdr, "retrieve_full_line"))
	require.Empty(t, readHeaderField(degHdr, "next"))

	// Control: limit:2 on over-budget line 3 still has line 4 remaining -> emit next: with offset:4, limit:1.
	resTwo := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "single_long.txt"},
		"options":   map[string]any{"offset": 3, "limit": 2},
		"output":    map[string]any{"max_bytes": 1200},
	})
	_, hdrTwo, _ := splitReadFileTextOutput(t, resTwo)
	nextTwo := readHeaderField(hdrTwo, "next")
	require.Contains(t, nextTwo, "offset:4")
	require.Contains(t, nextTwo, "limit:1")
}

func TestReadFileTextMode_MaxCharsCutInsideLastLineMarksPartial(t *testing.T) {
	srv, dir := setupTestServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "last_line_cut.txt"), []byte("line1\nline2\nline3_very_long_suffix\n"), 0o644))

	srv.NoteSessionClient("ag_last_cut", "antigravity-client", "1.0")
	ctx := WithSessionID(t.Context(), "ag_last_cut")

	res := callFacadeThroughMiddleware(t, srv, ctx, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": "last_line_cut.txt"},
		"options":   map[string]any{"max_chars": 18},
	})
	_, hdr, body := splitReadFileTextOutput(t, res)
	require.Equal(t, "1-3/3 (partial)", readHeaderField(hdr, "lines"))
	require.Contains(t, hdr, "warning: [content_truncated]")
	require.Equal(t, "line1\nline2\nline3_", body)
}

func TestReadFileMultilineCredentialConfig(t *testing.T) {
	const marker = "inert fixture value B71"
	for _, tc := range []struct {
		path, opener, closer string
	}{
		{"fixture.toml", "api_token = '''", "'''"},
		{"fixture.tf", "api_token = <<VALUE", "VALUE"},
		{".env", "API_TOKEN=\"", "\""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			srv, dir := setupTestServer(t)
			raw := tc.opener + "\nfirst value\n" + marker + "\n" + tc.closer + "\nPORT=8080\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, tc.path), []byte(raw), 0o600))
			full := extractTextResult(t, callTool(t, srv, "read_file", map[string]any{"path": tc.path}))
			require.Equal(t, true, full["secrets_redacted"])
			require.NotContains(t, full["content"], marker)
			require.Contains(t, full["content"], "PORT=8080")

			window := extractTextResult(t, callTool(t, srv, "read_file", map[string]any{
				"path": tc.path, "offset": 3, "limit": 3,
			}))
			require.Equal(t, true, window["secrets_redacted"])
			require.NotContains(t, window["content"], marker)
			require.Contains(t, window["content"], "PORT=8080")
		})
	}

	t.Run("withholds partial read when full context exceeds the bound", func(t *testing.T) {
		old := maxReadFileWholeFileRedactionBytes
		maxReadFileWholeFileRedactionBytes = 32
		t.Cleanup(func() { maxReadFileWholeFileRedactionBytes = old })
		srv, dir := setupTestServer(t)
		raw := "api_token = '''\n" + strings.Repeat("padding\n", 8) + marker + "\n'''\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.toml"), []byte(raw), 0o600))
		result := callTool(t, srv, "read_file", map[string]any{"path": "fixture.toml", "offset": 10, "limit": 1})
		require.True(t, result.IsError)
		require.NotContains(t, fmt.Sprint(result.Content), marker)
	})
}

func TestReadFileHCLMultilineCredentialOutsideBlockComment(t *testing.T) {
	srv, dir := setupTestServer(t)
	const marker = "inert fixture value B71"
	const raw = "/* fixture-comment\napi_token = <<NEVER\n*/\nregion = \"fixture-before\"\n" +
		"api_token = <<VALUE\n" + marker + "\nVALUE\nregion_after = \"fixture-after\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.tf"), []byte(raw), 0o600))
	full := extractTextResult(t, callTool(t, srv, "read_file", map[string]any{"path": "fixture.tf"}))
	require.Equal(t, true, full["secrets_redacted"])
	require.NotContains(t, full["content"], marker)
	require.Contains(t, full["content"], "fixture-comment")
	require.Contains(t, full["content"], "fixture-before")
	require.Contains(t, full["content"], "fixture-after")

	window := extractTextResult(t, callTool(t, srv, "read_file", map[string]any{
		"path": "fixture.tf", "offset": 6, "limit": 3,
	}))
	require.Equal(t, true, window["secrets_redacted"])
	require.NotContains(t, window["content"], marker)
	require.Contains(t, window["content"], "fixture-after")
}

func TestReadFileHCLHeredocTerminatorsAndReferences(t *testing.T) {
	srv, dir := setupTestServer(t)
	const marker = "inert fixture value B71"
	const raw = "note = \"${replace(\"/*\", \"x\", \"y\")}\"\r\n" +
		"api_token = <<REF\r\n  ${var.token}\r\n  REF\r\napi_token = <<VALUE\r\n" +
		marker + "\r\n    VALUE\r\nregion_after = \"fixture-after\"\r\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.tf"), []byte(raw), 0o600))
	full := extractTextResult(t, callTool(t, srv, "read_file", map[string]any{"path": "fixture.tf"}))
	require.NotContains(t, full["content"], marker)
	require.Contains(t, full["content"], "${var.token}")
	require.Contains(t, full["content"], "fixture-after")

	window := extractTextResult(t, callTool(t, srv, "read_file", map[string]any{
		"path": "fixture.tf", "offset": 6, "limit": 3,
	}))
	require.Equal(t, true, window["secrets_redacted"])
	require.NotContains(t, window["content"], marker)
	require.Contains(t, window["content"], "fixture-after")
}

func TestReadFileDotenvQuotedCredentialRecovery(t *testing.T) {
	srv, dir := setupTestServer(t)
	const marker = "inert fixture value B71"
	const raw = "API_TOKEN='first value\r\n" + marker + "\\'\r\nPORT=fixture-after\r\n" +
		"APP_SECRET=\"first value\r\nENV_LIKE=inert fixture value B72\r\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(raw), 0o600))
	for _, args := range []map[string]any{
		{"path": ".env"},
		{"path": ".env", "offset": 2, "limit": 4},
	} {
		result := extractTextResult(t, callTool(t, srv, "read_file", args))
		require.Equal(t, true, result["secrets_redacted"])
		require.NotContains(t, result["content"], marker)
		require.NotContains(t, result["content"], "inert fixture value B72")
		require.Contains(t, result["content"], "PORT=fixture-after")
	}
}

func TestReadFileHCLMultilineTemplatePreservesNeighbors(t *testing.T) {
	srv, dir := setupTestServer(t)
	const marker = "inert fixture value B71"
	const raw = "note = \"${format(\n  \"%s\",\n  /* expression comment */\n" +
		"  \"${replace(\"/*\", \"x\", \"y\")}\"\n)}\"\n" +
		"api_token = <<REF\n  ${var.token}\n  REF\n" +
		"db_password = <<VALUE\n${var.token} " + marker + "\n    VALUE\nregion_after = \"fixture-after\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.tf"), []byte(raw), 0o600))
	full := extractTextResult(t, callTool(t, srv, "read_file", map[string]any{"path": "fixture.tf"}))
	require.NotContains(t, full["content"], marker)
	require.Contains(t, full["content"], "/* expression comment */")
	require.Contains(t, full["content"], "${var.token}")
	require.Contains(t, full["content"], "fixture-after")

	window := extractTextResult(t, callTool(t, srv, "read_file", map[string]any{
		"path": "fixture.tf", "offset": 10, "limit": 3,
	}))
	require.Equal(t, true, window["secrets_redacted"])
	require.NotContains(t, window["content"], marker)
	require.Contains(t, window["content"], "fixture-after")
}

func TestReadFileDotenvAmbiguousQuotesEveryWindow(t *testing.T) {
	const marker = "inert fixture value B71"
	for name, raw := range map[string]string{
		"backslash before the quote": "DB_PASSWORD='abc\\'\n" + marker + "'\nPORT=fixture-after\n",
		"unclean outer value":        "NAME=\"x\",\nDB_PASSWORD='abc\n" + marker + "'\nsee \"docs\"\nPORT=fixture-after\n",
	} {
		t.Run(name, func(t *testing.T) {
			srv, dir := setupTestServer(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(raw), 0o600))
			full := extractTextResult(t, callTool(t, srv, "read_file", map[string]any{"path": ".env"}))
			require.Equal(t, true, full["secrets_redacted"])
			require.NotContains(t, full["content"], marker)
			require.Contains(t, full["content"], "PORT=fixture-after")
			lines := strings.Count(raw, "\n")
			for offset := 1; offset <= lines; offset++ {
				for limit := 1; limit <= lines; limit++ {
					result := callTool(t, srv, "read_file", map[string]any{"path": ".env", "offset": offset, "limit": limit})
					require.NotContains(t, fmt.Sprint(result.Content), marker, "offset %d limit %d", offset, limit)
				}
			}
		})
	}
}

// A partial read must withhold what a read of the whole file withholds, however
// the file is cut: by a window, a line budget, elided bodies, or all of them.
func TestReadFilePartialReadsWithholdMultilineSecrets(t *testing.T) {
	const key = "inertFixtureKeyLineinertFixtureKeyLineinert"
	pem := "-----BEGIN RSA PRIVATE KEY-----\n" + key + "01\n" + key + "02\n" + key + "03\n-----END RSA PRIVATE KEY-----\n"
	for _, tc := range []struct{ path, body string }{
		{"block.yaml", "service:\n  db_password: |\n    inertFixture-01\n    inertFixture-02\n    inertFixture-03\n  port: 8080\n"},
		{"next.yaml", "service:\n  api_token:\n    inertFixture-01\n  port: 8080\n"},
		{"list.yaml", "api_keys:\n  - inertFixture-01\n  - inertFixture-02\nname: demo\nport: 8080\n"},
		{"manifest.yaml", "apiVersion: v1\nkind: Secret\nmetadata:\n  name: demo\ndata:\n  entry: inertFixture-01\nstringData:\n  other: inertFixture-02\nport: 8080\n"},
		{"windows.yaml", "apiVersion: v1\r\nkind: Secret\r\ndata:\r\n  entry: inertFixture-01\r\nport: 8080\r\n"},
		{"secret.json", "{\n  \"kind\": \"Secret\",\n  \"port\": 8080,\n  \"data\": {\n    \"entry\": \"inertFixture-01\"\n  }\n}\n"},
		{"appsettings.json", "{\n  \"Issuer\": {\n    \"client_secret\":\n      \"inertFixture-01\"\n  },\n  \"port\": 8080\n}\n"},
		{"terraform.tfstate", "{\n  \"outputs\": {\n    \"db_password\": {\n      \"value\":\n        \"inertFixture-01\"\n    }\n  },\n  \"port\": 8080\n}\n"},
		{".netrc", "machine a.example.com\n  login demo\n  password\n  inertFixture-01\nmachine b.example.com\n  port 8080\n"},
		{"demo.ppk", "PuTTY-User-Key-File-2: ssh-rsa\nEncryption: none\nComment: port 8080\nPublic-Lines: 1\nAAAA\nPrivate-Lines: 2\n" + key + "01\n" + key + "02\nPrivate-MAC: 00\n"},
		{"id_ed25519", strings.Repeat(key+"0123456789012345678901\n", 5)},
		{"demo.pem", "# port 8080\n" + pem},
		{"notes.md", "# Notes\n\n" + pem + "\nport 8080\n"},
		{"fixture.go", "package fixture\n\nfunc fixtureKey() string {\n\treturn `" + pem + "`\n}\n\nfunc port() int {\n\treturn 8080\n}\n"},
		{"demo.toml", "api_token = '''\ninertFixture-01\ninertFixture-02\n'''\nport = 8080\n"},
		{".env", "API_TOKEN=\"\ninertFixture-01\ninertFixture-02\n\"\nPORT=8080\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			srv, dir := setupTestServer(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, tc.path), []byte(tc.body), 0o600))
			portSeen := !strings.Contains(tc.body, "8080")
			lines := strings.Count(tc.body, "\n")
			for offset := 0; offset <= lines; offset++ {
				for _, limit := range []int{0, 1, 3, lines} {
					for _, maxLines := range []int{0, 1, 2, 5} {
						for _, elideBodies := range []bool{false, true} {
							args := map[string]any{"path": tc.path, "offset": offset, "limit": limit, "max_lines": maxLines, "compress_bodies": elideBodies}
							result := callTool(t, srv, "read_file", args)
							require.False(t, result.IsError, "%v: %v", args, result.Content)
							served := fmt.Sprint(result.Content)
							require.NotContains(t, served, "inertFixture", "%v", args)
							portSeen = portSeen || strings.Contains(served, "8080")
						}
					}
				}
			}
			require.True(t, portSeen, "the harmless rest of the file must stay readable")
		})
	}
}

// A NUL byte outside the part a full read is judged by must not switch redaction
// off for the lines around it.
func TestReadFileWindowWithLateNULWithholdsSecrets(t *testing.T) {
	srv, dir := setupTestServer(t)
	body := strings.Repeat("# padding ........................\n", 400) + "API_TOKEN=inertFixture-01\nOTHER=1\nX=\x00\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "late.env"), []byte(body), 0o600))
	for _, maxLines := range []int{0, 2} {
		result := callTool(t, srv, "read_file", map[string]any{"path": "late.env", "offset": 401, "limit": 3, "max_lines": maxLines})
		require.False(t, result.IsError, "%v", result.Content)
		require.NotContains(t, fmt.Sprint(result.Content), "inertFixture")
	}
}

// A window shows exactly the lines a full read shows at that place.
func TestReadFileWindowMatchesFullRead(t *testing.T) {
	content := func(t *testing.T, srv *Server, args map[string]any) (string, map[string]any) {
		result := callTool(t, srv, "read_file", args)
		require.False(t, result.IsError, "%v: %v", args, result.Content)
		out := extractTextResult(t, result)
		text, _ := out["content"].(string)
		return text, out
	}
	pem := "-----BEGIN RSA PRIVATE KEY-----\ninertFixtureKeyLine01\ninertFixtureKeyLine02\n-----END RSA PRIVATE KEY-----\n"
	for _, tc := range []struct{ path, body string }{
		{"crlf.yaml", "service:\r\n  db_password: |\r\n    inertFixture-01\r\n    inertFixture-02\r\n  port: 8080\r\n"},
		{"heredoc.tf", "resource \"demo\" \"d\" {\n  db_password = <<EOT\ninertFixture-01\ninertFixture-02\nEOT\n  port = 8080\n}\n"},
		{"large.yaml", "api_keys:\n  - inertFixture-01\n  - inertFixture-02\nnotes:\n" + strings.Repeat("  - padding padding padding padding\n", 36000)},
		{"guide.md", "# Guide\n\n" + pem + "\nport 8080\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			srv, dir := setupTestServer(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, tc.path), []byte(tc.body), 0o600))
			full, _ := content(t, srv, map[string]any{"path": tc.path})
			require.NotContains(t, full, "inertFixture")
			lines := strings.SplitAfter(full, "\n")
			for offset := 1; offset <= 8 && offset+1 < len(lines); offset++ {
				text, out := content(t, srv, map[string]any{"path": tc.path, "offset": offset, "limit": 2})
				require.Equal(t, strings.TrimSuffix(strings.Join(lines[offset-1:offset+1], ""), "\n"), text, "offset %d", offset)
				window, _ := out["window"].(map[string]any)
				require.EqualValues(t, strings.Count(tc.body, "\n"), window["total_lines"])
			}
		})
	}
}

// Certificates are public: a bundle above the size limit for whole-file
// redaction is still served in parts.
func TestReadFileServesPartsOfLargeCertificateBundle(t *testing.T) {
	previous := maxReadFileWholeFileRedactionBytes
	maxReadFileWholeFileRedactionBytes = 512
	t.Cleanup(func() { maxReadFileWholeFileRedactionBytes = previous })
	srv, dir := setupTestServer(t)
	cert := "-----BEGIN CERTIFICATE-----\nMIIDpublicCertificateBody\n-----END CERTIFICATE-----\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bundle.txt"), []byte(strings.Repeat(cert, 40)), 0o600))
	result := callTool(t, srv, "read_file", map[string]any{"path": "bundle.txt", "offset": 2, "limit": 1})
	require.False(t, result.IsError, "%v", result.Content)
	require.Contains(t, fmt.Sprint(result.Content), "publicCertificateBody")
}
