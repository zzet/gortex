package review

import (
	"regexp"
	"strings"
	"unicode"
)

// redactPlaceholder replaces a matched secret span in a comment body before the
// body ever leaves the machine. A reviewer can still tell a secret was present
// (the placeholder is visible) without the secret itself egressing.
const redactPlaceholder = "«redacted»"

// secretValuePatterns are value-shaped credential matchers: a secret is
// recognised by the SHAPE of the string regardless of any surrounding key name.
// These cover the high-confidence formats that a leaked credential almost always
// matches — provider-issued key/token prefixes and PEM private-key blocks — so a
// body that merely quotes the raw secret (no `key = value` framing) is still
// caught. Order does not matter; every pattern is applied.
var secretValuePatterns = []*regexp.Regexp{
	// PEM private-key block (RSA / EC / OPENSSH / generic). Matched whole so the
	// entire armored body is replaced, not just the header line.
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
	// AWS access-key id (AKIA / ASIA / AGPA / AIDA / AROA …) — 16 trailing A-Z0-9.
	regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA|AIPA|ANPA|ANVA|ABIA|ACCA)[A-Z0-9]{16}\b`),
	// GitHub personal-access / app / refresh / OAuth tokens.
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`),
	// GitHub fine-grained PAT.
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{40,}\b`),
	// OpenAI-style secret keys (sk-… / sk-proj-…).
	regexp.MustCompile(`\bsk-(?:proj-)?[A-Za-z0-9_-]{20,}\b`),
	// Slack tokens.
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`),
	// Google API key.
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	// JWT (three base64url segments).
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
	// Bearer / Authorization token in prose.
	regexp.MustCompile(`(?i)\b(?:bearer|authorization:\s*bearer)\s+[A-Za-z0-9._~+/=-]{12,}`),
}

// secretAssignPattern catches the `name = value` / `name: value` form where the
// key name reads like a credential. The credential-name alternation is the same
// vocabulary the SAST hardcoded-secret detector keys on (password / passwd /
// secret / api_key / token / aws_secret_key / access_key / private_key), so the
// redactor and the detector agree on what "looks like a credential".
//
// The pattern only finds candidates: a key containing a credential word, an
// optional closing quote (JSON / YAML keys), a separator that stays on the line,
// and a value run. secretKeyIsCredential then decides on the key's segments, so
// the word must be a whole `_` / `-` / `.` / camelCase segment — DB_PASSWORD,
// GITHUB_TOKEN, AWS_ACCESS_KEY_ID, _authToken, clientSecret — never part of a
// longer word (TOKENIZER, tokens_total, passwordless). Group 1 is the key,
// group 2 a quoted value (which may contain spaces), group 3 an unquoted value
// run, so only the value is redacted.
//
// Two variants differ only in the unquoted run: in config text ';' is part of
// a value, in code it ends a statement.
var (
	secretAssignPattern     = secretAssignRegexp(`[^'"` + "`" + `\s,)]`)
	secretAssignCodePattern = secretAssignRegexp(`[^'"` + "`" + `\s,;)]`)
)

func secretAssignRegexp(unquotedRun string) *regexp.Regexp {
	return regexp.MustCompile(
		`(?i)(?:^|[^A-Za-z0-9_.-])([A-Za-z0-9_.-]*?(?:pass|secret|api[_-]?key|token|access[_-]?key|private[_-]?key|encryption[_-]?key|signing[_-]?key)[A-Za-z0-9_.-]*)['"]?[ \t]*(?::=|[:=])[ \t]*` +
			`(?:['"` + "`" + `]([^'"` + "`" + `\n]{6,})['"` + "`" + `]|(` + unquotedRun + `{6,}))`,
	)
}

// secretKeySegments splits a key into lower-cased words on `_`, `-`, `.` and
// camelCase boundaries: "AWS_ACCESS_KEY_ID" → aws access key id,
// "_authToken" → auth token, "APIKey" → api key.
func secretKeySegments(key string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(key, func(r rune) bool { return r == '_' || r == '-' || r == '.' }) {
		runes := []rune(part)
		start := 0
		for i := 1; i < len(runes); i++ {
			prev, cur := runes[i-1], runes[i]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsUpper(cur) && (unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower)) {
				out = append(out, strings.ToLower(string(runes[start:i])))
				start = i
			}
		}
		out = append(out, strings.ToLower(string(runes[start:])))
	}
	return out
}

// secretKeyIsCredential reports whether a key names a credential: one of its
// segments (or an adjacent api/access/private + key pair) is a credential
// word, and its last segment does not turn it into a setting about the
// credential (TOKEN_URL, PASSWORD_FILE, SECRET_NAME, API_KEY_HEADER).
func secretKeyIsCredential(key string) bool {
	segs := secretKeySegments(key)
	if len(segs) == 0 || secretKeyNonSecretSuffixes[segs[len(segs)-1]] {
		return false
	}
	for i, seg := range segs {
		switch seg {
		case "password", "passwd", "pass", "pgpassword", "secret", "token",
			"apikey", "accesskey", "privatekey", "encryptionkey", "signingkey":
			return true
		case "api", "access", "private", "encryption", "signing":
			if i+1 < len(segs) && segs[i+1] == "key" {
				return true
			}
		}
		if numberedPasswordSegment.MatchString(seg) {
			return true
		}
	}
	return false
}

// numberedPasswordSegment matches PASSWORD2, passwd1 and the like.
var numberedPasswordSegment = regexp.MustCompile(`^passw(?:or)?d[0-9]+$`)

// secretKeyNonSecretSuffixes are trailing key segments that turn a
// credential-named key into a setting about the credential rather than the
// credential itself: TOKEN_URL, PASSWORD_FILE, SECRET_NAME, API_KEY_HEADER.
var secretKeyNonSecretSuffixes = map[string]bool{
	"url": true, "uri": true, "endpoint": true, "host": true, "file": true, "path": true,
	"dir": true, "name": true, "type": true, "header": true, "length": true, "len": true,
	"min": true, "max": true, "size": true, "ttl": true, "timeout": true, "expiry": true,
	"expires": true, "count": true, "enabled": true, "disabled": true, "required": true,
	"format": true, "prefix": true, "field": true, "param": true, "env": true, "var": true,
	"mode": true, "policy": true, "version": true, "limit": true,
}

// secretCodeValuePattern matches an unquoted value that is a code expression
// rather than a literal: a call or index on an identifier (get_token(request),
// response.json(), os.environ[...]) or a lower-case dotted identifier path
// (self.config.token, process.env.API_KEY). Review comments and source windows
// quote source lines, and redacting `auth_token = get_token(request)` hides
// code without hiding a secret, so RedactSecretsInCode skips such values. It is
// never applied to config text, where `DB_PASSWORD=my.pass.word` is data. A
// quoted value is always treated as a literal.
var secretCodeValuePattern = regexp.MustCompile(
	`^(?:[A-Za-z_$][A-Za-z0-9_$.]*[(\[]|[a-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z_$][A-Za-z0-9_$]*)+$)`,
)

// secretPlaceholderPrefixes are obvious non-secret values the assignment
// matcher must NOT redact: example / fixture / placeholder strings that happen
// to sit under a credential-looking key. It is the rejection vocabulary the
// SAST secret detectors apply (secretLiteralLooksReal), so a body quoting
// `password = changeme` is left intact rather than noisily redacted.
//
// A marker exempts a value only when the value starts with it
// (`your-api-key-here`, `TODO_set_me_later`, `changeme`). The value run is at
// least six characters, so short words such as "test" or "demo" can never be a
// whole value; a real secret that merely contains one (`MyTestPass123`,
// `prod-demo-cluster-7731`) is redacted.
var secretPlaceholderPrefixes = []string{
	"todo", "fixme", "changeme", "placeholder", "example", "sample", "dummy",
	"redacted", "your-", "your_", "<",
}

// looksLikePlaceholder reports whether a value is an obvious non-secret
// placeholder, so the assignment-form redactor can leave it untouched.
func looksLikePlaceholder(val string) bool {
	low := strings.ToLower(strings.TrimSpace(val))
	if low == "" {
		return true
	}
	for _, p := range secretPlaceholderPrefixes {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	// A mask: xxxxxx, ******, ......
	return strings.Trim(low, "x*.") == ""
}

// secretURLCredentialPattern matches the password in a URL's userinfo
// (`https://user:password@host`, as in .git-credentials or a remote URL);
// group 2 is the password.
var secretURLCredentialPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^/\s:@]*:)([^@\s/]{6,})@`)

// RedactSecrets scrubs secrets out of a comment body before it egresses to a
// forge. It reuses the SAST secret-detector vocabulary (the same credential key
// names and placeholder-rejection markers) plus a regex denylist of value-shaped
// credentials (AWS keys, GitHub / OpenAI / Slack tokens, PEM private-key blocks,
// bearer tokens). Every matched secret span is replaced with «redacted»; the
// returned int is the number of distinct spans redacted. A body with no secret
// is returned unchanged with a zero count.
//
// This is the pre-egress gate for posted review comments: a finding body — LLM
// free text or a quoted source line — can carry an inline credential, and the
// finding's identity key already folds the flagged source text in, confirming
// source text flows into findings. RedactSecrets ensures the secret is gone
// before any payload is built or any request is sent.
//
// RedactSecrets treats every assigned value as data, which is right for config
// files and anything else that is not source code. RedactSecretsInCode is the
// variant for quoted source.
func RedactSecrets(body string) (string, int) {
	return redactSecrets(body, false)
}

// RedactSecretsInCode is RedactSecrets for text that quotes source code
// (review comment bodies, source windows): an unquoted value that is a code
// expression (secretCodeValuePattern) is left readable, and ';' ends an
// unquoted value. Literals are redacted exactly as RedactSecrets does.
func RedactSecretsInCode(body string) (string, int) {
	return redactSecrets(body, true)
}

func redactSecrets(body string, code bool) (string, int) {
	if body == "" {
		return body, 0
	}
	hits := 0
	out := body

	// Value-shaped patterns first: they match the secret regardless of framing,
	// so a raw key pasted into prose is caught even with no `key = value` form.
	for _, re := range secretValuePatterns {
		out = re.ReplaceAllStringFunc(out, func(string) string {
			hits++
			return redactPlaceholder
		})
	}

	// Assignment form: redact only the value, and only when it does not look like
	// an obvious placeholder (so example / fixture strings stay readable).
	out = secretURLCredentialPattern.ReplaceAllStringFunc(out, func(m string) string {
		sub := secretURLCredentialPattern.FindStringSubmatch(m)
		if len(sub) < 3 || looksLikePlaceholder(sub[2]) {
			return m
		}
		hits++
		return sub[1] + redactPlaceholder + "@"
	})

	assign := secretAssignPattern
	if code {
		assign = secretAssignCodePattern
	}
	out = assign.ReplaceAllStringFunc(out, func(m string) string {
		sub := assign.FindStringSubmatch(m)
		if len(sub) < 4 || !secretKeyIsCredential(sub[1]) {
			return m
		}
		quoted, value := sub[2] != "", sub[2]+sub[3]
		if looksLikePlaceholder(value) {
			return m
		}
		i := strings.LastIndex(m, value)
		// `:=` is a Go / Makefile assignment, so even config text treats a
		// code-shaped value after it as code; `=` and `:` do so only in code.
		codeSep := strings.HasSuffix(strings.TrimRight(m[:i], " \t"), ":=")
		if !quoted && (code || codeSep) && secretCodeValuePattern.MatchString(value) {
			return m
		}
		hits++
		// Preserve the leading `key<sep>` framing and any closing quote;
		// redact the value span.
		return m[:i] + redactPlaceholder + m[i+len(value):]
	})

	return out, hits
}
