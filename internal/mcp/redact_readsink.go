package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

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

// readableFile returns a file's whole text with its secrets withheld, for the
// callers that take lines out of it: once the line that marks a value as secret
// (BEGIN or END of a key, a YAML key, `kind: Secret`) is cut away, the value
// can't be recognised any more. It keeps the line count. In source code only
// private keys span lines; the rest is left to the redaction of the lines taken.
func (s *Server) readableFile(language, path string, allowSecrets bool, content string) string {
	if allowSecrets || content == "" || !s.redactConfigSecretsEnabled(path) {
		return content
	}
	if !isConfigLeafContent(language, path, content) {
		if strings.Contains(content, "PRIVATE KEY") && strings.Contains(content, "-----BEGIN") {
			content, _ = secretredact.Values(content)
		}
		return content
	}
	if last := s.lastReadable.Load(); last != nil && last.language == language && last.path == path && last.content == content {
		return last.readable
	}
	readable := content
	if secretredact.NeedsWholeFileRedaction(path, []byte(content), true) {
		readable = s.redactForRead(language, path, content)
	}
	if len(content) <= lastReadableMaxBytes {
		s.lastReadable.Store(&readableText{language: language, path: path, content: content, readable: readable})
	}
	return readable
}

// readableText is the last config file readableFile looked at: a request often
// asks for many symbols of one file.
type readableText struct{ language, path, content, readable string }

const lastReadableMaxBytes = 2 << 20

func isConfigLeafContent(language, relPath, content string) bool {
	if review.IsConfigLeafLanguage(language) || review.IsConfigLeafPath(relPath) {
		return true
	}
	// A JSON file gets the config redaction too: a credential-named key
	// (client_secret, api_key, …) holds a credential whether its value sits
	// on the key's line or the next one.
	return strings.EqualFold(language, "json") || strings.EqualFold(filepath.Ext(relPath), ".json")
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
	if !allowSecrets && s.redactConfigSecretsEnabled(n.FilePath) {
		if more, hit := s.redactNodeFileContext(n, red); hit {
			red, did = more, true
		}
	}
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

// nodeFileRedactionCache holds, per config-leaf file, how redaction changes
// it, keyed by its size and modification time.
type nodeFileRedactionEntry struct {
	size  int64
	mtime time.Time
	fr    fileRedaction
}

const nodeFileRedactionCacheMax = 256

// redactNodeFileContext withholds, in a config node's source fragment, every
// line whole-file redaction withholds. A fragment redacted on its own lacks the
// context a multi-line value needs — a value on the line after its key, a YAML
// block scalar, a list under a credential key — so such a value was served
// when the fragment, or the context a sink adds around the node, held it
// without its key. Lines are matched by text: a line identical to a withheld
// one is replaced wherever it appears. Only config-leaf and JSON files are
// read for this, once per change (cached by size and modification time), so
// source-code reads are unaffected.
func (s *Server) redactNodeFileContext(n *graph.Node, content string) (string, bool) {
	configFile := review.IsConfigLeafLanguage(n.Language) || review.IsConfigLeafPath(n.FilePath) ||
		strings.EqualFold(filepath.Ext(n.FilePath), ".json")
	if content == "" || n.FilePath == "" || !configFile {
		return content, false
	}
	ctx := context.Background()
	abs, err := s.resolveNodePath(ctx, n)
	if err != nil {
		return content, false
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return content, false
	}
	var fr fileRedaction
	if cached, ok := s.nodeFileRedactions.Load(abs); ok && cached.(nodeFileRedactionEntry).size == info.Size() && cached.(nodeFileRedactionEntry).mtime.Equal(info.ModTime()) {
		fr = cached.(nodeFileRedactionEntry).fr
	} else {
		raw, err := s.readFileWithinRepo(ctx, abs)
		if err != nil {
			return content, false
		}
		fr = s.computeFileRedaction(n.Language, n.FilePath, raw)
		if s.nodeFileRedactionCount.Add(1) > nodeFileRedactionCacheMax {
			s.nodeFileRedactions.Clear()
			s.nodeFileRedactionCount.Store(0)
		}
		s.nodeFileRedactions.Store(abs, nodeFileRedactionEntry{size: info.Size(), mtime: info.ModTime(), fr: fr})
	}
	if fr.all {
		return secretredact.Placeholder, true
	}
	hit := false
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSuffix(line, "\r")
		// Lines are matched by text, not by the node's line range: a sink
		// may serve context around the node (leading lines, a sibling),
		// and replacing a line identical to a withheld one only redacts
		// more.
		for ln, raw := range fr.raw {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			if trimmed == raw {
				lines[i] = fr.lines[ln]
				hit = true
				break
			}
		}
	}
	if !hit {
		return content, false
	}
	return strings.Join(lines, "\n"), true
}
