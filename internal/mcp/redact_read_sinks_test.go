//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// TestReadSinksWithholdConfigSecrets indexes a repository holding credential
// files of several formats and checks every tool that serves their content —
// file reads, symbol source, summaries, usages, text and symbol search,
// pattern examples, batch source, diff context, prefetch and the search-assist
// verifier body — returns none of the secret values.
func TestReadSinksWithholdConfigSecrets(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	files := map[string]string{
		"main.go":              "package main\n\nfunc main() { helper() }\n\nfunc helper() {}\n",
		".env":                 "DB_PASSWORD=EnvSecretValue123\nPLAIN=hello\n",
		"config/app.yaml":      "db:\n  password: YamlSecretValue123\n  host: localhost\n",
		"service-account.json": "{\n  \"type\": \"service_account\",\n  \"private_key\": \"-----BEGIN PRIVATE KEY-----\\nJsonPemBodyAAAA\\n-----END PRIVATE KEY-----\\n\",\n  \"client_secret\": \"JsonSecretValue123\"\n}\n",
		"id_rsa":               "-----BEGIN OPENSSH PRIVATE KEY-----\nIdRsaBodyAAAA\n-----END OPENSSH PRIVATE KEY-----\n",
		"terraform.tfvars":     "db_password = \"TfvarsSecretValue123\"\n",
		// A .tf module is a config file by its extension, so the lanes that
		// redact by path alone (text search) withhold its values too.
		"infra/main.tf":      "resource \"aws_iam_access_key\" \"k\" {\n  secret_key = \"TfMainSecretValue123\"\n}\n",
		"kube/config":        "users:\n- name: a\n  user:\n    token: KubeTokenValue123456\n",
		"settings.toml":      "api_key = \"TomlSecretValue123\"\n",
		"app.properties":     "db.password=PropsSecretValue123\n",
		"docker/config.json": "{\"auths\":{\"ghcr.io\":{\"auth\":\"RG9ja2VyQXV0aFZhbHVlMTIz\"}}}\n",
		"deploy/secret.yaml": "apiVersion: v1\nkind: Secret\ndata:\n  tls.crt: S3ViZURhdGFWYWx1ZTEyMw==\nstringData:\n  conn: postgres://u:UrlPassValue123@db/x\n",
		"config/multi.yaml":  "password: |\n  BlockSecretValue1\napi_key:\n  NextLineSecret1\napi_token:\n  - ListSecretValue1\napi_keys:\n  - PluralKeyValue1\nsecrets:\n  - PluralSecretValue1\nname: plain\n",
		"conf.json":          "{\n  \"client_secret\":\n    \"JsonNextLineSecret77\",\n  \"password\": {\"value\": \"SecretInObject1\"},\n  \"token\": {\"default\": \"SecretDefault1\"},\n  \"name\": \"x\"\n}\n",
		"api/openapi.json":   "{\n  \"components\": {\n    \"schemas\": {\n      \"Login\": {\n        \"properties\": {\n          \"password\": {\"type\": \"string\", \"format\": \"password\"},\n          \"token\": {\n            \"type\": \"string\",\n            \"$ref\": \"#/components/schemas/Token\"\n          }\n        }\n      }\n    }\n  }\n}\n",
	}
	for p, c := range files {
		abs := filepath.Join(dir, p)
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(c), 0o644))
	}
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		_ = cmd.Run()
	}
	git("init", "-b", "main")
	git("config", "user.email", "t@t")
	git("config", "user.name", "t")
	git("add", "-f", ".")
	git("commit", "-m", "base")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config/app.yaml"), []byte(files["config/app.yaml"]+"  token: YamlSecretValue456\n"), 0o644))

	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	_, err = idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()

	secrets := []string{"EnvSecretValue123", "YamlSecretValue123", "YamlSecretValue456", "JsonPemBodyAAAA", "JsonSecretValue123",
		"IdRsaBodyAAAA", "TfvarsSecretValue123", "TfMainSecretValue123", "KubeTokenValue123456", "TomlSecretValue123", "PropsSecretValue123",
		"RG9ja2VyQXV0aFZhbHVlMTIz", "S3ViZURhdGFWYWx1ZTEyMw", "UrlPassValue123",
		"BlockSecretValue1", "NextLineSecret1", "ListSecretValue1", "PluralKeyValue1", "PluralSecretValue1", "JsonNextLineSecret77",
		"SecretInObject1", "SecretDefault1"}
	leaks := func(text string) []string {
		var hit []string
		for _, sec := range secrets {
			if strings.Contains(text, sec) {
				hit = append(hit, sec)
			}
		}
		return hit
	}

	// Graph metadata (search signatures, parser signatures) must not carry
	// the values either.
	var ids []string
	for _, n := range g.AllNodes() {
		require.Empty(t, leaks(n.ID+"|"+n.Name+"|"+toString(n.Meta)), "node %s metadata", n.ID)
		if !strings.HasSuffix(n.FilePath, ".go") {
			ids = append(ids, n.ID)
		}
	}

	ctx := WithSessionCWD(context.Background(), dir)
	call := func(name string, args map[string]any) string {
		tool := srv.MCPServer().GetTool(name)
		require.NotNil(t, tool, name)
		res, err := tool.Handler(ctx, mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: name, Arguments: args}})
		require.NoError(t, err)
		var sb strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(mcplib.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		return sb.String()
	}
	check := func(label, name string, args map[string]any) {
		t.Helper()
		require.Empty(t, leaks(call(name, args)), label)
	}
	for p := range files {
		check("read_file "+p, "read_file", map[string]any{"path": p})
		check("get_file_summary "+p, "get_file_summary", map[string]any{"path": p})
	}
	for _, q := range []string{"SecretValue", "password", "PRIVATE KEY", "token", "secret_key"} {
		check("search_text "+q, "search_text", map[string]any{"query": q})
		check("search_text regex "+q, "search_text", map[string]any{"query": q + ".*", "regex": true})
		check("search_symbols "+q, "search_symbols", map[string]any{"query": q, "assist": "off"})
	}
	for _, id := range ids {
		check("get_symbol_source "+id, "get_symbol_source", map[string]any{"id": id})
		check("find_usages "+id, "find_usages", map[string]any{"id": id})
		check("suggest_pattern "+id, "suggest_pattern", map[string]any{"id": id})
	}
	// A withheld value must not be confirmable through the match itself: a
	// query that only matches the secret (a literal prefix, a regex probing
	// it character by character) returns no row for the redacted line.
	for label, args := range map[string]map[string]any{
		"literal prefix":   {"query": "EnvSecretVal"},
		"regex probe":      {"query": "DB_PASSWORD=Env[S]ecret", "regexp": true},
		"regex probe yaml": {"query": "password: Yaml[A-Z]", "regexp": true},
	} {
		out := call("search_text", args)
		require.NotContains(t, out, ".env", "search_text %s confirmed a withheld value", label)
		require.NotContains(t, out, "config/app.yaml", "search_text %s confirmed a withheld value", label)
	}
	require.Contains(t, call("search_text", map[string]any{"query": "DB_PASSWORD"}), ".env",
		"a query that still matches the redacted line keeps its row")
	// Structure under a credential key (a schema / OpenAPI property
	// definition) is not a secret and stays readable.
	schema := call("read_file", map[string]any{"path": "api/openapi.json"})
	require.Contains(t, schema, `\"password\": {\"type\": \"string\", \"format\": \"password\"}`, schema)
	require.NotContains(t, schema, "«redacted»", schema)
	require.Contains(t, schema, `#/components/schemas/Token`, schema)
	// Values spanning lines (a block scalar, a value on the line after its
	// key, a list under a credential key) are withheld by file reads, and
	// text search must not serve or confirm them either.
	for _, sec := range []string{"BlockSecretValue1", "NextLineSecret1", "ListSecretValue1"} {
		require.NotContains(t, call("read_file", map[string]any{"path": "config/multi.yaml"}), sec)
		require.NotContains(t, call("search_text", map[string]any{"query": sec[:len(sec)-1], "format": "json"}), sec)
	}
	// Differential probes: a right and a wrong guess at the withheld value
	// must produce byte-identical answers — rows, counts, the limit cut and
	// the truncation stamp.
	for label, pair := range map[string][2]map[string]any{
		"regex alternation matching the placeholder": {
			{"query": "DB_PASSWORD=(EnvS|[^A-Za-z0-9])", "regexp": true, "format": "json"},
			{"query": "DB_PASSWORD=(EnvX|[^A-Za-z0-9])", "regexp": true, "format": "json"},
		},
		"truncation stamp at limit 1": {
			{"query": "DB_PASSWORD=Env[S]", "regexp": true, "limit": 1, "format": "json"},
			{"query": "DB_PASSWORD=Env[X]", "regexp": true, "limit": 1, "format": "json"},
		},
		"result slot consumption": {
			{"query": "DB_PASSWORD=Env[S]|PLAIN=hello|host: localhost|func helper", "regexp": true, "limit": 1, "format": "json"},
			{"query": "DB_PASSWORD=Env[X]|PLAIN=hello|host: localhost|func helper", "regexp": true, "limit": 1, "format": "json"},
		},
		"block scalar value": {
			{"query": "BlockSecretValue[1]", "regexp": true, "format": "json"},
			{"query": "BlockSecretValue[9]", "regexp": true, "format": "json"},
		},
		"value on the line after its key": {
			{"query": "NextLineSecret[1]", "regexp": true, "format": "json"},
			{"query": "NextLineSecret[9]", "regexp": true, "format": "json"},
		},
		"list item under a credential key": {
			{"query": "ListSecretValue1", "format": "json"},
			{"query": "ListSecretValue9", "format": "json"},
		},
		"literal containing the placeholder word": {
			{"query": "redacted", "format": "json"},
			{"query": "redactex", "format": "json"},
		},
	} {
		right, wrong := pair[0], pair[1]
		require.Equal(t, stripQuery(call("search_text", wrong)), stripQuery(call("search_text", right)), "search_text %s", label)
	}
	for label, pair := range map[string][2]map[string]any{
		"env value":    {{"use_site": "DB_PASSWORD=Env[S]", "regex": true, "format": "json"}, {"use_site": "DB_PASSWORD=Env[X]", "regex": true, "format": "json"}},
		"yaml value":   {{"use_site": "password: Yaml[S]", "regex": true, "format": "json"}, {"use_site": "password: Yaml[X]", "regex": true, "format": "json"}},
		"block scalar": {{"use_site": "BlockSecretValue[1]", "regex": true, "format": "json"}, {"use_site": "BlockSecretValue[9]", "regex": true, "format": "json"}},
		"list item":    {{"use_site": "ListSecretValue1", "format": "json"}, {"use_site": "ListSecretValue9", "format": "json"}},
	} {
		right, wrong := pair[0], pair[1]
		require.Equal(t, stripQuery(call("find_declaration", wrong)), stripQuery(call("find_declaration", right)), "find_declaration %s", label)
	}
	// Only the already-redacted fixture line is suppressed. A safe anchor
	// also needs every captured span to be safe.
	targets := []astquery.Target{{AbsPath: filepath.Join(dir, ".env"), GraphPath: ".env"}}
	hash := blake3.Sum256([]byte(files[".env"]))
	filter := srv.astRedactionFilter(ctx, targets)
	clean := astquery.Match{File: ".env", Line: 2, EndLine: 2, SourceHash: hash}
	require.True(t, filter(&clean), "a match on a clean line is kept")
	sensitive := astquery.Match{File: ".env", Line: 1, EndLine: 1, SourceHash: hash, Text: "inert matched snippet"}
	require.False(t, filter(&sensitive), "a match on the redacted line is withheld")
	withCapture := clean
	withCapture.CaptureSpans = []astquery.LineSpan{{Start: 1, End: 1}, {Start: 2, End: 2}}
	require.False(t, filter(&withCapture), "all non-anchor capture spans must be safe")
	stale := clean
	stale.SourceHash = blake3.Sum256([]byte("unrelated synthetic bytes"))
	require.False(t, filter(&stale), "a different source version cannot authorize disclosure")

	findingText := srv.astFindingText(ctx, targets)
	require.Equal(t, "«redacted»", findingText(sensitive), "a finding keeps its row without sensitive source")
	clean.Text = "inert matched snippet"
	require.Equal(t, clean.Text, findingText(clean))
	require.Equal(t, "«redacted»", findingText(stale), "unbound source is withheld")
	// .env now holds env-var contract nodes, so the file can appear in fuzzy
	// results; a right and a wrong guess at the value must return the same rows.
	symbolRows := func(q string) string {
		out := stripQuery(call("search_symbols", map[string]any{"query": q, "assist": "off"}))
		return regexp.MustCompile(`"next_cursor":"[^"]*",?`).ReplaceAllString(out, "")
	}
	require.Equal(t, symbolRows("EnvSecretValue999"), symbolRows("EnvSecretValue123"),
		"the search_symbols content fallback must not confirm a withheld value")
	check("batch_symbols", "batch_symbols", map[string]any{"ids": strings.Join(ids, ","), "include_source": true})
	check("diff_context", "diff_context", map[string]any{"include_source": true})
	check("prefetch_context", "prefetch_context", map[string]any{"task": "change db password", "include_source": true})
	check("smart_context", "smart_context", map[string]any{"task": "change the api key and password config", "include_source": true})
	for _, id := range ids {
		if n := g.GetNode(id); n != nil {
			require.Empty(t, leaks(extractBodyForVerify(ctx, srv, n)), "search-assist verify body for %s", id)
		}
	}
	// get_artifact serves a declared artifact's bytes through the same sink.
	require.Empty(t, leaks(srv.redactForRead("", "deploy/secret.yaml", files["deploy/secret.yaml"])))
}

// stripQuery removes the echoed query / use_site and the once-per-session
// rider so two probe answers compare on their results alone.
func stripQuery(text string) string {
	if i := strings.Index(text, "(Session note:"); i >= 0 {
		text = text[:i]
	}
	return regexp.MustCompile(`"(query|use_site)":"(\\.|[^"\\])*"`).ReplaceAllString(text, "")
}

func toString(m map[string]any) string {
	var sb strings.Builder
	for k, v := range m {
		sb.WriteString(k)
		sb.WriteString("=")
		if s, ok := v.(string); ok {
			sb.WriteString(s)
		}
		sb.WriteString(";")
	}
	return sb.String()
}
