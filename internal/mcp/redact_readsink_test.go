//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/artifacts"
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

// Tools that serve a few lines of a file must withhold a private key even when
// its BEGIN or END line is outside those lines, or is cut away by a line budget
// or by eliding bodies.
func TestSourceToolsWithholdCutPrivateKeys(t *testing.T) {
	repo := t.TempDir()
	key := "-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("inertFixtureKeyLine\n", 12) + "-----END RSA PRIVATE KEY-----"
	require.NoError(t, os.WriteFile(filepath.Join(repo, "keys.go"), []byte("package keys\n\nfunc before() int {\n\treturn 1\n}\n\nconst fixtureKey = `"+key+"`\n\nfunc after() int {\n\treturn 2\n}\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "conf.yaml"), []byte("db_password: inertFixture-01\nport: 8080\n"), 0o600))
	srv := newSymlinkTestServer(t, repo)
	read := func(args map[string]any, handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)) string {
		t.Helper()
		result := callHandler(t, handler, args)
		require.False(t, result.IsError, "%v: %s", args, toolText(result))
		return toolText(result)
	}
	for _, id := range []string{"keys.go::before", "keys.go::after", "keys.go::fixtureKey"} {
		for _, contextLines := range []int{0, 3, 6} {
			for _, maxLines := range []int{0, 2, 5} {
				for _, elideBodies := range []bool{false, true} {
					args := map[string]any{"id": id, "context_lines": contextLines, "max_lines": maxLines, "compress_bodies": elideBodies}
					require.NotContains(t, read(args, srv.handleGetSymbolSource), "inertFixture", "%v", args)
				}
			}
			args := map[string]any{"ids": id, "include_source": true, "context_lines": contextLines}
			require.NotContains(t, read(args, srv.handleBatchSymbols), "inertFixture", "%v", args)
		}
		read(map[string]any{"action": "goto", "id": id}, srv.handleNav)
		require.NotContains(t, read(map[string]any{"action": "read"}, srv.handleNav), "inertFixture", "nav read %s", id)
	}
	read(map[string]any{"action": "goto", "id": "conf.yaml::db_password"}, srv.handleNav)
	require.NotContains(t, read(map[string]any{"action": "read"}, srv.handleNav), "inertFixture")

	editing := read(map[string]any{"path": "keys.go", "compress_bodies": true}, srv.handleGetEditingContext)
	require.Contains(t, editing, "func after() int")
	require.Contains(t, editing, "secrets_withheld")
	require.NotContains(t, editing, "inertFixture")

	// Only blank lines of the key are in reach here; the answer says why.
	require.Contains(t, read(map[string]any{"id": "keys.go::after", "context_lines": 3}, srv.handleGetSymbolSource), "secrets_withheld")

	allowed := read(map[string]any{"id": "keys.go::after", "context_lines": 6, "allow_secrets": true}, srv.handleGetSymbolSource)
	require.Contains(t, allowed, "inertFixture", "allow_secrets serves the lines as they are")
}

// A tool that serves the lines around a symbol must know what the rest of the
// file says about them, whatever holds the text: a file on disk in UTF-8 or
// UTF-16, or an unsaved buffer that differs from it.
func TestSourceToolsWithholdValuesMarkedOutsideTheLines(t *testing.T) {
	const saved = "db_password: |\n  inertFixture-01\nport: 8080\n"
	utf16LE := func(text string) []byte {
		out := []byte{0xff, 0xfe}
		for _, r := range text {
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	}
	key := "package keys\n\nfunc key() string {\n\treturn `-----BEGIN RSA PRIVATE KEY-----\ninertFixtureKeyLine\n-----END RSA PRIVATE KEY-----`\n}\n"
	repo := t.TempDir()
	for name, body := range map[string][]byte{"plain.yaml": []byte(saved), "wide.yaml": utf16LE(saved), "wide.go": utf16LE(key)} {
		require.NoError(t, os.WriteFile(filepath.Join(repo, name), body, 0o600))
	}
	srv := newSymlinkTestServer(t, repo)
	read := func(ctx context.Context, handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error), args map[string]any) string {
		t.Helper()
		result, err := handler(ctx, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: args}})
		require.NoError(t, err)
		require.False(t, result.IsError, "%v: %s", args, toolText(result))
		return strings.ReplaceAll(toolText(result), "\\u0000", "")
	}
	for _, id := range []string{"plain.yaml::port", "wide.yaml::port"} {
		for _, args := range []map[string]any{{"id": id, "context_lines": 1}, {"id": id, "context_lines": 1, "max_lines": 1}} {
			require.NotContains(t, read(context.Background(), srv.handleGetSymbolSource, args), "inertFixture", "%v", args)
		}
		batch := read(context.Background(), srv.handleBatchSymbols, map[string]any{"ids": id, "include_source": true, "context_lines": 1})
		require.NotContains(t, batch, "inertFixture", id)
		require.Contains(t, batch, "secrets_withheld", id)
	}
	require.NotContains(t, read(context.Background(), srv.handleGetEditingContext, map[string]any{"path": "wide.go", "compress_bodies": true, "keep": "key"}), "inertFixture")
}

// JSON with comments is redacted like JSON: a line that holds only a value is
// withheld when the line above it names a secret.
func TestNodeSourceWithholdsValuesBelowTheirKeyInEveryJSONFile(t *testing.T) {
	names := []string{"plain.json", "comments.jsonc", "five.json5"}
	repo := t.TempDir()
	for _, name := range names {
		body := "{\n  \"client_secret\":\n    \"inertFixture-01\",\n  \"port\": 8080\n}\n"
		require.NoError(t, os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600))
	}
	srv := newSymlinkTestServer(t, repo)
	for _, name := range names {
		n := srv.graph.GetNode(name + "::port")
		require.NotNil(t, n, name)
		got, withheld := srv.maybeRedactNodeSource(n, false, "    \"inertFixture-01\",\n  \"port\": 8080")
		require.True(t, withheld, name)
		require.NotContains(t, got, "inertFixture", name)
		require.Contains(t, got, "8080", name)
	}
	list := make([]artifacts.Artifact, 0, len(names))
	for _, name := range names {
		list = append(list, artifacts.Artifact{ID: "artifact::" + name, Path: name})
	}
	srv.artifactsMu.Lock()
	srv.artifactList = list
	srv.artifactsMu.Unlock()
	srv.artifactsOnce.Do(func() {})
	for _, name := range names {
		text := toolText(callHandler(t, srv.handleGetArtifact, map[string]any{"id": "artifact::" + name}))
		require.Contains(t, text, "8080", name)
		require.NotContains(t, text, "inertFixture", name)
		text = toolText(callHandler(t, srv.handleSearchText, map[string]any{"query": "inertFixture", "path": name, "format": "json"}))
		require.NotContains(t, text, "inertFixture-01", name)
	}
}

// get_cfg shows the text of each statement.
func TestGetCFGWithholdsSecrets(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "login.go"), []byte("package login\n\nfunc login() string {\n\ttoken := \"ghp_inertFixture00000000000000000000000000\"\n\tkey := `-----BEGIN RSA PRIVATE KEY-----\ninertFixtureKeyLine\n-----END RSA PRIVATE KEY-----`\n\treturn token + key\n}\n"), 0o600))
	srv := newSymlinkTestServer(t, repo)
	for _, format := range []string{"json", "gcx", "toon"} {
		result := callHandler(t, srv.handleGetCFG, map[string]any{"id": "login.go::login", "format": format})
		require.False(t, result.IsError, toolText(result))
		require.Contains(t, toolText(result), "return token + key", format)
		require.NotContains(t, toolText(result), "inertFixture", format)
	}
}

// The source of a node goes into a prompt for the configured LLM.
func TestTemporalVerifySourceWithholdsSecrets(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "flow.go"), []byte("package flow\n\nfunc start() string {\n\treturn \"ghp_inertFixture00000000000000000000000000\"\n}\n"), 0o600))
	srv := newSymlinkTestServer(t, repo)
	source, ok := newServerSourceProvider(context.Background(), srv).NodeSource(srv.graph.GetNode("flow.go::start"))
	require.True(t, ok)
	require.Contains(t, source, "func start()")
	require.NotContains(t, source, "inertFixture")
}
