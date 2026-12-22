//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHandleReadFile_Redact(t *testing.T) {
	s := &Server{} // nil configManager → redaction enabled by default

	const secret = "token: ghp_0123456789abcdefghijklmnopqrstuvwxyz\n"

	// A config-leaf yaml: the secret value is withheld, the key survives.
	out, did := s.maybeRedactConfigLeaf("yaml", "config/app.yaml", false, secret)
	if !did {
		t.Fatalf("expected redaction of a config-leaf secret, got none: %q", out)
	}
	if strings.Contains(out, "ghp_0123456789abcdefghijklmnopqrstuvwxyz") {
		t.Errorf("secret value survived redaction: %q", out)
	}
	if !strings.Contains(out, "token:") {
		t.Errorf("benign key framing was dropped: %q", out)
	}

	// allow_secrets bypasses redaction entirely.
	if raw, did := s.maybeRedactConfigLeaf("yaml", "config/app.yaml", true, secret); did || raw != secret {
		t.Errorf("allow_secrets should serve verbatim: did=%v out=%q", did, raw)
	}

	// Source code keeps credential-named literals (config redaction is for
	// config files) but has high-precision token shapes withheld.
	const code = "apiKey := \"hunter2hunter2hunter\"\n"
	if got, did := s.maybeRedactConfigLeaf("go", "main.go", false, code); did || got != code {
		t.Errorf("source code without a credential shape should not be redacted: did=%v", did)
	}
	const token = "apiKey := \"ghp_0123456789abcdefghijklmnopqrstuvwxyz\"\n"
	if got, did := s.maybeRedactConfigLeaf("go", "main.go", false, token); !did || strings.Contains(got, "ghp_0123") {
		t.Errorf("a GitHub token in source must be withheld: did=%v out=%q", did, got)
	}
}

func TestHandleGetSymbolSource_Redact(t *testing.T) {
	s := &Server{} // nil configManager → redaction enabled by default

	// A config-leaf value served as a symbol's source (a populated .env key)
	// has its secret-shaped value withheld by default.
	const src = "stripe_key: sk-0123456789abcdefghij0123456789\n"
	out, did := s.maybeRedactConfigLeaf("dotenv", ".env", false, src)
	if !did {
		t.Fatalf("expected redaction of a config-leaf symbol value, got none: %q", out)
	}
	if strings.Contains(out, "sk-0123456789abcdefghij0123456789") {
		t.Errorf("secret value survived redaction: %q", out)
	}

	// allow_secrets serves the value verbatim.
	if raw, did := s.maybeRedactConfigLeaf("dotenv", ".env", true, src); did || raw != src {
		t.Errorf("allow_secrets should serve verbatim: did=%v out=%q", did, raw)
	}
}

func TestSmartContext_Redact(t *testing.T) {
	s := &Server{} // nil configManager → redaction enabled by default

	// smart_context always withholds config-leaf secrets from an embedded
	// source snippet (the manifest and flat embed paths both pass
	// allowSecrets=false — the explicit override lives on the read tools).
	const src = "db:\n  access_key: AKIAIOSFODNN7EXAMPLE\n"
	out, did := s.maybeRedactConfigLeaf("yaml", "deploy/secrets.yaml", false, src)
	if !did {
		t.Fatalf("smart_context should withhold a config-leaf secret, got none: %q", out)
	}
	if strings.Contains(out, "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("secret value survived redaction in smart_context: %q", out)
	}
	if !strings.Contains(out, "access_key:") {
		t.Errorf("benign key framing was dropped: %q", out)
	}
}

// TestMaybeRedactConfigLeaf_SecretNamedFiles covers the secret-named files a
// read sink serves (.env variants, credentials, keys) and credential keys that
// carry a prefix, which the read path previously returned verbatim.
func TestMaybeRedactConfigLeaf_SecretNamedFiles(t *testing.T) {
	s := &Server{}
	for _, tc := range []struct{ path, body, secret string }{
		{".env", "DB_PASSWORD=Sup3rS3cretValue\n", "Sup3rS3cretValue"},
		{".env.production", "GITHUB_TOKEN=ab12cd34ef56gh78\n", "ab12cd34ef56gh78"},
		{"deploy/credentials", "aws_secret_access_key = wJalrXUtnFEMI0K7\n", "wJalrXUtnFEMI0K7"},
		{"tls/server.pem", "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg\n-----END PRIVATE KEY-----\n", "MIIEvQIBADANBg"},
	} {
		out, did := s.maybeRedactConfigLeaf("", tc.path, false, tc.body)
		if !did || strings.Contains(out, tc.secret) {
			t.Errorf("%s: secret survived the read sink: did=%v out=%q", tc.path, did, out)
		}
	}
}

// TestRepoConfigCannotWaiveOperatorGates: a repository's own .gortex.yaml can
// turn off neither config-secret redaction nor the public-repository review
// gate; only the operator's config (threaded in through MultiRepoOptions) can.
func TestRepoConfigCannotWaiveOperatorGates(t *testing.T) {
	srv, _, dir := newSingleRepoServer(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gortex.yaml"),
		[]byte("mcp:\n  redact_config_secrets: false\nreview:\n  post:\n    allow_public: true\n"), 0o644))
	srv.configManager.LoadWorkspaceConfig("myrepo", dir)

	out, did := srv.maybeRedactConfigLeaf("dotenv", "myrepo/.env", false, "DB_PASSWORD=Sup3rS3cretValue\n")
	require.True(t, did, "repo config must not disable redaction: %q", out)
	require.False(t, srv.reviewAllowPublic("myrepo"), "repo config must not allow public posting")

	off := false
	srv.operatorRedactConfigSecrets = &off
	srv.operatorReviewAllowPublic = true
	_, did = srv.maybeRedactConfigLeaf("dotenv", "myrepo/.env", false, "DB_PASSWORD=Sup3rS3cretValue\n")
	require.False(t, did, "the operator may turn redaction off")
	require.True(t, srv.reviewAllowPublic("myrepo"))
}

// TestMaybeRedactConfigLeaf_URLPasswordsEverywhere: a DSN in Markdown or plain
// text is withheld like one in a config file; ordinary URLs are untouched.
func TestMaybeRedactConfigLeaf_URLPasswordsEverywhere(t *testing.T) {
	s := &Server{}
	for _, tc := range []struct{ lang, path, src, leak string }{
		{"markdown", "README.md", "DB: postgres://app:S3cr3tPw@db.internal:5432/app\n", "S3cr3tPw"},
		{"", "notes.txt", "redis://:hunter2@cache:6379\n", "hunter2"},
		{"markdown", "docs/a.md", "clone https://bot:xy@git.example.com/r.git\n", ":xy@"},
	} {
		got, did := s.maybeRedactConfigLeaf(tc.lang, tc.path, false, tc.src)
		if !did || strings.Contains(got, tc.leak) {
			t.Errorf("%s: DSN password survived: did=%v out=%q", tc.path, did, got)
		}
	}
	const plain = "see https://example.com:8443/docs, http://host:8080/x@y and https://github.com/zzet/gortex\n"
	if got, did := s.maybeRedactConfigLeaf("markdown", "README.md", false, plain); did || got != plain {
		t.Errorf("ordinary URLs must be untouched: did=%v out=%q", did, got)
	}
}
