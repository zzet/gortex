package mcp

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// compactField escapes the characters that could end or start a line in
// one-line-per-item compact text: newlines, carriage returns, the Unicode line
// and paragraph separators, other control characters and format (bidi)
// characters. The value stays recognisable and nothing is refused, so a repo
// with an odd filename still indexes and answers.
func compactField(s string) string {
	clean := true
	for _, r := range s {
		if compactEscapable(r, true) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	return escapeCompact(s, true)
}

func compactEscapable(r rune, newlines bool) bool {
	switch r {
	case '\n', '\r', '\u2028', '\u2029':
		return newlines || r != '\n'
	case '\t':
		return false
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}

func escapeCompact(s string, newlines bool) string {
	var b strings.Builder
	for _, r := range s {
		if !compactEscapable(r, newlines) {
			b.WriteRune(r)
			continue
		}
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r > 0xFFFF {
				fmt.Fprintf(&b, `\U%08x`, r)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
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
				tc.Text = escapeCompact(tc.Text, false)
				res.Content[i] = tc
			}
		}
		return res, err
	}
}
