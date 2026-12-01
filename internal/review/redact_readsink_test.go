package review

import (
	"strings"
	"testing"
)

func TestIsConfigLeafLanguage(t *testing.T) {
	for _, lang := range []string{"yaml", "yml", "toml", "ini", "env", "dotenv", "properties", "YAML"} {
		if !IsConfigLeafLanguage(lang) {
			t.Errorf("IsConfigLeafLanguage(%q) = false, want true", lang)
		}
	}
	for _, lang := range []string{"go", "python", "markdown", "json", ""} {
		if IsConfigLeafLanguage(lang) {
			t.Errorf("IsConfigLeafLanguage(%q) = true, want false", lang)
		}
	}
}

func TestIsConfigLeafPath(t *testing.T) {
	for _, p := range []string{"config.yaml", "app.yml", "settings.toml", ".env", "db.ini", "app.properties", "deploy/values.yaml",
		".env.production", "svc/.env.local", ".envrc", "certs/server.pem", "tls/server.key", "credentials", "aws/credentials.json", "config/secrets.json",
		".npmrc", "home/.netrc", "_netrc", ".pypirc", ".git-credentials"} {
		if !IsConfigLeafPath(p) {
			t.Errorf("IsConfigLeafPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"main.go", "README.md", "data.json", "src/index.ts", "internal/secrets/secrets.go", "credentials.py", "src/.environment.ts"} {
		if IsConfigLeafPath(p) {
			t.Errorf("IsConfigLeafPath(%q) = true, want false", p)
		}
	}
}

func TestRedactConfigLeaf(t *testing.T) {
	// (a) a config-leaf body with a secret-shaped value has the value withheld
	// while the benign key framing survives.
	secret := "github_token: ghp_0123456789abcdefghijklmnopqrstuvwxyz\n"
	out, hits := RedactConfigLeaf(secret)
	if hits == 0 {
		t.Fatalf("RedactConfigLeaf withheld nothing for a secret-bearing body: %q", out)
	}
	if strings.Contains(out, "ghp_0123456789abcdefghijklmnopqrstuvwxyz") {
		t.Errorf("RedactConfigLeaf left the secret value in the output: %q", out)
	}
	if !strings.Contains(out, "github_token:") {
		t.Errorf("RedactConfigLeaf dropped the benign key framing: %q", out)
	}

	// (b) a benign config body is returned byte-identical with nothing withheld.
	benign := "port: 8080\nname: myapp\ndebug: true\n"
	gotBenign, benignHits := RedactConfigLeaf(benign)
	if benignHits != 0 || gotBenign != benign {
		t.Errorf("RedactConfigLeaf mutated benign config: hits=%d out=%q", benignHits, gotBenign)
	}

	// (c) an obvious placeholder value stays readable.
	placeholder := "password = changeme\n"
	gotPlaceholder, phHits := RedactConfigLeaf(placeholder)
	if phHits != 0 || gotPlaceholder != placeholder {
		t.Errorf("RedactConfigLeaf withheld a placeholder value: hits=%d out=%q", phHits, gotPlaceholder)
	}
}

func TestRedactConfigLeafFile_Netrc(t *testing.T) {
	body := "machine api.example.com\n  login alice\n  password h7Gk2Lq9Wz\nmachine x login bob password Q8zr2Lm4Np\n"
	out, hits := RedactConfigLeafFile(".netrc", body)
	if hits != 2 || strings.Contains(out, "h7Gk2Lq9Wz") || strings.Contains(out, "Q8zr2Lm4Np") {
		t.Fatalf("netrc passwords survived: hits=%d out=%q", hits, out)
	}
	if !strings.Contains(out, "login alice") {
		t.Fatalf("netrc framing was dropped: %q", out)
	}
	// The netrc form is only applied to netrc files: prose elsewhere keeps it.
	prose := "the password field must be filled in"
	if got, n := RedactConfigLeafFile("config.yaml", prose); n != 0 || got != prose {
		t.Fatalf("netrc form applied outside a netrc file: %q", got)
	}
}

// TestRedactConfigLeaf_ValuesThatLookLikeCode: a config value is data even
// when it would parse as code, so the config-leaf redactor never applies the
// code-expression exemption.
func TestRedactConfigLeaf_ValuesThatLookLikeCode(t *testing.T) {
	for _, tc := range []struct{ body, secret string }{
		{"DB_PASSWORD=aB3[kL9$mQ2x\n", "aB3[kL9$mQ2x"},
		{"DB_PASSWORD=Hunter(2024!x\n", "Hunter(2024!x"},
		{"DB_PASSWORD=my.pass.word\n", "my.pass.word"},
		{"secret=abcdef.ghijkl\n", "abcdef.ghijkl"},
	} {
		for _, redact := range []func(string) (string, int){RedactConfigLeaf, func(b string) (string, int) { return RedactConfigLeafFile(".env", b) }} {
			if out, hits := redact(tc.body); hits == 0 || strings.Contains(out, tc.secret) {
				t.Errorf("config value survived: %q -> %q", tc.body, out)
			}
		}
	}
}
