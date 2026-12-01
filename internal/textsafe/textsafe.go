// Package textsafe renders repository-controlled strings (repo and directory
// names, slugs, file paths, symbol names and signatures) as inert, bounded,
// single-line text before they are formatted into guidance an agent is told to
// follow: initialize instructions, hook output, deny reasons and localization
// completion text. It has no dependencies inside Gortex.
package textsafe

import (
	"runtime"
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
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r),
			unicode.Is(unicode.Co, r), Invisible(r):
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

// ShellQuote returns s as one POSIX shell word, single-quoted with embedded
// single quotes escaped. ok is false, and no word is produced, when s contains
// a control or newline character or is empty. A word made only of characters
// the shell never treats specially is returned bare so ordinary commands read
// as before: a suggested command is never
// synthesised around such a path or test name.
func ShellQuote(s string) (quoted string, ok bool) {
	if s == "" {
		return "", false
	}
	for _, r := range s {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return "", false
		}
	}
	if shellSafeWord(s) {
		return s, true
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'", true
}

// ShellWords quotes every element and joins them with spaces; ok is false when
// any element cannot be quoted.
func ShellWords(parts ...string) (string, bool) {
	out := make([]string, len(parts))
	for i, p := range parts {
		q, ok := ShellQuote(p)
		if !ok {
			return "", false
		}
		out[i] = q
	}
	return strings.Join(out, " "), true
}

// ShellArg is ShellQuote for a command hint the user runs in their own shell:
// the real value, quoted for that shell, or the placeholder when the value
// cannot be quoted safely. On Windows the hint is quoted for cmd.exe and
// PowerShell (see windowsShellArg); elsewhere it is a POSIX word.
func ShellArg(raw, placeholder string) string {
	return shellArgFor(raw, placeholder, runtime.GOOS == "windows")
}

// shellArgFor is ShellArg with the quoting style chosen explicitly.
func shellArgFor(raw, placeholder string, windows bool) string {
	if len(raw) > 512 || strings.Contains(raw, "`") {
		// Too long to show, or it would end the Markdown code span the hint
		// sits in: no command is suggested for it.
		return placeholder
	}
	if windows {
		if q, ok := windowsShellArg(raw); ok {
			return q
		}
		return placeholder
	}
	if q, ok := ShellQuote(raw); ok {
		return q
	}
	return placeholder
}

// windowsShellArg returns s as one word valid in both cmd.exe and PowerShell.
// Single quotes are not quoting in cmd.exe, so a path made only of path-safe
// characters (and a non-leading ~, as in 8.3 short names like RUNNER~1) stays bare and anything else (spaces, parentheses, ...) is wrapped
// in double quotes. ok is false for an empty value and for one holding a
// character that stays live inside double quotes in either shell: a double
// quote, %, !, ^, a backtick, $, or any control or format character.
func windowsShellArg(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	bare := true
	for i, r := range s {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return "", false
		}
		switch r {
		case '"', '%', '!', '^', '`', '$':
			return "", false
		}
		if r >= '\u2018' && r <= '\u201e' {
			// PowerShell reads typographic quotes as quote delimiters.
			return "", false
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune(`\/:._-`, r), r == '~' && i > 0:
		default:
			bare = false
		}
	}
	if bare && s[0] != '-' {
		return s, true
	}
	// A run of backslashes before the closing quote would escape it for
	// CommandLineToArgvW; double that run.
	trimmed := strings.TrimRight(s, `\`)
	return `"` + s + s[len(trimmed):] + `"`, true
}

// Invisible reports characters that render as nothing (or as blanks) yet
// are not whitespace or format characters: variation selectors, Hangul fillers,
// the braille blank and the combining grapheme joiner.
func Invisible(r rune) bool {
	switch {
	case r >= 0xFE00 && r <= 0xFE0F, r >= 0xE0100 && r <= 0xE01EF:
		return true
	}
	switch r {
	case 0x3164, 0x115F, 0x1160, 0xFFA0, 0x2800, 0x034F, 0x180E, 0x17B4, 0x17B5, 0x2063, 0x2064, 0x061C:
		return true
	}
	return false
}

func shellSafeWord(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("_./@%+=:,-", r):
		default:
			return false
		}
	}
	return s[0] != '-'
}
