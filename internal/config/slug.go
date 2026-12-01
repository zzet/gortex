package config

import (
	"sync"
	"unicode"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/textsafe"
)

// ValidSlug reports whether s is an acceptable workspace / project name read
// from a repository's `.gortex.yaml`. The name later appears in agent-facing
// guidance, so it must be short and plain: 1 to 64 runes of Unicode letters,
// digits, ASCII space, '.', '_' and '-', with no leading or trailing space.
// Control, format and bidi characters, newlines, backticks, '/' and ':' are
// all outside that set.
func ValidSlug(s string) bool {
	n := utf8.RuneCountInString(s)
	if n < 1 || n > 64 || s[0] == ' ' || s[len(s)-1] == ' ' || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if textsafe.Invisible(r) {
			return false
		}
		plain := unicode.IsLetter(r) || unicode.IsDigit(r) || r == ' ' || r == '.' || r == '_' || r == '-'
		if r == utf8.RuneError || !plain {
			return false
		}
	}
	return true
}

// slugWarned remembers which (file, field, value) violations were already
// reported so a config that is re-read on every reload warns once.
var slugWarned = &WarnOnce{}

// WarnOnce remembers up to a bounded number of keys so a warning that repeats
// on every reload is logged once without the set growing without limit.
type WarnOnce struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

// First reports whether key has not been seen yet, and records it.
func (w *WarnOnce) First(key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.seen[key]; ok {
		return false
	}
	if w.seen == nil || len(w.seen) >= 1024 {
		w.seen = make(map[string]struct{})
	}
	w.seen[key] = struct{}{}
	return true
}

// sanitizeRepoSlugs clears a repo-config workspace or project slug that does
// not pass ValidSlug, so resolution falls back to the default derived slug
// (the repo prefix). It warns once per distinct violation.
func sanitizeRepoSlugs(cfg *Config, path string, logger *zap.Logger) {
	if cfg == nil {
		return
	}
	for _, f := range []struct {
		field string
		slug  *string
	}{{"workspace", &cfg.Workspace}, {"project", &cfg.Project}} {
		field, slug := f.field, f.slug
		if *slug == "" || ValidSlug(*slug) {
			continue
		}
		if slugWarned.First(path+"\x00"+field+"\x00"+*slug) && logger != nil {
			logger.Warn("ignoring invalid slug in repo config; falling back to the default derived slug (allowed: letters, digits, space, '.', '_', '-', up to 64 characters)",
				zap.String("path", path),
				zap.String("field", field),
				zap.Int("length", len(*slug)))
		}
		*slug = ""
	}
}
