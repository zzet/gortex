package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

	t.Run("size_bound_falls_back_to_per_window_redaction", func(t *testing.T) {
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

		// Above the whole-file cap: skips whole-file scan (so `kind: Secret`
		// context on line 2 is not scanned), while per-window redaction still
		// redacts credential-named keys inside the requested window.
		rCapped := callTool(t, srv, "read_file", map[string]any{
			"path":   "large_secret.yaml",
			"offset": 35,
			"limit":  5,
		})
		mCapped := extractTextResult(t, rCapped)
		cappedBody, _ := mCapped["content"].(string)
		assert.NotContains(t, cappedBody, apiSecret, "per-window fallback must still redact credential-named keys in window")
		assert.Contains(t, cappedBody, dataVal, "whole-file scan must be skipped above maxReadFileWholeFileRedactionBytes")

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
