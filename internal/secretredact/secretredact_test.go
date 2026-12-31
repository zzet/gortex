package secretredact

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestConfigLeafRedactsCredentialForms covers the credential formats a config
// file read must withhold: provider token shapes, key blocks, tool credential
// files, connection strings, header values, extended key vocabulary, values
// spread over following lines, quoting forms, and placeholder look-alikes.
func TestConfigLeafRedactsCredentialForms(t *testing.T) {
	cases := []struct{ name, path, body, secret string }{
		{"stripe sk_live", ".env", "STRIPE=sk_live_51H8abcdEFGHijklMNOPqrstuv\n", "sk_live_51H8abcdEFGHijklMNOPqrstuv"},
		{"stripe rk_live", ".env", "STRIPE_R=rk_live_51H8abcdEFGHijklMNOPqrstuv\n", "rk_live_51H8"},
		{"slack webhook", "c.yaml", "hook: https://hooks.slack.com/services/T00000000/B00000000/XXXXXXXXXXXXXXXXXXXXXXXX\n", "XXXXXXXXXXXXXXXXXXXXXXXX"},
		{"slack xoxe", ".env", "S=xoxe-1-abcdefghijklmnop\n", "xoxe-1-abcdefghijklmnop"},
		{"gitlab pat", ".env", "GL=glpat-abcdefghij0123456789\n", "glpat-abcdefghij0123456789"},
		{"npm token value", ".env", "N=npm_abcdefghijklmnopqrstuvwxyz0123456789\n", "npm_abcdefghij"},
		{"sendgrid", ".env", "SG=SG.abcdefghijklmnopqrstuv.abcdefghijklmnopqrstuvwxyz0123456789abcdefg\n", "SG.abcdefghij"},
		{"pgp block", "k.pem", "-----BEGIN PGP PRIVATE KEY BLOCK-----\nPgpBodyAAAA\n-----END PGP PRIVATE KEY BLOCK-----\n", "PgpBodyAAAA"},
		{"bare key file no armor", "tls/server.key", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7\n", "MIIEvQIBADANBg"},
		{"id_rsa unarmored", "home/.ssh/id_ed25519", "b3BlbnNzaC1rZXktdjEAAAAABG5vbmU\n", "b3BlbnNzaC1rZXkt"},
		{"putty ppk", "id.ppk", "PuTTY-User-Key-File-2: ssh-rsa\nPrivate-Lines: 1\nAAAAPuttyBodyAAAA\nPrivate-MAC: ab\n", "AAAAPuttyBodyAAAA"},
		{"docker auth", "config.yaml", "auths:\n  ghcr.io:\n    auth: RG9ja2VyQXV0aFZhbHVlMTIz\n", "RG9ja2VyQXV0aFZhbHVlMTIz"},
		{"kube client-key-data", "kube.yaml", "users:\n- user:\n    client-key-data: LS0tLS1CRUdJTiBSU0EgUFJJVkFURSBLRVk\n", "LS0tLS1CRUdJTiBSU0Eg"},
		{"k8s secret data", "secret.yaml", "kind: Secret\ndata:\n  db: c3VwZXJzZWNyZXR2YWx1ZQ==\nstringData:\n  conn: plain-text-value-123\n", "c3VwZXJzZWNyZXR2YWx1ZQ"},
		{"k8s secret with CRLF", "secret.yaml", "kind: Secret\r\ndata:\r\n  tls.crt: S3ViZURhdGFWYWx1ZQ==\r\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret with a comment", "secret.yaml", "kind: Secret # for the demo\ndata: # base64\n  tls.crt: S3ViZURhdGFWYWx1ZQ==\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret, quoted kind", "secret.yaml", "\"kind\": \"Secret\"\ndata:\n  tls.crt: S3ViZURhdGFWYWx1ZQ==\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret in a list", "secrets.yaml", "kind: List\nitems:\n  - apiVersion: v1\n    kind: Secret\n    data:\n      tls.crt: S3ViZURhdGFWYWx1ZQ==\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret in a list, data first", "secrets.yaml", "kind: List\nitems:\n- data:\n    tls.crt: S3ViZURhdGFWYWx1ZQ==\n  kind: Secret\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret in a list, wide marker", "secrets.yaml", "kind: List\nitems:\n-   kind: Secret\n    data:\n      tls.crt: S3ViZURhdGFWYWx1ZQ==\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret in a list, template lines", "secrets.yaml", "items:\n  - kind: Secret\n{{- if .Values.tls }}\n    data:\n{{- end }}\n      tls.crt: S3ViZURhdGFWYWx1ZQ==\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret, data on one line", "secret.yaml", "kind: Secret\nstringData: {tls.crt: S3ViZURhdGFWYWx1ZQ==}\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret, data with an anchor", "secret.yaml", "kind: Secret\ndata: &d\n  tls.crt: S3ViZURhdGFWYWx1ZQ==\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret, literal in a template action", "secret.yaml", "kind: Secret\ndata:\n  tls.crt: |\n    {{ \"S3ViZURhdGFWYWx1ZQ==\" }}\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret as JSON, brace on the next line", "secret.json", "{\n  \"kind\": \"Secret\",\n  \"data\":\n  {\n    \"tls.crt\": \"S3ViZURhdGFWYWx1ZQ==\"\n  }\n}\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret as JSON, data on one line", "secret.json", "{\n  \"kind\": \"Secret\",\n  \"data\": {\"tls.crt\": \"S3ViZURhdGFWYWx1ZQ==\"}\n}\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret as JSON, data begun on the line", "secret.json", "{\n  \"kind\": \"Secret\",\n  \"data\": {\"a\": \"b\",\n    \"tls.crt\": \"S3ViZURhdGFWYWx1ZQ==\"}\n}\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret as JSON", "secret.json", "{\n  \"apiVersion\": \"v1\",\n  \"kind\": \"Secret\",\n  \"data\": {\n    \"tls.crt\": \"S3ViZURhdGFWYWx1ZQ==\"\n  }\n}\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret stringData", "secret.yaml", "kind: Secret\nstringData:\n  conn: plain-text-value-123\n", "plain-text-value-123"},
		{"k8s secret beside a config map", "all.yaml", "kind: ConfigMap\ndata:\n  color: blue\n---\nkind: Secret\ndata:\n  tls.crt: S3ViZURhdGFWYWx1ZQ==\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s secret or config map by template", "all.yaml", "{{- if .Values.hide }}\nkind: Secret\n{{- else }}\nkind: ConfigMap\n{{- end }}\ndata:\n  tls.crt: S3ViZURhdGFWYWx1ZQ==\n", "S3ViZURhdGFWYWx1ZQ"},
		{"k8s kind from a template", "all.yaml", "kind: Secret\n---\nkind: {{ .Values.kind }}\ndata:\n  tls.crt: S3ViZURhdGFWYWx1ZQ==\n", "S3ViZURhdGFWYWx1ZQ"},
		{"basic auth header", "c.yaml", "headers:\n  Authorization: Basic dXNlcjpwYXNzd29yZDEyMw==\n", "dXNlcjpwYXNzd29yZDEyMw"},
		{"passphrase", ".env", "SSH_PASSPHRASE=CorrectHorseBattery\n", "CorrectHorseBattery"},
		{"pwd", ".env", "DB_PWD=CorrectHorseBattery\n", "CorrectHorseBattery"},
		{"auth", ".env", "REDIS_AUTH=CorrectHorseBattery\n", "CorrectHorseBattery"},
		{"credentials", ".env", "GOOGLE_CREDENTIALS=CorrectHorseBattery\n", "CorrectHorseBattery"},
		{"master key", ".env", "RAILS_MASTER_KEY=0123456789abcdef0123456789abcdef\n", "0123456789abcdef0123456789abcdef"},
		{"hmac key", ".env", "HMAC_KEY=0123456789abcdef0123456789abcdef\n", "0123456789abcdef0123456789abcdef"},
		{"client key", ".env", "CLIENT_KEY=0123456789abcdef0123456789abcdef\n", "0123456789abcdef0123456789abcdef"},
		{"dsn key userinfo", ".env", "SENTRY_DSN=https://0123456789abcdef0123456789abcdef@o1.ingest.sentry.io/1\n", "0123456789abcdef0123456789abcdef"},
		{"azure conn string", ".env", "AZURE_STORAGE=DefaultEndpointsProtocol=https;AccountName=x;AccountKey=AzureKeyValue1234567890==;EndpointSuffix=core.windows.net\n", "AzureKeyValue1234567890"},
		{"yaml next-line value", "c.yaml", "password:\n  NextLineSecret123\n", "NextLineSecret123"},
		{"yaml block scalar", "c.yaml", "password: |\n  BlockScalarSecret123\n", "BlockScalarSecret123"},
		{"yaml list under credential", "c.yaml", "token:\n  - ListTokenSecret123\n", "ListTokenSecret123"},
		{"value with spaces", ".env", "DB_PASSWORD=correct horse battery staple\n", "battery staple"},
		{"json multi-line", "c.json", "{\"password\":\n  \"JsonNextLine123\"}\n", "JsonNextLine123"},
		{"placeholder-prefixed real", ".env", "DB_PASSWORD=example-But-Real-Pass-123\n", "example-But-Real-Pass-123"},
		{"your- prefixed real", ".env", "API_TOKEN=your-company-prod-token-8472\n", "your-company-prod-token-8472"},
		{"angle-prefixed", ".env", "DB_PASSWORD=<Tr0ub4dor&3>\n", "Tr0ub4dor"},
		{"htpasswd", ".htpasswd", "admin:$apr1$abcdefgh$ijklmnopqrstuvwxyz0123\n", "$apr1$abcdefgh"},
		{"pgpass", ".pgpass", "db.example.com:5432:app:appuser:PgPassSecret123\n", "PgPassSecret123"},
		{"netrc multiline", ".netrc", "machine github.com\n  login u\n  password\n  NetrcSecret456\n", "NetrcSecret456"},
		{"url short pass", ".env", "DATABASE_URL=postgres://u:ab12@db/x\n", "ab12@"},
		{"url pass with slash", ".env", "DATABASE_URL=postgres://u:ab/cdefgh12@db/x\n", "cdefgh12"},
		{"tfstate", "terraform.tfstate", "{\"outputs\":{\"db_password\":{\"value\":\"TfStateSecret123\",\"sensitive\":true}}}", "TfStateSecret123"},
		{"toml triple", "c.toml", "password = \"\"\"TomlTriple123\"\"\"\n", "TomlTriple123"},
		{"backslash-escaped quote", "c.yaml", "password: \"abc\\\"EscSecret123\"\n", "EscSecret123"},
		{"value with apostrophe", "c.yaml", "password: \"it's-ApoSecret123\"\n", "ApoSecret123"},
		{"value with comma", ".env", "DB_PASSWORD=abc,CommaSecret123\n", "CommaSecret123"},
		{"value with paren", ".env", "DB_PASSWORD=abc)ParenSecret123\n", "ParenSecret123"},
		{"hcl tfvars", "terraform.tfvars", "db_password = \"TfvarsSecretValue123\"\n", "TfvarsSecretValue123"},
		// Final review: tighter exemptions.
		{"slash-leading base64", ".env", "AWS_SECRET_ACCESS_KEY=/Jalr/XUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY\n", "XUtnFEMI"},
		{"slash in unknown root", "c.yaml", "secret: /abc123XYZ/def456\n", "abc123XYZ"},
		{"lower-case dollar value", "c.yaml", "password: $uperSecret1\n", "uperSecret1"},
		{"name-shaped value", ".env", "DB_PASSWORD=MyDogsName\n", "MyDogsName"},
		{"id-shaped value", ".env", "API_TOKEN=prod-service-id\n", "prod-service-id"},
		{"identifier value under credential key", "c.yaml", "session_key: user_session_id\n", "user_session_id"},
		{"unquoted sentence", "c.yaml", "forgot_password: Forgot your password?\n", "Forgot your"},
		{"quoted sentence in dotenv", ".env", "SECRET_PHRASE=\"Correct horse battery staple.\"\n", "Correct horse"},
		{"quoted sentence in *.env", "deploy/prod.env", "SECRET_PHRASE=\"Correct horse battery staple.\"\n", "Correct horse"},
		{"slack xoxs", "c.yaml", "S: xoxs-1234567890-abcdefghij\n", "xoxs-1234567890"},
		// A kept unquoted value runs to the end of the line; a pair after it
		// is still checked.
		{"pair after a kept flag", "config.json", `{"auth": true , "password": "hunter2Secret9"}` + "\n", "hunter2Secret9"},
		{"pair after a kept reference", "c.yaml", "creds: {token: ${TOKEN} , password: hunter2Secret9}\n", "hunter2Secret9"},
		{"pair after a kept value in a credential object", "config.json", `{"password": {"default": ${X} , "value": "hunter2Secret9"}}` + "\n", "hunter2Secret9"},
		{"flag after a kept flag", "c.yaml", "run: deploy --auth=true --password=hunter2Secret9\n", "hunter2Secret9"},
		{"flag after a withheld flag", "c.yaml", "run: deploy --token=abcdef123456 --password=hunter2Secret9\n", "hunter2Secret9"},
		{"pair after several non-credential pairs", "config.json", `{"auth": true , "max_tokens": 1, "max_tokens": 2, "max_tokens": 3, "max_tokens": 4, "password": "hunter2Secret9"}` + "\n", "hunter2Secret9"},
		{"pair after a code-shaped := value", "c.mk", "token := getToken(r); password := \"hunter2Secret9\"\n", "hunter2Secret9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, hits := ConfigLeaf(c.path, c.body)
			if hits == 0 || strings.Contains(out, c.secret) {
				t.Fatalf("secret %q survived: hits=%d out=%q", c.secret, hits, out)
			}
		})
	}
}

// TestConfigLeafKeepsNonSecrets pins the false-positive side of the extended
// vocabulary and the placeholder rules.
func TestConfigLeafKeepsNonSecrets(t *testing.T) {
	for _, body := range []string{
		"AUTH_PROVIDER=google-workspace\n",
		"auth_mode=oauth2-pkce\n",
		"PWD=/home/user/project\n",
		"monkey = banana-split\n",
		"keyboard_layout = us-intl\n",
		"KEY_ID=key-identifier-01\n",
		"primary_key = user_uuid_col\n",
		"sort_key=created_at_desc\n",
		"foreign_key: users.id_column\n",
		"client_key_path=/etc/ssl/client.key\n",
		"remote = ssh://git@github.com/o/r.git\n",
		"homepage = https://user@example.com/\n",
		"DB_PASSWORD=your-password-here\n",
		"API_TOKEN=<your api token>\n",
		"SECRET_KEY=CHANGEME\n",
		"password:\n  # set via env\n",
		"secrets:\n  - name: db\n    key: password\n",
		"kind: ConfigMap\ndata:\n  color: blue-green-teal\n",
		"kind: Secret\ndata: {}\n",
		"kind: ConfigMap\ndata:\n  color: blue-green-teal\n---\nkind: Secret\ndata: {}\n--- # colors\r\ndata:\r\n  color: blue-green-teal\r\nkind: \"ConfigMap\"\r\n",
		"kind: Secret\ndata: {{ .Values.data }}\n",
		"kind: List\nitems:\n  - kind: Secret\n    metadata:\n      name: demo\n  - kind: ConfigMap\n    data:\n      color: blue-green-teal\n",
		"{\n  \"schema\": {\n    \"properties\": {\n      \"data\": {\n        \"description\": \"the entries\"\n      }\n    },\n    \"x-kubernetes-group-version-kind\": [\n      {\n        \"kind\": \"Secret\",\n        \"version\": \"v1\"\n      }\n    ]\n  }\n}\n",
		// References to a secret held elsewhere.
		"GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}\n",
		"password: ${DB_PASSWORD}\n",
		"run: npm publish --token=${{ secrets.NPM_TOKEN }} --access public\n",
		"ENV API_KEY=$API_KEY\n",
		"token: {{ .Values.token }}\n",
		"db_password = %(db_password)s\n",
		// Settings, paths, identifiers and human text under credential keys.
		"password: Password\n",
		"forgot_password: \"Forgot your password?\"\n",
		"basic_auth: enabled\n",
		"credentials: include\n",
		"auth: required\n",
		"client_key: /etc/ssl/private/client.key\n",
		"api_key_id: a1b2c3d4e5f6\n",
		"secret_name: prod-db-credentials\n",
		"tls_key: ./certs/server.key\n",
		"ssh_key: ~/.ssh/id_ed25519\n",
		"secret_file_location: /srv/app/secret.txt\n",
		"token: ${API_TOKEN}\n",
		"password: $DB_PASSWORD\n",
		"secret_key_ref: mysecretname\n",
		"data:\n  DATABASE_HOST: postgresservice\n  LOG: info\n",
		"data:\n  config: c2VydmljZTogd2Vi\n",
		"{\"auth\": true , \"region\": \"us-east-1\"}\n",
	} {
		if out, hits := ConfigLeaf("c.yaml", body); hits != 0 || out != body {
			t.Errorf("non-secret was redacted: %q -> %q", body, out)
		}
	}
}

func TestIsSecretNamedPath(t *testing.T) {
	for _, p := range []string{
		"id_rsa", "home/.ssh/id_ed25519", "home/.ssh/id_dsa", "k.ppk", "prod.tfvars", "terraform.tfstate",
		"terraform.tfstate.backup", "home/.kube/config", "deploy/kube/config", "kubeconfig", ".htpasswd", ".pgpass", ".my.cnf", "home/.aws/config",
		"home/.aws/credentials", ".vault-token", ".terraformrc", ".dockercfg", "home/.docker/config.json", "settings.xml",
		"nuget.config", "appsettings.Production.json", "client_secret_123.apps.googleusercontent.com.json",
		"gcp-service-account.json",
		// HCL / Terraform sources are config files by extension too, so a
		// lane that knows only the path redacts them like a read does.
		"infra/main.tf", "modules/db/variables.tf", "main.tofu", "deploy/Kustomization",
	} {
		if !IsConfigLeafPath(p) {
			t.Errorf("IsConfigLeafPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"id_rsa.pub", "main.go", "package.json", "docs/config.md", "kube/config.go", "docs/guide.asc", "docs/tf.md"} {
		if IsConfigLeafPath(p) {
			t.Errorf("IsConfigLeafPath(%q) = true, want false", p)
		}
	}
}

// TestValuesIsHighPrecisionOnly: the always-on value patterns do not touch
// ordinary source.
func TestValuesIsHighPrecisionOnly(t *testing.T) {
	src := "func f() string {\n\tpassword := getPassword()\n\treturn \"postgres://u:p@localhost/db\"\n}\n"
	if out, hits := Values(src); hits != 0 || out != src {
		t.Fatalf("source was redacted: %q", out)
	}
	if _, hits := Values("key := \"ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789\""); hits == 0 {
		t.Fatal("a GitHub token in source must be withheld")
	}
}

// TestValuesSourcePrecision: in source files only high-precision shapes are
// withheld; sample JWTs, Bearer prose, Google browser keys, AWS documentation
// ids and CSS that starts with sk- are left alone.
func TestValuesSourcePrecision(t *testing.T) {
	for _, src := range []string{
		"// uses Bearer authentication for all requests",
		"securitySchemes:\n  bearerAuth:\n    type: http\n    scheme: bearer\n    bearerFormat: JWT",
		"the standard-bearer organizations of the field",
		`req.Header.Set("Authorization", "Bearer "+token)`,
		`curl -H "Authorization: Bearer YOUR_ACCESS_TOKEN" https://api`,
		".sk-cube-grid-scale-delay-animation { }",
		"@keyframes sk-circle-fade-delay-keyframes {",
		`const tok = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"`,
		`apiKey: "AIzaSyA-1234567890abcdefghijklmnopqrstu",`,
		"AKIAIOSFODNN7EXAMPLE",
	} {
		if out, hits := Values(src); hits != 0 || out != src {
			t.Errorf("source was redacted: %q -> %q", src, out)
		}
	}
	for _, src := range []string{
		`token := "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"`,
		`key = "sk-proj-abcdefghijklmnopqrstuvwxyz"`,
		`key = "sk-ant-api03-abcdefghijklmnopqrstuvwxyz"`,
		`key = "sk-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"`,
		"AKIA2E0A8F3B244C9986",
		"t := \"xoxs-1234567890-abcdefghij\"",
		"t := \"xoxr-1234567890-abcdefghij\"",
	} {
		if _, hits := Values(src); hits == 0 {
			t.Errorf("credential in source survived: %q", src)
		}
	}
	pem := "a\n-----BEGIN RSA PRIVATE KEY-----\nMIIE\nAAAA\n-----END RSA PRIVATE KEY-----\nb\n"
	out, _ := Values(pem)
	if strings.Count(out, "\n") != strings.Count(pem, "\n") || strings.Contains(out, "MIIE") {
		t.Errorf("a key block must be replaced keeping its line count: %q", out)
	}
	// The broader shapes still apply to config files and review comments.
	for _, body := range []string{
		"token: eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U\n",
		"headers:\n  Authorization: Bearer abcdef0123456789ABCDEF\n",
		"maps: AIzaSyA-1234567890abcdefghijklmnopqrstu\n",
	} {
		if _, hits := ConfigLeaf("c.yaml", body); hits == 0 {
			t.Errorf("config value survived: %q", body)
		}
	}
	// A Bearer token cannot span a line break.
	if out, hits := Secrets("type: bearer\n  abcdefghij0123456789\n"); hits != 0 {
		t.Errorf("bearer matched across lines: %q", out)
	}
}

func TestLooksLikeServiceAccountJSON(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     bool
	}{
		{"private key member", `{"private_key": "x"}`, true},
		{"type with space", `{"type": "service_account"}`, true},
		{"type compact", `{"type":"service_account"}`, true},
		{"two spaces not matched", `{"type":  "service_account"}`, false},
		{"other type", `{"type": "authorized_user"}`, false},
		{"plain text", `service_account`, false},
	} {
		if got := LooksLikeServiceAccountJSON(tc.in); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestURLPasswords: the URL-userinfo password is withheld in any text, short
// passwords and an empty user included; credential-free URLs are untouched.
func TestURLPasswords(t *testing.T) {
	for _, src := range []string{
		"postgres://app:S3cr3tPw@db:5432/app",
		"redis://:hunter2@cache:6379",
		"https://bot:xy@git.example.com/r.git",
	} {
		out, hits := URLPasswords("see " + src + " here")
		if hits != 1 || strings.Contains(out, ":S3cr3tPw@") || strings.Contains(out, "hunter2") || strings.Contains(out, ":xy@") {
			t.Errorf("password survived: %q -> %q", src, out)
		}
	}
	for _, src := range []string{
		"https://example.com:8443/docs", "https://github.com/zzet/gortex", "mailto:a@b.c", "ssh://git@host/r.git",
		"postgres://u:<password>@host/db",
	} {
		if out, hits := URLPasswords(src); hits != 0 || out != src {
			t.Errorf("benign text changed: %q -> %q", src, out)
		}
	}
}

// TestURLPasswordsStrict: the narrow shape used for non-config files redacts
// real DSN passwords but leaves prose URLs with an '@' further along alone.
func TestURLPasswordsStrict(t *testing.T) {
	for _, src := range []string{"postgres://u:pw1234@db/x", "redis://:pw1234@host", "https://bot:xy@git.example.com/r.git", "postgres://u:p@ss@word@db/x", "redis://:pw1234@${HOST}:6379", "amqp://u:pw1234@münchen.example/x"} {
		if out, hits := URLPasswordsStrict(src); hits != 1 || strings.Contains(out, "pw1234") || strings.Contains(out, ":xy@") {
			t.Errorf("password survived: %q -> %q", src, out)
		}
	}
	for _, src := range []string{"http://host:8080/x@y", "see http://localhost:3000/@user now", "https://example.com:8443/docs", "mail me: a@b.c", "https://shop.example/p?email=a@b.c", "http://host:80?x@y.z", "http://host:80#frag@x.y"} {
		if out, hits := URLPasswordsStrict(src); hits != 0 || out != src {
			t.Errorf("prose URL changed: %q -> %q", src, out)
		}
	}
	// The broad config-file form keeps its reach.
	if _, hits := URLPasswords("http://host:8080/x@y"); hits != 1 {
		t.Error("config-file pattern must stay broad")
	}
}

// TestValuePatternGuardsParity checks that every cheap literal guard is a
// necessary condition for its regex: guarded and unguarded redaction must
// produce identical output and hit counts on matches, benign text and mixed
// case forms. The regex, keep predicate and replacement stay authoritative.
func TestValuePatternGuardsParity(t *testing.T) {
	samples := []string{
		"",
		"package main\nfunc helper() { println(\"ordinary source\") }\n",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----\n",
		"-----BEGIN PGP PRIVATE KEY BLOCK-----\nhQEMA\n-----END PGP PRIVATE KEY BLOCK-----\n",
		"aws = AKIA2E0A8F3B244C9986 and docs AKIAIOSFODNN7EXAMPLE\n",
		"token := \"ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789\"\ngho_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789\n",
		"pat = github_pat_11ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789ABCDEFGHIJKLMNOPQRSTUV\n",
		"gitlab = glpat-abcdefghijklmnopqrstuvwx\n",
		"openai = sk-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789\nproject = sk-proj-abcdefghijklmnopqrstuvwxyz\n",
		"css = .sk-cube-grid { }\n",
		"stripe = sk_live_abcdefghijklmnopqrst\nrestricted = rk_live_abcdefghijklmnopqrst\n",
		"slack = xoxb-1234567890-abcdefghij\nwebhook = https://hooks.slack.com/services/T12345678/B12345678/abcdef123456\n",
		"npm = npm_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij\n",
		"sendgrid = SG.abcdefghijklmnop.abcdefghijklmnop\n",
		"Authorization: bEaReR abcdef0123456789\n",
		"authorization: bAsIc dXNlcjpwYXNzd29yZA==\n",
		"AUTHORIZATION: BASIC dXNlcjpwYXNzd29yZA==\n",
		"Authorization: Baſic dXNlcjpwYXNzd29yZA==\n",
		"aUtHoRiZaTiOn: bAsIc KelvinToken12345\n",
		"Bearer KelvinToken12345\n",
		"jwt = eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U\n",
		"google = AIzaSyA-1234567890abcdefghijklmnopqrstu\n",
		"plain bearer prose and the basic idea, no credentials\n",
		"mixed: GHP_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 GH_PAT_lowercase\n",
	}
	unguard := func(patterns []valuePattern) []valuePattern {
		out := make([]valuePattern, len(patterns))
		for i, p := range patterns {
			p.guard = nil
			out[i] = p
		}
		return out
	}
	for name, patterns := range map[string][]valuePattern{
		"source": sourceValuePatterns,
		"config": configValuePatterns,
	} {
		plain := unguard(patterns)
		for _, sample := range samples {
			wantText, wantHits := applyValuePatterns(sample, plain)
			gotText, gotHits := applyValuePatterns(sample, patterns)
			if gotText != wantText || gotHits != wantHits {
				t.Errorf("%s guard changed redaction for %q:\n got %d %q\nwant %d %q",
					name, sample, gotHits, gotText, wantHits, wantText)
			}
			for i := range patterns {
				singlePlain := []valuePattern{plain[i]}
				singleGuarded := []valuePattern{patterns[i]}
				wp, wh := applyValuePatterns(sample, singlePlain)
				gp, gh := applyValuePatterns(sample, singleGuarded)
				if gp != wp || gh != wh {
					t.Errorf("%s pattern %d guard changed redaction for %q: got %d %q, want %d %q",
						name, i, sample, gh, gp, wh, wp)
				}
			}
		}
	}
	for _, sample := range []string{
		"Authorization: Baſic dXNlcjpwYXNzd29yZA==\n",
		"aUtHoRiZaTiOn: bAsIc KelvinToken12345\n",
	} {
		out, hits := applyValuePatterns(sample, configValuePatterns)
		if hits != 1 || !strings.Contains(out, Placeholder) ||
			strings.Contains(out, "dXNlcjpwYXNzd29yZA==") ||
			strings.Contains(out, "KelvinToken12345") {
			t.Errorf("guard/pattern failed to withhold credential in %q: %d %q", sample, hits, out)
		}
	}
}

func TestContainsFoldASCIIStringIsASCIIOnly(t *testing.T) {
	if !containsFoldASCIIString("xxAuThOrIzAtIoNyy", "authorization") {
		t.Fatal("mixed-case ASCII guard did not match")
	}
	if containsFoldASCIIString("Baſic", "basic") {
		t.Fatal("ASCII guard must not fold U+017F")
	}
	if containsFoldASCIIString("Key", "key") {
		t.Fatal("ASCII guard must not fold U+212A")
	}
	if containsFoldASCIIString(strings.Repeat("aA", 1<<16), "authorization") {
		t.Fatal("adversarial repeated input unexpectedly matched")
	}
}

func BenchmarkGuardContainsFoldAdversarial(b *testing.B) {
	guard := guardContainsFold("authorization")
	for _, n := range []int{1 << 10, 1 << 16, 1 << 20} {
		b.Run(fmt.Sprintf("bytes=%d", n), func(b *testing.B) {
			body := strings.Repeat("aA", n/2) + "x"
			if guard(body) {
				b.Fatal("unexpected guard match")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if guard(body) {
					b.Fatal("unexpected guard match")
				}
			}
		})
	}
}

// TestURLPasswordGuardsParity keeps the :// and @ guards necessary for both
// URL matchers, including bodies that contain one token but not the other.
func TestURLPasswordGuardsParity(t *testing.T) {
	samples := []string{
		"plain prose with no URL",
		"mailto:user@example.com",
		"https://example.com/path",
		"http://host:8080/x@y",
		"see https://github.com/zzet/gortex",
		"postgres://app:S3cr3tPw@db:5432/app",
		"redis://:hunter2@cache:6379",
		"https://bot:xy@git.example.com/r.git",
		"postgres://u:p@ss@word@db/x",
		"amqp://u:pw1234@münchen.example/x",
		"http://host:8080/x@y and https://example.com:8443/docs",
	}
	unguarded := func(body string, re *regexp.Regexp) (string, int) {
		hits := 0
		out := re.ReplaceAllStringFunc(body, func(m string) string {
			sub := re.FindStringSubmatch(m)
			if len(sub) < 3 || sub[2] == Placeholder || LooksLikePlaceholder(sub[2]) {
				return m
			}
			hits++
			return sub[1] + Placeholder + m[len(sub[1])+len(sub[2]):]
		})
		return out, hits
	}
	for _, sample := range samples {
		for name, tc := range map[string]struct {
			re  *regexp.Regexp
			got func(string) (string, int)
		}{
			"broad":  {urlCredentialPattern, URLPasswords},
			"strict": {urlCredentialStrictPattern, URLPasswordsStrict},
		} {
			wantText, wantHits := unguarded(sample, tc.re)
			gotText, gotHits := tc.got(sample)
			if gotText != wantText || gotHits != wantHits {
				t.Errorf("%s guard changed redaction for %q: got %d %q, want %d %q",
					name, sample, gotHits, gotText, wantHits, wantText)
			}
		}
	}

	t.Run("url key userinfo guard", func(t *testing.T) {
		long := strings.Repeat("A", 32)
		other := strings.Repeat("B", 32)
		cases := []struct {
			name string
			body string
			hits int
		}{
			{"valid long key", "https://" + long + "@o1.ingest.sentry.io/1", 1},
			{"missing @", "https://" + long + ".o1.ingest.sentry.io/1", 0},
			{"missing ://", "https:" + long + "@o1.ingest.sentry.io/1", 0},
			{"short userinfo", "https://short@host/x", 0},
			{"placeholder userinfo", "https://your-api-key-here@host/x", 0},
			{"multiple urls", "https://" + long + "@a.example/x https://" + other + "@b.example/y", 2},
		}
		unguardedKey := func(body string) (string, int) {
			hits := 0
			out := urlKeyUserPattern.ReplaceAllStringFunc(body, func(m string) string {
				sub := urlKeyUserPattern.FindStringSubmatch(m)
				if len(sub) < 3 || LooksLikePlaceholder(sub[2]) {
					return m
				}
				hits++
				return sub[1] + Placeholder + "@"
			})
			return out, hits
		}
		for _, tc := range cases {
			wantText, wantHits := unguardedKey(tc.body)
			gotText, gotHits := redactURLKeys(tc.body)
			if gotText != wantText || gotHits != wantHits {
				t.Errorf("%s: guard changed redaction for %q: got %d %q, want %d %q",
					tc.name, tc.body, gotHits, gotText, wantHits, wantText)
			}
			if gotHits != tc.hits {
				t.Errorf("%s: hits = %d, want %d for %q", tc.name, gotHits, tc.hits, tc.body)
			}
			if tc.hits > 0 {
				red, hits := Secrets(tc.body)
				if hits != tc.hits || !strings.Contains(red, Placeholder) || strings.Contains(red, long) || strings.Contains(red, other) {
					t.Errorf("%s: Secrets = %d %q, want %d redacted and withheld", tc.name, hits, red, tc.hits)
				}
			}
		}
	})
}

// TestConfigLeafKeepsStructureUnderCredentialKeys: an object or a list of
// objects under a credential key is structure (a JSON Schema / OpenAPI
// property definition), not a credential; scalars, scalar lists and a value
// on the next line stay withheld.
func TestConfigLeafKeepsStructureUnderCredentialKeys(t *testing.T) {
	schema := "{\n  \"properties\": {\n    \"password\": {\"type\": \"string\", \"minLength\": 8},\n    \"token\": {\n      \"type\": \"string\"\n    },\n    \"api_keys\": [{\"name\": \"x\"}],\n    \"secrets\": [\"ScalarListSecret1\"]\n  }\n}\n"
	out, _ := ConfigLeaf("openapi.json", schema)
	for _, kept := range []string{`"password": {"type": "string", "minLength": 8}`, `"type": "string"`, `"api_keys": [{"name": "x"}]`} {
		if !strings.Contains(out, kept) {
			t.Errorf("structure under a credential key was withheld: want %q in\n%s", kept, out)
		}
	}
	if strings.Contains(out, "ScalarListSecret1") {
		t.Errorf("a scalar list under a credential key was served:\n%s", out)
	}
	conf := "{\n  \"client_secret\":\n    \"JsonNextLineSecret77\",\n  \"name\": \"x\"\n}\n"
	if out, _ := ConfigLeaf("conf.json", conf); strings.Contains(out, "JsonNextLineSecret77") {
		t.Errorf("a next-line value under a credential key was served:\n%s", out)
	}
}

// TestConfigLeafWithholdsValuesInsideCredentialObjects: inside an object under
// a credential key only schema structural keys keep their values; any other
// scalar entry (value, default, example, …) is withheld, at any depth, in
// JSON on one line or several and in YAML.
func TestConfigLeafWithholdsValuesInsideCredentialObjects(t *testing.T) {
	for name, body := range map[string]string{
		"json one line":   "{\n  \"password\": {\"value\": \"SecretInObject1\"},\n  \"token\": {\"type\": \"string\", \"minLength\": 8, \"default\": \"SecretDefault1\"}\n}\n",
		"json multi line": "{\n  \"password\": {\n    \"type\": \"string\",\n    \"value\": \"SecretInObject1\",\n    \"nested\": {\"example\": \"SecretDefault1\"}\n  }\n}\n",
		"yaml":            "password:\n  type: string\n  value: SecretInObject1\ntoken:\n  default: SecretDefault1\napi_keys:\n  - name: primary\n    value: SecretInObject1\n",
	} {
		path := "conf.json"
		if strings.HasPrefix(name, "yaml") {
			path = "conf.yaml"
		}
		out, _ := ConfigLeaf(path, body)
		for _, secret := range []string{"SecretInObject1", "SecretDefault1"} {
			if strings.Contains(out, secret) {
				t.Errorf("%s: %s served from an object under a credential key:\n%s", name, secret, out)
			}
		}
		if !strings.Contains(out, "string") && name != "yaml" || (name == "yaml" && !strings.Contains(out, "type: string")) {
			t.Errorf("%s: a structural entry was withheld:\n%s", name, out)
		}
	}
}

// TestConfigLeafChecksEveryPairInsideCredentialBlocks: in a multi-line block
// under a credential key, a line whose first key is structural still has its
// other pairs checked, a scalar on the line after a structural key is
// withheld unless it opens an object or list, and a $ref stays readable.
func TestConfigLeafChecksEveryPairInsideCredentialBlocks(t *testing.T) {
	body := "{\n  \"token\": {\n    \"type\": \"bearer\", \"value\": \"PairSecret1\",\n    \"minLength\": 8, \"default\": \"PairSecret2\",\n    \"properties\":\n      \"PairSecret3\",\n    \"items\":\n      {\"$ref\": \"#/components/schemas/Key\"},\n    \"$ref\": \"#/components/schemas/Token\"\n  }\n}\n"
	out, _ := ConfigLeaf("conf.json", body)
	for _, secret := range []string{"PairSecret1", "PairSecret2", "PairSecret3"} {
		if strings.Contains(out, secret) {
			t.Errorf("%s served from a credential block:\n%s", secret, out)
		}
	}
	for _, kept := range []string{`"type": "bearer"`, `"minLength": 8`, `"$ref": "#/components/schemas/Token"`, `"$ref": "#/components/schemas/Key"`} {
		if !strings.Contains(out, kept) {
			t.Errorf("structural entry %q was withheld:\n%s", kept, out)
		}
	}
}

// TestConfigLeafChecksLongPairChains: a line with far more chained pairs than
// any depth bound is redacted in one pass. A credential value is withheld
// wherever it sits on the line, and the text around it, past the 32nd pair
// included, comes back unchanged.
func TestConfigLeafChecksLongPairChains(t *testing.T) {
	const pairs = 100
	// A JSON-style line: quoted credentials at the start, either side of the
	// 32nd pair, and near the end.
	secretAt := map[int]bool{0: true, 31: true, 32: true, 33: true, 70: true, pairs - 1: true}
	var line, want strings.Builder
	line.WriteString("{")
	want.WriteString("{")
	for i := 0; i < pairs; i++ {
		fmt.Fprintf(&line, `"max_tokens": %d, `, i)
		fmt.Fprintf(&want, `"max_tokens": %d, `, i)
		if secretAt[i] {
			fmt.Fprintf(&line, `"api_key": "Secret%dValue", `, i)
			fmt.Fprintf(&want, `"api_key": "%s", `, Placeholder)
		}
	}
	line.WriteString(`"region": "us-east-1"}`)
	want.WriteString(`"region": "us-east-1"}`)
	for _, path := range []string{"config.json", "c.yaml"} {
		out, hits := ConfigLeaf(path, line.String()+"\n")
		if out != want.String()+"\n" || hits != len(secretAt) {
			t.Errorf("%s: json chain: hits=%d (want %d)\n got %q\nwant %q", path, hits, len(secretAt), out, want.String()+"\n")
		}
	}
	if out, hits := Secrets(line.String()); out != want.String() || hits != len(secretAt) {
		t.Errorf("Secrets: hits=%d, output differs", hits)
	}

	// A command line: unquoted flags, a credential flag after the 32nd pair.
	line.Reset()
	want.Reset()
	line.WriteString("run: deploy")
	want.WriteString("run: deploy")
	for i := 0; i < pairs; i++ {
		line.WriteString(" --auth=true --retries=3")
		want.WriteString(" --auth=true --retries=3")
		if i == 40 || i == pairs-1 {
			line.WriteString(" --password=hunter2Secret9")
			want.WriteString(" --password=" + Placeholder)
		}
	}
	line.WriteString(" --region=us-east-1")
	want.WriteString(" --region=us-east-1")
	if out, hits := ConfigLeaf("c.yaml", line.String()+"\n"); out != want.String()+"\n" || hits != 2 {
		t.Errorf("flag chain: hits=%d\n got %q\nwant %q", hits, out, want.String()+"\n")
	}

	// A credential value that is kept (a boolean) deep in a chain, then a
	// credential that is not: the unquoted value of the last one runs to the
	// end of the line, so only it and what follows are withheld.
	line.Reset()
	want.Reset()
	for i := 0; i < pairs; i++ {
		line.WriteString("auth: true , ")
		want.WriteString("auth: true , ")
	}
	line.WriteString("password: hunter2Secret9 and the rest")
	want.WriteString("password: " + Placeholder)
	if out, hits := ConfigLeaf("c.yaml", line.String()+"\n"); out != want.String()+"\n" || hits != 1 {
		t.Errorf("kept chain: hits=%d\n got %q\nwant %q", hits, out, want.String()+"\n")
	}
}

// TestKeptValueScanStaysInsideItsBounds: the scan of a kept unquoted value
// never opens a quoted value that runs past the end of that value.
func TestKeptValueScanStaysInsideItsBounds(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{
			// A flag's value ends at its first blank. `key_file` is a setting
			// about a credential, so its quoted value is kept — but the quote
			// opened inside the first flag's value has no end there, and must
			// not hide the next flag.
			"quote opened inside a flag",
			"run: --token-file=key_file=\"a --password=hunter2Secret9\"\n",
			"run: --token-file=key_file=\"a --password=" + Placeholder + "\n",
		},
		{
			"quote opened inside a flag, a flag follows",
			"run: --token-file=key_file=\"a --password=hunter2Secret9 --b=\"\n",
			"run: --token-file=key_file=\"a --password=" + Placeholder + " --b=\"\n",
		},
		{
			// A TOML triple quote opened on one line has no end there and
			// must not swallow the password on the next.
			"triple quote opened inside a line",
			"max_tokens: password_file=\"\"\"\npassword: hunter2Secret9\n\"\"\"\n",
			"max_tokens: password_file=\"\"\"\npassword: " + Placeholder + "\n\"\"\"\n",
		},
		{
			"triple quote opened inside a line, deeper",
			"a: max_tokens: x password_file=\"\"\" y\nauth: true\npassword: hunter2Secret9\n\"\"\"\n",
			"a: max_tokens: x password_file=\"\"\" y\nauth: true\npassword: " + Placeholder + "\n\"\"\"\n",
		},
	}
	for _, tc := range cases {
		for _, f := range []struct {
			name string
			fn   func(string) (string, int)
		}{
			{"Secrets", Secrets},
			{"ConfigLeaf", func(s string) (string, int) { return ConfigLeaf("c.yaml", s) }},
		} {
			if out, hits := f.fn(tc.in); out != tc.want || hits != 1 {
				t.Errorf("%s/%s: hits=%d\n got %q\nwant %q", tc.name, f.name, hits, out, tc.want)
			}
		}
	}
	// In code a value ends at punctuation, and the scan goes on after it.
	in := "token_file=a\"b;password=hunter2Secret9\"\n"
	want := "token_file=a\"b;password=" + Placeholder + "\"\n"
	if out, hits := SecretsInCode(in); out != want || hits != 1 {
		t.Errorf("code: hits=%d\n got %q\nwant %q", hits, out, want)
	}
}

// padTo returns prefix followed by fill bytes, n bytes in all.
func padTo(prefix string, n int, fill byte) string {
	return prefix + strings.Repeat(string(fill), n-len(prefix))
}

// TestKeepScanBoundary: the keep checks read a value of up to maxKeepScan bytes
// whole, whatever delimiter follows it; a longer one is judged by its first word
// and withheld.
func TestKeepScanBoundary(t *testing.T) {
	for _, n := range []int{maxKeepScan - 1, maxKeepScan, maxKeepScan + 1} {
		keep := n <= maxKeepScan
		for _, tail := range []string{"", "\n", "\nnext: 1\n"} {
			// A code expression (SecretsInCode skips it)…
			expr := padTo("self.", n, 'a')
			in := "token = " + expr + tail
			out, hits := SecretsInCode(in)
			if keep != (hits == 0) || (keep && out != in) || (!keep && out != "token = "+Placeholder+tail) {
				t.Errorf("code expr, %d bytes, tail %q: hits=%d keep=%v", n, tail, hits, keep)
			}
			// …and a reference to a secret held elsewhere, with a tail.
			ref := padTo("${{ secrets.X }} ", n, 'a')
			in = "token: " + ref + tail
			out, hits = Secrets(in)
			if keep != (hits == 0) || (keep && out != in) || (!keep && out != "token: "+Placeholder+tail) {
				t.Errorf("reference, %d bytes, tail %q: hits=%d keep=%v", n, tail, hits, keep)
			}
		}
	}
}

// TestLongValuesAreWithheldWhole: a value longer than maxKeepScan is replaced
// to its real end, not at the cut, in config text and in code.
func TestLongValuesAreWithheldWhole(t *testing.T) {
	long := strings.Repeat("aB3xY9", 500) // 3000 bytes, no space, no quote
	cases := []struct {
		name string
		fn   func(string) (string, int)
		in   string
		want string
	}{
		{"config", Secrets, "token: " + long + "\nregion: us-east-1\n", "token: " + Placeholder + "\nregion: us-east-1\n"},
		{"config, words", Secrets, "token: " + long + " and the rest\nregion: x\n", "token: " + Placeholder + "\nregion: x\n"},
		{"yaml", func(s string) (string, int) { return ConfigLeaf("c.yaml", s) }, "api_key: " + long + "\n", "api_key: " + Placeholder + "\n"},
		{"flag", Secrets, "run: --token=" + long + " --region=us-east-1\n", "run: --token=" + Placeholder + " --region=us-east-1\n"},
		{"code, unquoted", SecretsInCode, "password = " + long + "; other = 1\n", "password = " + Placeholder + "; other = 1\n"},
		{"code, double quotes", SecretsInCode, "password = \"" + long + "\"; other = 1\n", "password = \"" + Placeholder + "\"; other = 1\n"},
		{"code, single quotes", SecretsInCode, "password: '" + long + " with spaces'\n", "password: '" + Placeholder + "'\n"},
		{"code, backticks", SecretsInCode, "password := `" + long + "`\n", "password := `" + Placeholder + "`\n"},
		{"code, chained", SecretsInCode, "api_key = " + long + ", access_key = " + long + ")\n", "api_key = " + Placeholder + ", access_key = " + Placeholder + ")\n"},
	}
	for _, tc := range cases {
		if out, hits := tc.fn(tc.in); out != tc.want || hits == 0 {
			t.Errorf("%s: hits=%d\n got %.120q…\nwant %.120q…", tc.name, hits, out, tc.want)
		}
	}
}

// TestStructureModeStaysOnItsLine: under a credential key every entry is
// withheld except schema keys, for any number of entries on the line, and the
// mode ends with the object, not with the next line.
func TestStructureModeStaysOnItsLine(t *testing.T) {
	const entries = 40
	var in, want strings.Builder
	in.WriteString(`"password": {"type": "string"`)
	want.WriteString(`"password": {"type": "string"`)
	for i := 0; i < entries; i++ {
		fmt.Fprintf(&in, `, "k%d": "Val%dX", "format": "f%d"`, i, i, i)
		fmt.Fprintf(&want, `, "k%d": "%s", "format": "f%d"`, i, Placeholder, i)
	}
	in.WriteString("}\n")
	want.WriteString("}\n")
	out, hits := Secrets(in.String())
	if out != want.String() || hits != entries {
		t.Errorf("%d entries: hits=%d\n got %q\nwant %q", entries, hits, out, want.String())
	}

	// The next lines are not in structure mode: a scalar under a plain key is
	// not withheld, and a credential on them is judged on its own.
	multi := "password: {\"type\": \"string\", \"value\": \"Secret9Val\"}\n" +
		"region: us-east-1\n" +
		"\"owner\": \"someone\"\n" +
		"max_tokens: 5\n" +
		"api_key: hunter2Secret9\n"
	wantMulti := "password: {\"type\": \"string\", \"value\": \"" + Placeholder + "\"}\n" +
		"region: us-east-1\n" +
		"\"owner\": \"someone\"\n" +
		"max_tokens: 5\n" +
		"api_key: " + Placeholder + "\n"
	for _, f := range []func(string) (string, int){
		Secrets,
		func(s string) (string, int) { return ConfigLeaf("c.yaml", s) },
	} {
		if out, hits := f(multi); out != wantMulti || hits != 2 {
			t.Errorf("multi-line: hits=%d\n got %q\nwant %q", hits, out, wantMulti)
		}
	}
}

// BenchmarkConfigLeafLongLine is the worst case for the pair scan: one line of
// 1 MB made of pairs whose values are kept, so every pair is checked. The
// filler line has no pair at all and is the cost of one scan over 1 MB.
func BenchmarkConfigLeafLongLine(b *testing.B) {
	const size = 1 << 20
	for _, bc := range []struct{ name, unit string }{
		{"max_tokens", `"max_tokens": 1, `},
		{"auth_true", `"auth": true , `},
		{"flags", `--auth=true `},
		{"filler", `lorem ipsum dolor `},
	} {
		line := strings.Repeat(bc.unit, size/len(bc.unit)) + "\n"
		b.Run(bc.name, func(b *testing.B) {
			b.SetBytes(int64(len(line)))
			for i := 0; i < b.N; i++ {
				ConfigLeaf("config.json", line)
			}
		})
	}
}

// TestRedactAssignmentsLeavesNoSecretVisible: the single linear pass must not
// let one construct hide the next. A withheld flag followed by an opening
// triple quote, a resume right after a closing quote, and an object nested
// under a credential key all redact every secret.
func TestRedactAssignmentsLeavesNoSecretVisible(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      string
		secrets []string
	}{
		{"withheld flag then triple quote", "--password=hunter2Secret9 key_file=\"\"\"\npassword: secret2Value9\n\"\"\"\n", []string{"hunter2Secret9", "secret2Value9"}},
		{"adjacent quoted pairs", `password="secret1Value""api_key"="secret2Value"`, []string{"secret1Value", "secret2Value"}},
		{"nested object structure mode", `"password": {"a": {"b": "Secret1Value"}, "c": "Secret2Value"}`, []string{"Secret1Value", "Secret2Value"}},
	} {
		out, _ := Secrets(tc.in)
		for _, secret := range tc.secrets {
			if strings.Contains(out, secret) {
				t.Errorf("%s: %s visible in %q", tc.name, secret, out)
			}
		}
	}
}

// TestConfigLeafPreservesLineCountAcrossMultilineRedactions verifies that
// multi-line redactions keep exact newline counts so windowed line offsets and
// total_lines never drift from the file on disk.
func TestConfigLeafPreservesLineCountAcrossMultilineRedactions(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		in      string
		secrets []string
	}{
		{
			name:    "toml_triple_quoted_multiline_secret",
			path:    "config.toml",
			in:      "app = \"demo\"\napi_secret = \"\"\"\nline-one-secret-9911\nline-two-secret-9922\n\"\"\"\nport = 8080\n",
			secrets: []string{"line-one-secret-9911", "line-two-secret-9922"},
		},
		{
			name:    "putty_multiline_private_block",
			path:    "id.ppk",
			in:      "PuTTY-User-Key-File-2: ssh-rsa\nPrivate-Lines: 3\nAAAAPuttyLine1AAAA\nAAAAPuttyLine2AAAA\nAAAAPuttyLine3AAAA\nPrivate-MAC: deadbeef\n",
			secrets: []string{"AAAAPuttyLine1AAAA", "AAAAPuttyLine2AAAA", "AAAAPuttyLine3AAAA"},
		},
		{
			name:    "bare_multiline_der_key_file",
			path:    "tls/server.key",
			in:      "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC1\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC2\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC3\n",
			secrets: []string{"AoIBAQC1", "AoIBAQC2", "AoIBAQC3"},
		},
		{
			name:    "pem_private_key_block",
			path:    "pkg/creds.go",
			in:      "package creds\nconst k = `\n-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA_LINE_1\nMIIEpAIBAAKCAQEA_LINE_2\n-----END RSA PRIVATE KEY-----\n`\nconst ok = true\n",
			secrets: []string{"MIIEpAIBAAKCAQEA_LINE_1", "MIIEpAIBAAKCAQEA_LINE_2"},
		},
		{
			name:    "k8s_secret_yaml",
			path:    "deploy/secret.yaml",
			in:      "apiVersion: v1\nkind: Secret\nmetadata:\n  name: app\ndata:\n  db_password: c3VwZXJzZWNyZXRkYnBhc3N3b3Jk\nstringData:\n  api_token: plain-secret-token-7788\n",
			secrets: []string{"c3VwZXJzZWNyZXRkYnBhc3N3b3Jk", "plain-secret-token-7788"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, hits := ConfigLeaf(tc.path, tc.in)
			if hits == 0 {
				t.Fatalf("expected redaction hits for %s", tc.name)
			}
			if gotNL, wantNL := strings.Count(out, "\n"), strings.Count(tc.in, "\n"); gotNL != wantNL {
				t.Errorf("newline count drifted: got %d want %d\nout=%q", gotNL, wantNL, out)
			}
			for _, secret := range tc.secrets {
				if strings.Contains(out, secret) {
					t.Errorf("secret %q leaked in %q", secret, out)
				}
			}
			if !strings.Contains(out, Placeholder) {
				t.Errorf("expected placeholder %q in %q", Placeholder, out)
			}
		})
	}
}

// A long list of credential keys without a value must not take quadratic time.
func TestConfigLeafLongCredentialList(t *testing.T) {
	list := func(n int) string {
		return "api_keys:\n" + strings.Repeat("  - token:\n", n) + "  - token:\n      listedValue1\nname: demo\n"
	}
	out, hits := ConfigLeaf("list.yaml", list(5000))
	if hits != 1 || strings.Contains(out, "listedValue1") || !strings.HasSuffix(out, "name: demo\n") {
		t.Fatalf("hits = %d, end = %q", hits, out[len(out)-60:])
	}
	requireLinearTime(t, "credential keys", list)
	requireLinearTime(t, "repeated kind lines", func(n int) string { return "a:\n" + strings.Repeat("  kind: Secret\n", n) })
}

// requireLinearTime compares two sizes instead of setting a limit in seconds,
// which a slow machine misses. Eight times the lines take about 8 times as
// long, and 64 times if the time is quadratic.
func requireLinearTime(t *testing.T, what string, text func(lines int) string) {
	t.Helper()
	best := func(lines int) time.Duration {
		in, least := text(lines), time.Duration(1<<62)
		for range 3 {
			start := time.Now()
			ConfigLeaf("list.yaml", in)
			least = min(least, time.Since(start))
		}
		return least
	}
	small, large := best(2000), best(16000)
	if large > 24*small {
		t.Errorf("%s: 2000 lines take %v, 16000 take %v", what, small, large)
	}
}

func TestNeedsWholeFileRedaction(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		configLeaf bool
		body       string
		want       bool
	}{
		{
			name:       "plain_go_source_single_line_token",
			path:       "pkg/auth.go",
			configLeaf: false,
			body:       "package auth\nconst tok = \"ghp_0123456789abcdef0123456789abcdef0123\"\nconst dsn = \"postgres://u:pass@host/db\"\n",
			want:       false,
		},
		{
			name:       "certificate in an ordinary file",
			path:       "docs/ca.txt",
			body:       "-----BEGIN CERTIFICATE-----\nMIID\n-----END CERTIFICATE-----\n",
			configLeaf: false,
			want:       false,
		},
		{
			name:       "plain_go_source_with_pem_block",
			path:       "pkg/creds.go",
			configLeaf: false,
			body:       "package creds\nconst k = `\n-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----\n`\n",
			want:       true,
		},
		{
			name:       "plain_text_with_pgp_block",
			path:       "notes.txt",
			configLeaf: false,
			body:       "header\n-----BEGIN PGP PRIVATE KEY BLOCK-----\nbody\n-----END PGP PRIVATE KEY BLOCK-----\n",
			want:       true,
		},
		{
			name:       "dotenv_single_line_only",
			path:       ".env",
			configLeaf: true,
			body:       "APP_ENV=prod\nDB_PASSWORD=SuperSecretValue123\nAPI_KEY=plain_value\n",
			want:       false,
		},
		{
			name:       "benign_json_no_credential_blocks",
			path:       "package-lock.json",
			configLeaf: true,
			body:       "{\n  \"name\": \"app\",\n  \"max_tokens\": 4096,\n  \"dependencies\": {\n    \"foo\": {\n      \"version\": \"1.0.0\"\n    }\n  }\n}\n",
			want:       false,
		},
		{
			name:       "k8s_configmap_not_secret",
			path:       "deploy/cm.yaml",
			configLeaf: true,
			body:       "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app\ndata:\n  host: db.internal\n",
			want:       false,
		},
		{
			name:       "k8s_secret_manifest",
			path:       "deploy/secret.yaml",
			configLeaf: true,
			body:       "apiVersion: v1\nkind: Secret\nmetadata:\n  name: app\ndata:\n  opaque: c2VjcmV0\n",
			want:       true,
		},
		{
			name:       "yaml_block_scalar_credential",
			path:       "config/app.yaml",
			configLeaf: true,
			body:       "service:\n  db_password: |\n    line1-secret\n    line2-secret\n",
			want:       true,
		},
		{
			name:       "json_nested_credentials_object",
			path:       "config/settings.json",
			configLeaf: true,
			body:       "{\n  \"credentials\": {\n    \"user\": \"admin\",\n    \"val\": \"hunter2\"\n  }\n}\n",
			want:       true,
		},
		{
			name:       "yaml_credential_list",
			path:       "config/keys.yaml",
			configLeaf: true,
			body:       "api_keys:\n  - first-key-value\n  - second-key-value\n",
			want:       true,
		},
		{
			name:       "toml_triple_quoted_value",
			path:       "config/app.toml",
			configLeaf: true,
			body:       "api_secret = \"\"\"\nline1\nline2\n\"\"\"\n",
			want:       true,
		},
		{
			name:       "putty_key_marker",
			path:       "config/ssh.conf",
			configLeaf: true,
			body:       "PuTTY-User-Key-File-2: ssh-rsa\nPrivate-Lines: 1\nAAAA\nPrivate-MAC: deadbeef\n",
			want:       true,
		},
		{
			name:       "key_material_path_bare_der",
			path:       "tls/server.key",
			configLeaf: true,
			body:       "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC1\n",
			want:       true,
		},
		{
			name:       "netrc_path",
			path:       ".netrc",
			configLeaf: true,
			body:       "machine api.example.com\nlogin bot\npassword\nSuperSecretToken99\n",
			want:       true,
		},
		{
			name:       "tfstate_path",
			path:       "infra/terraform.tfstate",
			configLeaf: true,
			body:       "{\"resources\": []}\n",
			want:       true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NeedsWholeFileRedaction(tc.path, []byte(tc.body), tc.configLeaf)
			if got != tc.want {
				t.Fatalf("NeedsWholeFileRedaction(%q, configLeaf=%v) = %v, want %v", tc.path, tc.configLeaf, got, tc.want)
			}
		})
	}

	largeGo := []byte(strings.Repeat("func f(x int) int { return x + 1 }\n", 30000))
	if allocs := testing.AllocsPerRun(20, func() {
		if NeedsWholeFileRedaction("pkg/large.go", largeGo, false) {
			t.Fatal("unexpected true on plain Go source")
		}
	}); allocs != 0 {
		t.Fatalf("plain Go source scan allocated %v times, want 0", allocs)
	}

	largeJSON := []byte("{\n" + strings.Repeat("  \"item\": {\n    \"version\": \"1.0.0\"\n  },\n", 10000) + "  \"done\": true\n}\n")
	if allocs := testing.AllocsPerRun(20, func() {
		if NeedsWholeFileRedaction("package-lock.json", largeJSON, true) {
			t.Fatal("unexpected true on benign JSON")
		}
	}); allocs != 0 {
		t.Fatalf("benign JSON scan allocated %v times, want 0", allocs)
	}
}
