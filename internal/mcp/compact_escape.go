package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// compactField escapes the characters that could end or start a line in
// one-line-per-item compact text: newlines, carriage returns, the Unicode line
// and paragraph separators, other control characters and bidi overrides and
// isolates. The value stays recognisable and nothing is refused, so a repo with
// an odd filename still indexes and answers.
func compactField(s string) string {
	clean := true
	for _, r := range s {
		if r == '\r' || r == '\n' || escapableRune(r) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	return escapeCompactText(s, true)
}

// escapableRune reports the runes that are escaped in compact text: C0 and C1
// controls other than tab and newline (carriage return is handled apart),
// DEL, the Unicode line and paragraph separators, and bidi embeddings,
// overrides and isolates. Zero-width joiners, soft hyphens and variation
// selectors are ordinary text (emoji sequences, hyphenation) and stay.
func escapableRune(r rune) bool {
	switch {
	case r == '\t' || r == '\n' || r == '\r':
		return false
	case r < 0x20 || (r >= 0x7f && r <= 0x9f):
		return true
	case r == 0x2028 || r == 0x2029:
		return true
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// escapeCompactText escapes escapableRune characters as \uXXXX. A carriage
// return before a line feed is part of a CRLF line end and stays unless
// allNewlines is set (field values, where it must not end the line); any other
// carriage return is escaped. With allNewlines the line feed is escaped too.
func escapeCompactText(s string, allNewlines bool) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case r == '\n' && allNewlines:
			b.WriteString(`\n`)
		case r == '\r' && (allNewlines || i+1 >= len(rs) || rs[i+1] != '\n'):
			b.WriteString(`\r`)
		case escapableRune(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// compactControlHandler escapes control, separator and bidi characters in the
// text of every compact (one-line-per-item) result, so no compact consumer can
// have a line started or hidden by a character inside a repository-chosen
// field. Newlines are the record separator and are handled where the fields are
// formatted (compactField); everything else is escaped here for all tools.
func (s *Server) compactControlHandler(h mcpserver.ToolHandlerFunc) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := h(ctx, req)
		if err != nil || res == nil || res.IsError || !isCompact(req) {
			return res, err
		}
		for i, c := range res.Content {
			if tc, ok := c.(mcp.TextContent); ok {
				// A JSON answer already escapes its control characters; rewriting
				// it would corrupt the encoding.
				if json.Valid([]byte(tc.Text)) {
					continue
				}
				tc.Text = escapeCompactText(tc.Text, false)
				res.Content[i] = tc
			}
		}
		return res, err
	}
}
