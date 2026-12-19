//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/secretredact"
)

// TestRedactConfigNodeMeta: a config file's node keeps no credential value in
// its metadata, while settings and references under credential-named keys
// stay readable and source nodes are untouched.
func TestRedactConfigNodeMeta(t *testing.T) {
	for _, tc := range []struct {
		lang, path, name, sig string
		redacted              bool
	}{
		{"toml", "settings.toml", "api_key", `api_key = "TomlSecretValue123"`, true},
		{"properties", "app.properties", "db.password", "db.password=PropsSecretValue123", true},
		{"json", "service-account.json", "client_secret", `"client_secret": "JsonSecretValue123"`, true},
		{"yaml", "config.yaml", "secret", "secret: false", false},
		{"yaml", "config.yaml", "token", "token: ${API_TOKEN}", false},
		{"yaml", "config.yaml", "client_key", "client_key: /etc/ssl/private/client.key", false},
		{"yaml", "config.yaml", "password", "password: |", false},
		{"go", "main.go", "password", `password = "hunter2hunter2"`, false},
	} {
		n := &graph.Node{Language: tc.lang, FilePath: tc.path, Name: tc.name, Meta: map[string]any{"signature": tc.sig}}
		redactConfigNodeMeta(n)
		got := n.Meta["signature"].(string)
		if tc.redacted && got == tc.sig {
			t.Errorf("%s %s: value survived: %q", tc.path, tc.name, got)
		}
		if tc.redacted && !strings.Contains(got, secretredact.Placeholder) {
			t.Errorf("%s %s: expected a placeholder, got %q", tc.path, tc.name, got)
		}
		if !tc.redacted && got != tc.sig {
			t.Errorf("%s %s: non-secret was changed: %q -> %q", tc.path, tc.name, tc.sig, got)
		}
	}
}
