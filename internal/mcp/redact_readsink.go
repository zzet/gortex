package mcp

import "github.com/zzet/gortex/internal/review"

// maybeRedactConfigLeaf withholds secret-shaped values from the body of a
// config / data-leaf file before it is served by a content read sink. It
// returns the (possibly redacted) body and whether anything was withheld.
// Redaction is skipped when the caller passed allow_secrets, when the file is
// not a config leaf, when the owning repo disabled it, or when nothing
// secret-shaped is present — so benign config is returned untouched.
func (s *Server) maybeRedactConfigLeaf(language, relPath string, allowSecrets bool, content string) (string, bool) {
	if allowSecrets {
		return content, false
	}
	if !review.IsConfigLeafLanguage(language) && !review.IsConfigLeafPath(relPath) {
		return content, false
	}
	if !s.redactConfigSecretsEnabled(relPath) {
		return content, false
	}
	red, hits := review.RedactConfigLeafFile(relPath, content)
	if hits == 0 {
		return content, false
	}
	return red, true
}

// redactConfigSecretsEnabled reports whether config-leaf secret redaction is
// active. It is the operator's mcp.redact_config_secrets and defaults to on;
// a repository's own .gortex.yaml cannot turn it off, since the files it
// guards are that repository's.
func (s *Server) redactConfigSecretsEnabled(string) bool {
	return s.operatorRedactConfigSecrets == nil || *s.operatorRedactConfigSecrets
}
