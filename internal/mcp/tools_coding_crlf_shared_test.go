package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeCRLFGoFixture writes a CRLF-terminated Go file into the test repo,
// indexes it, and returns its absolute path. The file defines CrlfTarget
// (with a doc comment) followed by a sentinel function whose bytes must
// survive any edit to CrlfTarget untouched.
func writeCRLFGoFixture(t *testing.T, srv *Server, dir string) string {
	t.Helper()
	src := "package main\r\n" +
		"\r\n" +
		"// CrlfTarget exercises CRLF-file symbol editing.\r\n" +
		"func CrlfTarget() {\r\n" +
		"\ta := 1\r\n" +
		"\tb := 2\r\n" +
		"\t_ = a\r\n" +
		"\t_ = b\r\n" +
		"}\r\n" +
		"\r\n" +
		"func crlfSentinel() {\r\n" +
		"\tc := 3\r\n" +
		"\t_ = c\r\n" +
		"}\r\n"
	path := filepath.Join(dir, "crlf.go")
	require.NoError(t, os.WriteFile(path, []byte(src), 0o644))
	require.NoError(t, srv.indexer.IndexFile(path))
	return path
}
