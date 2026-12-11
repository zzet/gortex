package secretredact

import (
	"fmt"
	"strings"
	"testing"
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
		{"k8s secret stringData", "secret.yaml", "kind: Secret\nstringData:\n  conn: plain-text-value-123\n", "plain-text-value-123"},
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

// TestConfigLeafManyPairsOnOneLine: a line with more than 32 chained pairs
// is scanned in one pass (#2143): a credential anywhere on it is withheld,
// and non-credential text past the 32nd pair stays readable.
func TestConfigLeafManyPairsOnOneLine(t *testing.T) {
	var b strings.Builder
	b.WriteString("{")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, `"max_tokens": %d, `, i)
	}
	b.WriteString(`"password": "hunter2Secret9", "region": "us-east-1", "api_key": "ApiKeySecret1234567890"}`)
	line := b.String() + "\n"
	out, _ := ConfigLeaf("config.json", line)
	for _, secret := range []string{"hunter2Secret9", "ApiKeySecret1234567890"} {
		if strings.Contains(out, secret) {
			t.Errorf("credential past the 32nd pair survived: %q in\n%s", secret, out)
		}
	}
	for _, kept := range []string{`"max_tokens": 0`, `"max_tokens": 39`, `"region": "us-east-1"`} {
		if !strings.Contains(out, kept) {
			t.Errorf("non-credential text past the 32nd pair was withheld: want %q in\n%s", kept, out)
		}
	}
	if got := strings.Count(out, "max_tokens"); got != 40 {
		t.Errorf("max_tokens pairs kept = %d, want 40:\n%s", got, out)
	}

	// Same shape in dotenv form: the credential is the last pair, unquoted.
	var d strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&d, "token_count=%d ", i)
	}
	d.WriteString("password=hunter2Secret9\n")
	out, _ = ConfigLeaf(".env", d.String())
	if strings.Contains(out, "hunter2Secret9") {
		t.Errorf("credential past the 32nd pair survived: %q", out)
	}
	if !strings.Contains(out, "token_count=39") {
		t.Errorf("non-credential text past the 32nd pair was withheld: %q", out)
	}
}

// BenchmarkConfigLeafOneMBLine pins the #2143 worst case: a ~1 MB line of
// repeated pairs must redact in about the time of a single scan, not one
// re-scan per pair.
func BenchmarkConfigLeafOneMBLine(b *testing.B) {
	var sb strings.Builder
	for i := 0; i < 60000; i++ {
		sb.WriteString(`"max_tokens": 1, `)
	}
	line := sb.String() + "\n"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ConfigLeaf("config.json", line)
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
