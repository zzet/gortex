package review

import (
	"strings"
	"testing"
)

func TestRedactSecrets_RemovesPlantedSecrets(t *testing.T) {
	cases := []struct {
		name   string
		secret string
		body   string
	}{
		{
			name:   "aws access key id",
			secret: "AKIA0123456789ABCDEF",
			body:   "This line leaks a credential: AKIA0123456789ABCDEF — move it to an env var.",
		},
		{
			name:   "aws secret assignment",
			secret: "wJalrXUtnFEMI0K7MDENGbPxRfiCYz4hk9Qm3n8p",
			body:   "aws_secret_key = wJalrXUtnFEMI0K7MDENGbPxRfiCYz4hk9Qm3n8p",
		},
		{
			name:   "github pat",
			secret: "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
			body:   "token leaked in the diff: ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
		},
		{
			name:   "openai key",
			secret: "sk-proj-abcdef0123456789ABCDEFXYZ",
			body:   "client = OpenAI(api_key=\"sk-proj-abcdef0123456789ABCDEFXYZ\")",
		},
		{
			name:   "password assignment",
			secret: "hunter2hunter2hunter",
			body:   "password = \"hunter2hunter2hunter\" should not be hard-coded.",
		},
		{
			name:   "bearer token",
			secret: "abcdef0123456789ABCDEF.token",
			body:   "Authorization: Bearer abcdef0123456789ABCDEF.token",
		},
		{
			name:   "pem private key block",
			secret: "MIIEpAIBAAKCAQEAabcdef",
			body: "Key embedded in body:\n" +
				"-----BEGIN RSA PRIVATE KEY-----\n" +
				"MIIEpAIBAAKCAQEAabcdef\n" +
				"-----END RSA PRIVATE KEY-----\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clean, hits := RedactSecrets(tc.body)
			if hits == 0 {
				t.Fatalf("expected at least one redaction, got 0 (body=%q)", tc.body)
			}
			if strings.Contains(clean, tc.secret) {
				t.Fatalf("secret %q still present after redaction: %q", tc.secret, clean)
			}
			if !strings.Contains(clean, redactPlaceholder) {
				t.Fatalf("expected placeholder %q in redacted body, got %q", redactPlaceholder, clean)
			}
		})
	}
}

func TestRedactSecrets_LeavesPlaceholdersAndCleanBody(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"plain prose", "This function returns nil without checking the error."},
		{"placeholder password", `password = "changeme"`},
		{"example token", "set token=your-token-here in the env"},
		{"todo secret", "secret = TODO_set_me_later"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clean, hits := RedactSecrets(tc.body)
			if hits != 0 {
				t.Fatalf("expected 0 redactions for clean body, got %d (clean=%q)", hits, clean)
			}
			if clean != tc.body {
				t.Fatalf("clean body was mutated: %q -> %q", tc.body, clean)
			}
		})
	}
}

func TestRedactSecrets_KeepsKeyFramingReadable(t *testing.T) {
	clean, hits := RedactSecrets(`api_key = "AKIA0123456789ABCDEF"`)
	if hits == 0 {
		t.Fatal("expected redaction")
	}
	if strings.Contains(clean, "AKIA0123456789ABCDEF") {
		t.Fatalf("secret still present: %q", clean)
	}
	// The key name stays readable so the reviewer knows what was redacted.
	if !strings.Contains(clean, "api_key") {
		t.Fatalf("expected key name to survive, got %q", clean)
	}
}

// TestRedactSecrets_AssignmentKeys pins which `key = value` forms the
// assignment matcher treats as credentials. A credential word that is one
// segment of a longer key (DB_PASSWORD, GITHUB_TOKEN, AWS_ACCESS_KEY_ID) is a
// credential; a value is only exempt as a placeholder when the whole value is
// one, not when it merely contains a marker such as "test".
func TestRedactSecrets_AssignmentKeys(t *testing.T) {
	redacted := []struct{ body, secret string }{
		{"DB_PASSWORD=Sup3rS3cretValue", "Sup3rS3cretValue"},
		{"MY_SECRET=q8Zr2Lm4Np6Vx0", "q8Zr2Lm4Np6Vx0"},
		{"GITHUB_TOKEN=ab12cd34ef56gh78", "ab12cd34ef56gh78"},
		{"export AWS_ACCESS_KEY=wJalrXUtnFEMI0K7", "wJalrXUtnFEMI0K7"},
		{"AWS_ACCESS_KEY_ID=Q7x9P2m4R8t6", "Q7x9P2m4R8t6"},
		{"STRIPE_SECRET: 'rk_live_51Hxyz0123'", "rk_live_51Hxyz0123"},
		{"FAKE_PROBE_TOKEN_B=probe-value-9182", "probe-value-9182"},
		{"app.db-password = h7Gk2Lq9Wz", "h7Gk2Lq9Wz"},
		{`"db_password": "h7Gk2Lq9Wz"`, "h7Gk2Lq9Wz"},
		{"  client_secret: 'h7Gk2Lq9Wz'", "h7Gk2Lq9Wz"},
		{"password = MyTestPass123", "MyTestPass123"},
		{"API_KEY=prod-demo-cluster-7731", "prod-demo-cluster-7731"},
		{"token: ABCnullDEF123", "ABCnullDEF123"},
		// camelCase keys (.npmrc, JSON, JS/TS objects).
		{"//registry.npmjs.org/:_authToken=npm_q8Zr2Lm4Np6Vx0", "npm_q8Zr2Lm4Np6Vx0"},
		{`"accessToken": "h7Gk2Lq9Wz"`, "h7Gk2Lq9Wz"},
		{"clientSecret: h7Gk2Lq9Wz", "h7Gk2Lq9Wz"},
		{"dbPassword=h7Gk2Lq9Wz", "h7Gk2Lq9Wz"},
		{"APIKey = h7Gk2Lq9Wz", "h7Gk2Lq9Wz"},
		// Config values that would read as code elsewhere are still data.
		{"DB_PASSWORD=aB3[kL9$mQ2x", "aB3[kL9$mQ2x"},
		{"DB_PASSWORD=Hunter(2024!x", "Hunter(2024!x"},
		{"DB_PASSWORD=my.pass.word", "my.pass.word"},
		{"secret=abcdef.ghijkl", "abcdef.ghijkl"},
		// A quoted value is a literal even when it looks like code.
		{`password = "config.value(1)"`, "config.value(1"},
		// Quoted values may contain spaces.
		{`password: "my pass phrase"`, "my pass phrase"},
		// In a config value ';' is data.
		{"DB_PASSWORD=ab;cd;ef;gh", "ab;cd;ef;gh"},
		{"DB_PASSWORD := hunter2xyz", "hunter2xyz"},
		// Vocabulary: whole-segment pass, pgpassword, numbered passwords,
		// encryption / signing keys.
		{"SMTP_PASS=q8Zr2Lm4Np", "q8Zr2Lm4Np"},
		{"PGPASSWORD=q8Zr2Lm4Np", "q8Zr2Lm4Np"},
		{"PASSWORD2=q8Zr2Lm4Np", "q8Zr2Lm4Np"},
		{"ENCRYPTION_KEY=q8Zr2Lm4Np", "q8Zr2Lm4Np"},
		{"signingKey: q8Zr2Lm4Np", "q8Zr2Lm4Np"},
		// URL userinfo with an empty user.
		{"redis://:s3cretpassw0rd@cache.internal:6379", "s3cretpassw0rd"},
		// A dotted value that is not a lower-case identifier path is data.
		{"DISCORD_TOKEN=MTEx.Gabc12.xyz789", "MTEx.Gabc12.xyz789"},
		// Credentials embedded in a URL (.git-credentials, remotes).
		{"https://alice:ghs_q8Zr2Lm4Np6Vx0@github.com", "ghs_q8Zr2Lm4Np6Vx0"},
	}
	for _, tc := range redacted {
		t.Run("redact/"+tc.body, func(t *testing.T) {
			clean, hits := RedactSecrets(tc.body)
			if hits == 0 || strings.Contains(clean, tc.secret) {
				t.Fatalf("secret %q survived: hits=%d out=%q", tc.secret, hits, clean)
			}
		})
	}

	untouched := []string{
		"TOKENIZER=sentencepiece",
		"tokens_total=1234567",
		"max_tokens = 4096000",
		"password := getPassword()",
		"PASSWORD_MIN_LENGTH=12",
		"TOKEN_URL=https://auth.internal/oauth/token",
		"SECRET_NAME=prod-db-credentials",
		"password = sample",
		"API_TOKEN: placeholder",
		"DB_PASSWORD=changeme",
		"API_KEY=your-api-key-here",
		"secret = TODO_set_me_later",
		"MY_TOKEN=<your token>",
		"token: xxxxxxxx",
		"password: '********'",
		"passwordless = enabled-for-all",
		"mysecretary = alice-smith",
		"tokenizerName = sentencepiece",
		"bypass = enabled-for-admins",
		"passthrough = forwarded-all",
		"PASS_COUNT=1234567",
		"KEY_PASSWORD_FILE=/run/secrets/key",
		// The separator may not span a line break.
		"password\nhunter2hunter2",
		"https://github.com/owner/repo.git",
	}
	for _, body := range untouched {
		t.Run("keep/"+body, func(t *testing.T) {
			if clean, hits := RedactSecrets(body); hits != 0 || clean != body {
				t.Fatalf("non-secret body was redacted: hits=%d out=%q", hits, clean)
			}
		})
	}
}

// TestRedactSecretsInCode covers the code-facing redactor used for review
// comments and source windows: an unquoted value that is a code expression is
// left readable, while literals are still redacted.
func TestRedactSecretsInCode(t *testing.T) {
	for _, body := range []string{
		"auth_token = get_token(request)",
		"access_token = response.json()['access_token']",
		"password = os.environ['DB_PASSWORD']",
		"self.token = self.config.token",
		"const apiKey = process.env.API_KEY;",
		"password:=getPassword()",
	} {
		if clean, hits := RedactSecretsInCode(body); hits != 0 || clean != body {
			t.Errorf("code expression was redacted: %q -> %q", body, clean)
		}
	}
	for _, tc := range []struct{ body, secret string }{
		{`password = "Sup3rS3cretValue"`, "Sup3rS3cretValue"},
		{"api_key = 'q8Zr2Lm4Np6Vx0'", "q8Zr2Lm4Np6Vx0"},
		{"DB_PASSWORD=Sup3rS3cretValue", "Sup3rS3cretValue"},
	} {
		if clean, hits := RedactSecretsInCode(tc.body); hits == 0 || strings.Contains(clean, tc.secret) {
			t.Errorf("literal secret survived: %q -> %q", tc.body, clean)
		}
	}
}
