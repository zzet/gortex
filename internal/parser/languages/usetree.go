package languages

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// useImportEdges returns one import edge per module a `use` statement names.
// re matches the start of a statement and captures its first path. Cairo and
// Move share it: both write `use a::b::{c, d as e, Self};`.
func useImportEdges(filePath string, src []byte, re *regexp.Regexp) []*graph.Edge {
	var edges []*graph.Edge
	for _, m := range re.FindAllSubmatchIndex(src, -1) {
		line := lineAt(src, m[0])
		p := useParser{src: src, pos: m[2]}
		p.item("")
		for _, mod := range p.out {
			edges = append(edges, &graph.Edge{
				From: filePath, To: "unresolved::import::" + mod,
				Kind: graph.EdgeImports, FilePath: filePath, Line: line,
			})
		}
	}
	return edges
}

// useParser reads one use tree: a path, then a `{...}` group of trees, an
// `as` alias or a `*`. `a::{b, c::{d, Self}}` gives a::b, a::c::d and a::c.
// The group path itself is spelled `Self` in Move and `self` in Cairo.
type useParser struct {
	src []byte
	pos int
	out []string
}

func (p *useParser) peek() byte {
	if p.pos < len(p.src) {
		return p.src[p.pos]
	}
	return 0
}

// skip passes white space and comments.
func (p *useParser) skip() {
	for p.pos < len(p.src) {
		switch c := p.src[p.pos]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			p.pos++
		case c == '/' && p.pos+1 < len(p.src) && p.src[p.pos+1] == '/':
			for p.pos < len(p.src) && p.src[p.pos] != '\n' {
				p.pos++
			}
		case c == '/' && p.pos+1 < len(p.src) && p.src[p.pos+1] == '*':
			end := bytes.Index(p.src[p.pos+2:], []byte("*/"))
			if end < 0 {
				p.pos = len(p.src)
			} else {
				p.pos += end + 4
			}
		default:
			return
		}
	}
}

func (p *useParser) word() string {
	start := p.pos
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == ':' || c == '*' || isUseWordByte(c) {
			p.pos++
			continue
		}
		break
	}
	return string(p.src[start:p.pos])
}

func (p *useParser) item(prefix string) {
	p.skip()
	path := p.word()
	p.skip()
	if strings.HasSuffix(path, "::") && p.peek() == '{' {
		p.pos++
		for {
			p.item(prefix + path)
			p.skip()
			if p.peek() != ',' {
				break
			}
			p.pos++
		}
		if p.peek() == '}' {
			p.pos++
		}
		return
	}
	if path == "" {
		return
	}
	full := prefix + path
	if path == "Self" || path == "self" {
		full = prefix
	}
	full = strings.TrimSuffix(strings.TrimSuffix(full, "*"), "::")
	if full != "" {
		p.out = append(p.out, full)
	}
	if bytes.HasPrefix(p.src[p.pos:], []byte("as")) && p.pos+2 < len(p.src) && !isUseWordByte(p.src[p.pos+2]) {
		p.pos += 2
		p.skip()
		p.word()
	}
}

func isUseWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
