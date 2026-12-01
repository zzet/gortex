// Package textsafe renders repository-controlled strings (repo and directory
// names, slugs, file paths, symbol names and signatures) as inert, bounded,
// single-line text before they are formatted into guidance an agent is told to
// follow: initialize instructions, hook output, deny reasons and localization
// completion text. It has no dependencies inside Gortex.
package textsafe

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// DefaultMax is the length cap used where a call site has no tighter one.
const DefaultMax = 120

// InlineLabel returns s as one bounded, inert line: control characters and
// Unicode bidi / format characters are dropped, any run of whitespace (newlines
// included) becomes one space, backticks become a modifier apostrophe so the
// text cannot open or close a code span, and the result is capped at max runes
// with a trailing ellipsis. max <= 0 selects DefaultMax. The input is never
// interpreted: it is only ever made harmless.
func InlineLabel(s string, max int) string {
	if max <= 0 {
		max = DefaultMax
	}
	var b strings.Builder
	b.Grow(min(len(s), max*2))
	runes := 0
	space := false
	truncated := false
	for _, r := range s {
		if r == utf8.RuneError {
			continue
		}
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r):
			continue
		case r == '`':
			r = 'ʼ'
		}
		if runes >= max {
			truncated = true
			break
		}
		if space {
			if runes+1 >= max {
				truncated = true
				break
			}
			b.WriteByte(' ')
			runes++
			space = false
		}
		b.WriteRune(r)
		runes++
	}
	if truncated {
		out := []rune(b.String())
		if len(out) >= max {
			out = out[:max-1]
		}
		return strings.TrimRight(string(out), " ") + "…"
	}
	return b.String()
}
