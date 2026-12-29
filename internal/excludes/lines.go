package excludes

import (
	"strings"

	ignore "github.com/sabhiram/go-gitignore"
)

// ignoreLines is a compiled ignore list that runs a line's regexp only when
// the path contains the text that line needs. go-gitignore runs every regexp
// of the list against every path, and the last match decides, so it cannot
// stop early either. A repository has a hundred or more lines, and a path
// usually contains the text of only a few of them.
//
// The verdicts are those of ignore.GitIgnore over the same lines.
type ignoreLines struct {
	lines []ignoreLine
}

type ignoreLine struct {
	ign *ignore.GitIgnore
	// literal is text every matching path contains; empty means unknown, and
	// the regexp always runs.
	literal string
	line    int // index in the list given to compileIgnoreLines
	negate  bool
}

// anyPath matches every path, "" too. go-gitignore copies it into a regexp
// as is; it holds no "*", which would be rewritten.
const anyPath = `[\s\S]{0,}`

// compileIgnoreLines compiles lines, which must already be literalized.
// literals[i] is text that every path matched by lines[i] contains, or "".
func compileIgnoreLines(lines, literals []string) *ignoreLines {
	out := &ignoreLines{lines: make([]ignoreLine, 0, len(lines))}
	for i, line := range lines {
		l := ignoreLine{literal: literals[i], line: i, negate: strings.HasPrefix(line, "!")}
		if l.negate {
			// go-gitignore reports a negation only by the match it takes
			// away, so give it one.
			l.ign = ignore.CompileIgnoreLines(anyPath, line)
		} else {
			l.ign = ignore.CompileIgnoreLines(line)
		}
		out.lines = append(out.lines, l)
	}
	return out
}

func (l *ignoreLine) matches(path string) bool {
	if l.literal != "" && !strings.Contains(path, l.literal) {
		return false
	}
	return l.ign.MatchesPath(path) != l.negate
}

// anyDepth reports whether the line, which must match path, also applies
// below the root. go-gitignore's regexps start with ^(|/) for a rooted line
// and with ^(|.*/) for the others.
func (l *ignoreLine) anyDepth(path string) bool {
	_, ip := l.ign.MatchesPathHow(path)
	return ip != nil && strings.HasPrefix(ip.Pattern.String(), "^(|.*/)")
}

// MatchesPath reports whether the list excludes path, which must use forward
// slashes.
func (g *ignoreLines) MatchesPath(path string) bool {
	matched, _ := g.MatchesPathHow(path)
	return matched
}

// MatchesPathHow also returns the last positive line that took effect. A
// later negation clears the verdict but keeps the line.
func (g *ignoreLines) MatchesPathHow(path string) (bool, *ignoreLine) {
	matched := false
	var by *ignoreLine
	for i := range g.lines {
		l := &g.lines[i]
		// A negation only matters while something is excluded.
		if l.negate && !matched || !l.matches(path) {
			continue
		}
		matched = !l.negate
		if matched {
			by = l
		}
	}
	return matched, by
}
