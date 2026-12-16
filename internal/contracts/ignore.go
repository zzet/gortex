package contracts

import (
	"regexp"
	"strings"
)

// IgnoreList matches contract IDs against the globs of one repository's
// `contracts.ignore` in its .gortex.yaml. It only decides which orphans go
// unreported; extraction, matching and edges never consult it. A nil list
// matches nothing.
type IgnoreList struct {
	re *regexp.Regexp
}

// NewIgnoreList compiles globs that are matched against the whole contract
// ID: `*` and `?` stay within one `/`-separated segment, `**` matches across
// segments, and every other character is literal. A glob that can't be
// compiled (YAML `!!binary` can yield invalid UTF-8) is skipped, so one bad
// entry never breaks orphan reporting. It returns nil when no glob is usable.
func NewIgnoreList(globs []string) *IgnoreList {
	alts := make([]string, 0, len(globs))
	for _, g := range globs {
		if g = strings.TrimSpace(g); g == "" {
			continue
		}
		if alt := globToRegexp(g); compiles(alt) {
			alts = append(alts, alt)
		}
	}
	if len(alts) == 0 {
		return nil
	}
	re, err := regexp.Compile(`^(?:` + strings.Join(alts, "|") + `)$`)
	if err != nil {
		return nil
	}
	return &IgnoreList{re: re}
}

func compiles(expr string) bool {
	_, err := regexp.Compile(expr)
	return err == nil
}

// Match reports whether id matches one of the list's globs.
func (l *IgnoreList) Match(id string) bool {
	return l != nil && l.re.MatchString(id)
}

func globToRegexp(glob string) string {
	var b strings.Builder
	for i := 0; i < len(glob); i++ {
		switch glob[i] {
		case '*':
			if i+1 < len(glob) && glob[i+1] == '*' {
				b.WriteString(`.*`)
				i++
			} else {
				b.WriteString(`[^/]*`)
			}
		case '?':
			b.WriteString(`[^/]`)
		default:
			b.WriteString(regexp.QuoteMeta(glob[i : i+1]))
		}
	}
	return b.String()
}
