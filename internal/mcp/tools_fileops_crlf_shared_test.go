package mcp

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// assertUniformCRLF fails when content carries any LF that is not part of a
// CRLF pair (i.e. the edit introduced mixed line endings).
func assertUniformCRLF(t *testing.T, content string) {
	t.Helper()
	assert.NotContains(t, strings.ReplaceAll(content, "\r\n", ""), "\n",
		"file must not contain bare-LF terminators after the edit")
}
