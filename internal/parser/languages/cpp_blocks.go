package languages

import (
	"bytes"
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// cppBlocks knows where the blocks of a C++ file end, read off its braces. After
// code that the parser can't read, such as a constructor behind a macro, the tree
// may close a namespace too early, or a class only after the functions that
// follow it. A nil cppBlocks knows nothing, and the tree is taken as it is.
type cppBlocks struct {
	ends       map[uint32]uint32 // offset of { to the one after its }
	namespaces []cppNamespaceBlock
}

type cppNamespaceBlock struct {
	name       string // a::b, or empty for an anonymous one
	inline     bool
	start, end uint32
}

// scanCppBlocks returns nil for a file whose braces don't pair up, as with a
// macro that opens a block.
func scanCppBlocks(src []byte) *cppBlocks {
	blocks := &cppBlocks{ends: map[uint32]uint32{}}
	var open []uint32
	var inNamespace []int // index in blocks.namespaces, or -1, for each of open
	pending := -1         // where the text after `namespace` starts
	inline, wasInline, wasUsing := false, false, false
	lineStart := true
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '\n':
			lineStart = true
			i++
			continue
		case c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v':
			i++
			continue
		case c == '#' && lineStart:
			i = skipCppBranch(src, i)
			continue
		case c == '/' && i+1 < len(src) && (src[i+1] == '/' || src[i+1] == '*'):
			i = skipCppComment(src, i)
			continue
		}
		lineStart = false
		switch {
		case isCppIdentByte(c):
			end := i + 1
			number := !isCppIdentStart(c)
			for end < len(src) && (isCppIdentByte(src[end]) || number && src[end] == '\'') {
				end++
			}
			word := string(src[i:end])
			switch {
			case end < len(src) && src[end] == '"' && isCppRawStringPrefix(src[i:end]):
				end = skipCppRawString(src, end)
			case end < len(src) && src[end] == '\'' && (word == "L" || word == "u" || word == "U" || word == "u8"):
				end = skipCppQuoted(src, end, '\'')
			case word == "namespace" && !wasUsing:
				pending, inline = end, wasInline
			}
			wasInline, wasUsing = word == "inline", word == "using"
			i = end
			continue
		case c == '"' || c == '\'':
			i = skipCppQuoted(src, i, c)
		case c == '{':
			index := -1
			if pending >= 0 {
				index = len(blocks.namespaces)
				blocks.namespaces = append(blocks.namespaces, cppNamespaceBlock{
					name: cppNamespaceName(src[pending:i]), inline: inline, start: uint32(i),
				})
			}
			open, inNamespace, pending = append(open, uint32(i)), append(inNamespace, index), -1
			i++
		case c == '}':
			last := len(open) - 1
			if last < 0 {
				return nil
			}
			i++
			blocks.ends[open[last]] = uint32(i)
			if index := inNamespace[last]; index >= 0 {
				blocks.namespaces[index].end = uint32(i)
			}
			open, inNamespace = open[:last], inNamespace[:last]
		default:
			if c == ';' || c == '=' {
				pending = -1
			}
			i++
		}
		wasInline, wasUsing = false, false
	}
	if len(open) > 0 {
		return nil
	}
	return blocks
}

// cppNamespaceName returns the name in the text between `namespace` and its {,
// which may also have comments, attributes and macros.
func cppNamespaceName(text []byte) string {
	for i := skipCppSpaceComments(text, 0); i < len(text); i = skipCppSpaceComments(text, i) {
		if !isCppIdentStart(text[i]) {
			end := bytes.Index(text[i:], []byte("]]"))
			if end < 0 {
				return ""
			}
			i += end + 2
			continue
		}
		end := i
		for end < len(text) && (isCppIdentByte(text[end]) || text[end] == ':') {
			end++
		}
		if name := string(text[i:end]); !strings.HasSuffix(name, "inline") { // a::inline b
			return name
		}
		return ""
	}
	return ""
}

// end returns the offset after a class body.
func (b *cppBlocks) end(body *sitter.Node) uint32 {
	if b != nil {
		if end, ok := b.ends[body.StartByte()]; ok {
			return min(end, body.EndByte())
		}
	}
	return body.EndByte()
}

// namespaceAt returns the namespace around offset pos, and the same without the
// inline ones, like enclosingCppNamespace.
func (b *cppBlocks) namespaceAt(pos uint32) (full, visible string) {
	if b == nil {
		return "", ""
	}
	var parts, visibleParts []string
	for _, ns := range b.namespaces {
		if ns.start < pos && pos < ns.end && ns.name != "" {
			parts = append(parts, ns.name)
			if !ns.inline {
				visibleParts = append(visibleParts, ns.name)
			}
		}
	}
	return strings.Join(parts, "::"), strings.Join(visibleParts, "::")
}

// skipCppBranch skips the preprocessor line at i and, after an #else or #elif,
// everything up to its #endif. Each branch of an #if may open the same block, so
// only the first one counts.
func skipCppBranch(src []byte, i int) int {
	next := skipCppDirective(src, i)
	if !strings.HasPrefix(cppDirectiveName(src[i:next]), "el") {
		return next
	}
	for depth := 1; depth > 0 && next < len(src); {
		i = skipCppSpace(src, next)
		if i < len(src) && src[i] == '#' {
			next = skipCppDirective(src, i)
			switch name := cppDirectiveName(src[i:next]); {
			case strings.HasPrefix(name, "if"):
				depth++
			case strings.HasPrefix(name, "endif"):
				depth--
			}
			continue
		}
		line := bytes.IndexByte(src[i:], '\n')
		if line < 0 {
			return len(src)
		}
		next = i + line
	}
	return next
}

func cppDirectiveName(line []byte) string {
	return string(bytes.TrimLeft(line[:min(len(line), 80)], "# \t"))
}
