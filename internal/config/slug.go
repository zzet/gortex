package config

import (
	"regexp"
	"sync"

	"go.uber.org/zap"
)

// slugPattern is the accepted shape of a `workspace:` / `project:` slug read
// from a repository's `.gortex.yaml`. The slug is repository-controlled text
// that later appears in agent-facing guidance, so it is restricted to a short
// plain identifier.
var slugPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// ValidSlug reports whether s is an acceptable workspace / project slug.
func ValidSlug(s string) bool { return slugPattern.MatchString(s) }

// slugWarned remembers which (file, field, value) violations were already
// reported so a config that is re-read on every reload warns once.
var slugWarned sync.Map

// sanitizeRepoSlugs clears a repo-config workspace or project slug that does
// not match slugPattern, so resolution falls back to the default derived slug
// (the repo prefix). It warns once per distinct violation.
func sanitizeRepoSlugs(cfg *Config, path string, logger *zap.Logger) {
	if cfg == nil {
		return
	}
	for field, slug := range map[string]*string{"workspace": &cfg.Workspace, "project": &cfg.Project} {
		if *slug == "" || ValidSlug(*slug) {
			continue
		}
		if _, dup := slugWarned.LoadOrStore(path+"\x00"+field+"\x00"+*slug, struct{}{}); !dup && logger != nil {
			logger.Warn("ignoring invalid slug in repo config; falling back to the default derived slug (allowed: letters, digits, '.', '_', '-', up to 64 characters)",
				zap.String("path", path),
				zap.String("field", field),
				zap.Int("length", len(*slug)))
		}
		*slug = ""
	}
}
