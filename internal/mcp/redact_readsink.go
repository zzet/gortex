package mcp

import (
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/review"
	"github.com/zzet/gortex/internal/secretredact"
)

// maybeRedactConfigLeaf withholds secret-shaped values from content a read
// sink is about to serve. It returns the (possibly redacted) content and
// whether anything was withheld.
//
// A config / data-leaf file (by language, path, or cloud-credential JSON
// content) gets the full config redaction: credential-named values, URL
// passwords, and the file-format specific forms. Any other file still has
// its high-precision value-shaped credentials (key blocks, provider tokens)
// withheld, as are URL userinfo passwords. Redaction is skipped when the caller passed allow_secrets or the
// operator turned it off, and benign content is returned untouched.
func (s *Server) maybeRedactConfigLeaf(language, relPath string, allowSecrets bool, content string) (string, bool) {
	if allowSecrets || content == "" || !s.redactConfigSecretsEnabled(relPath) {
		return content, false
	}
	var red string
	var hits int
	if isConfigLeafContent(language, relPath, content) {
		red, hits = review.RedactConfigLeafFile(relPath, content)
	} else {
		var more int
		red, hits = secretredact.Values(content)
		// A DSN or credential URL can sit in any file (Markdown, plain
		// text, source), so the URL password shape is withheld everywhere.
		red, more = secretredact.URLPasswordsStrict(red)
		hits += more
	}
	if hits == 0 {
		return content, false
	}
	return red, true
}

// configLeafWouldRedact reports whether config redaction would withhold
// anything from content. It is the gate for physical evidence: a digest of a
// config file's secret values must not be published, but a value-shaped
// token (often a test fixture) in a source file must not block evidence on
// reads and edits of that file.
func (s *Server) configLeafWouldRedact(language, relPath, content string) bool {
	if content == "" || !s.redactConfigSecretsEnabled(relPath) || !isConfigLeafContent(language, relPath, content) {
		return false
	}
	_, hits := review.RedactConfigLeafFile(relPath, content)
	return hits > 0
}

func isConfigLeafContent(language, relPath, content string) bool {
	if review.IsConfigLeafLanguage(language) || review.IsConfigLeafPath(relPath) {
		return true
	}
	jsonLike := strings.EqualFold(language, "json") || strings.EqualFold(filepath.Ext(relPath), ".json")
	return jsonLike && secretredact.LooksLikeServiceAccountJSON(content)
}

// redactForRead is maybeRedactConfigLeaf for the read sinks that have no
// allow_secrets override: it returns the content to serve.
func (s *Server) redactForRead(language, relPath, content string) string {
	red, _ := s.maybeRedactConfigLeaf(language, relPath, false, content)
	return red
}

// maybeRedactNodeSource is maybeRedactConfigLeaf for source read from a graph
// node. A node that is itself secret data — a Kubernetes Secret's data entry
// (cfg::k8s_secret::…) — has every value withheld, since its source fragment
// shows neither a credential-named key nor the manifest's kind.
func (s *Server) maybeRedactNodeSource(n *graph.Node, allowSecrets bool, content string) (string, bool) {
	if n == nil {
		return content, false
	}
	red, did := s.maybeRedactConfigLeaf(n.Language, n.FilePath, allowSecrets, content)
	if allowSecrets || !isSecretDataNode(n) || !s.redactConfigSecretsEnabled(n.FilePath) {
		return red, did
	}
	if more, hits := secretredact.MappingValues(red); hits > 0 {
		return more, true
	}
	return red, did
}

// isSecretDataNode reports a node whose value is secret data by construction:
// the config keys the Kubernetes and HCL extractors emit for a Secret.
func isSecretDataNode(n *graph.Node) bool {
	return strings.HasPrefix(n.ID, "cfg::k8s_secret::")
}

// redactNodeForRead is redactForRead for source read from a graph node.
func (s *Server) redactNodeForRead(n *graph.Node, content string) string {
	red, _ := s.maybeRedactNodeSource(n, false, content)
	return red
}

// redactConfigSecretsEnabled reports whether config-leaf secret redaction is
// active. It is the operator's mcp.redact_config_secrets and defaults to on;
// a repository's own .gortex.yaml cannot turn it off, since the files it
// guards are that repository's.
func (s *Server) redactConfigSecretsEnabled(string) bool {
	return s.operatorRedactConfigSecrets == nil || *s.operatorRedactConfigSecrets
}
