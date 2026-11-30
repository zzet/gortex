// Package secretredact withholds credential values from text before Gortex
// serves or sends it: config files returned by the read tools, source windows,
// search signatures, and review comment bodies posted to a forge.
//
// It has no dependencies inside Gortex so the indexer, the review pipeline and
// the MCP read sinks can all share one vocabulary.
package secretredact

import (
	"regexp"
	"strings"
	"unicode"
)

// Placeholder replaces a withheld value. A reader can still tell a secret was
// present without the secret itself leaving the machine.
const Placeholder = "«redacted»"

// valuePatterns are value-shaped credential matchers: a secret is recognised
// by the SHAPE of the string regardless of any surrounding key name. They are
// high-precision provider formats and key blocks, so Values applies them to
// any file a read tool serves, not only config files. Every pattern is applied.
var valuePatterns = []*regexp.Regexp{
	// PEM private-key block (RSA / EC / OPENSSH / ENCRYPTED / generic) and
	// PGP private-key armor. Matched whole so the armored body is replaced.
	regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?s)-----BEGIN PGP PRIVATE KEY BLOCK-----.*?-----END PGP PRIVATE KEY BLOCK-----`),
	// AWS access-key id (AKIA / ASIA / AGPA / AIDA / AROA …) — 16 trailing A-Z0-9.
	regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA|AIPA|ANPA|ANVA|ABIA|ACCA)[A-Z0-9]{16}\b`),
	// GitHub personal-access / app / refresh / OAuth tokens and fine-grained PATs.
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{40,}\b`),
	// GitLab personal access token.
	regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}\b`),
	// OpenAI-style secret keys (sk-… / sk-proj-…).
	regexp.MustCompile(`\bsk-(?:proj-)?[A-Za-z0-9_-]{20,}\b`),
	// Stripe live secret / restricted keys.
	regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{16,}\b`),
	// Slack tokens and incoming-webhook URLs.
	regexp.MustCompile(`\bxox[abprse]-[A-Za-z0-9-]{10,}\b`),
	regexp.MustCompile(`https://hooks\.slack\.com/services/T[A-Za-z0-9]+/B[A-Za-z0-9]+/[A-Za-z0-9]+`),
	// npm access token.
	regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`),
	// SendGrid API key.
	regexp.MustCompile(`\bSG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}\b`),
	// Google API key.
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	// JWT (three base64url segments).
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
	// Bearer / Authorization token in prose, and an Authorization header with
	// Basic credentials.
	regexp.MustCompile(`(?i)\b(?:bearer|authorization:\s*bearer)\s+[A-Za-z0-9._~+/=-]{12,}`),
	regexp.MustCompile(`(?i)\bauthorization["']?[ \t]*[:=][ \t]*["']?basic[ \t]+[A-Za-z0-9+/=]{8,}`),
}

// assignPattern catches the `name = value` / `name: value` form where the key
// name may read like a credential. It only finds candidates: a key, an
// optional closing quote (JSON / YAML keys), a separator that stays on the
// line, and a value. keyIsCredential then decides on the key's segments, so a
// credential word must be a whole `_` / `-` / `.` / camelCase segment —
// DB_PASSWORD, GITHUB_TOKEN, AWS_ACCESS_KEY_ID, _authToken, clientSecret —
// never part of a longer word (TOKENIZER, tokens_total, passwordless).
//
// Group 1 is the key. Groups 2–5 are a quoted value — TOML triple quotes,
// double, single or backtick quotes, with backslash escapes — which may hold
// spaces. Group 6 is an unquoted value: in config text it runs to the end of
// the line (a value may contain spaces, commas, parentheses or ';'); in code
// it stops at whitespace and statement punctuation.
var (
	assignPattern     = assignRegexp(`[^'"` + "`" + `\s][^\n]*`)
	assignCodePattern = assignRegexp(`[^'"` + "`" + `\s,;)]+`)
)

func assignRegexp(unquoted string) *regexp.Regexp {
	return regexp.MustCompile(
		`(?i)(?:^|[^A-Za-z0-9_.-])([A-Za-z0-9_.-]*?(?:pass|pwd|secret|key|token|auth|credential)[A-Za-z0-9_.-]*)['"]?[ \t]*(?::=|[:=])[ \t]*` +
			`(?:"""([^"]*?)"""|"((?:[^"\\\n]|\\.)*)"|'((?:[^'\\\n]|\\.)*)'|` + "`([^`\\n]*)`" + `|(` + unquoted + `))`,
	)
}

// keySegments splits a key into lower-cased words on `_`, `-`, `.` and
// camelCase boundaries: "AWS_ACCESS_KEY_ID" → aws access key id,
// "_authToken" → auth token, "APIKey" → api key.
func keySegments(key string) []string {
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

// keyPairPrefixes are the words that make a following "key" segment a
// credential: API_KEY, ACCESS_KEY, PRIVATE_KEY, ENCRYPTION_KEY, MASTER_KEY,
// HMAC_KEY, CLIENT_KEY (and client-key-data), AccountKey, …
var keyPairPrefixes = map[string]bool{
	"api": true, "access": true, "private": true, "encryption": true, "signing": true,
	"secret": true, "master": true, "hmac": true, "client": true, "account": true,
	"license": true, "storage": true, "shared": true, "session": true,
}

// KeyIsCredential reports whether a key names a credential: one of its
// segments (or a keyPairPrefixes word followed by "key") is a credential
// word, and its last segment does not turn it into a setting about the
// credential (TOKEN_URL, PASSWORD_FILE, SECRET_NAME, API_KEY_HEADER). "auth"
// counts only as the last segment (REDIS_AUTH, a docker `auth`), and "pwd"
// only beside another segment (DB_PWD), since AUTH_PROVIDER and a bare PWD
// are settings.
func KeyIsCredential(key string) bool {
	segs := keySegments(key)
	if len(segs) == 0 || nonSecretSuffixes[segs[len(segs)-1]] {
		return false
	}
	last := len(segs) - 1
	for i, seg := range segs {
		switch seg {
		case "password", "passwd", "pass", "pgpassword", "passphrase", "secret", "token",
			"credential", "credentials", "apikey", "accesskey", "privatekey",
			"encryptionkey", "signingkey", "masterkey", "accountkey":
			return true
		case "auth":
			if i == last {
				return true
			}
		case "pwd":
			if len(segs) > 1 {
				return true
			}
		}
		if keyPairPrefixes[seg] && i+1 < len(segs) && segs[i+1] == "key" {
			return true
		}
		if numberedPasswordSegment.MatchString(seg) {
			return true
		}
	}
	return false
}

// numberedPasswordSegment matches PASSWORD2, passwd1 and the like.
var numberedPasswordSegment = regexp.MustCompile(`^passw(?:or)?d[0-9]+$`)

// nonSecretSuffixes are trailing key segments that turn a credential-named key
// into a setting about the credential rather than the credential itself:
// TOKEN_URL, PASSWORD_FILE, SECRET_NAME, API_KEY_HEADER.
var nonSecretSuffixes = map[string]bool{
	"url": true, "uri": true, "endpoint": true, "host": true, "file": true, "path": true,
	"dir": true, "name": true, "type": true, "header": true, "length": true, "len": true,
	"min": true, "max": true, "size": true, "ttl": true, "timeout": true, "expiry": true,
	"expires": true, "count": true, "enabled": true, "disabled": true, "required": true,
	"format": true, "prefix": true, "field": true, "param": true, "env": true, "var": true,
	"mode": true, "policy": true, "version": true, "limit": true,
}

// codeValuePattern matches an unquoted value that is a code expression rather
// than a literal: a call or index on an identifier (get_token(request),
// response.json(), os.environ[...]) or a lower-case dotted identifier path
// (self.config.token, process.env.API_KEY). SecretsInCode skips such values;
// config text never does, since `DB_PASSWORD=my.pass.word` is data. A quoted
// value is always a literal.
var codeValuePattern = regexp.MustCompile(
	`^(?:[A-Za-z_$][A-Za-z0-9_$.]*[(\[]|[a-z_$][A-Za-z0-9_$]*(?:\.[A-Za-z_$][A-Za-z0-9_$]*)+$)`,
)

// placeholderWords are the words an obvious non-secret placeholder is made of.
// A value is exempt only when every word in it is one of these
// (`your-api-key-here`, `TODO_set_me_later`, `CHANGEME`, `dummy_value`); a real
// secret that merely starts with or contains one (`example-But-Real-Pass-123`,
// `your-company-prod-token-8472`, `MyTestPass123`) is redacted.
var placeholderWords = map[string]bool{
	"example": true, "your": true, "my": true, "here": true, "changeme": true, "change": true,
	"placeholder": true, "todo": true, "fixme": true, "sample": true, "dummy": true,
	"redacted": true, "xxx": true, "insert": true, "replace": true, "me": true, "set": true,
	"later": true, "the": true, "a": true, "key": true, "token": true, "secret": true,
	"password": true, "pass": true, "value": true, "api": true, "test": true, "fake": true,
	"foo": true, "bar": true, "demo": true, "none": true, "null": true, "empty": true,
	"goes": true, "put": true, "access": true, "auth": true, "credentials": true,
}

// placeholderAngle matches a `<your token>` style placeholder: angle brackets
// around plain words only, so `<Tr0ub4dor&3>` is still a secret.
var placeholderAngle = regexp.MustCompile(`^<[A-Za-z _.-]+>$`)

// LooksLikePlaceholder reports whether a value is an obvious non-secret
// placeholder, so the assignment-form redactor can leave it untouched.
func LooksLikePlaceholder(val string) bool {
	v := strings.TrimSpace(val)
	if v == "" || placeholderAngle.MatchString(v) {
		return true
	}
	low := strings.ToLower(v)
	// A mask: xxxxxx, ******, ......
	if strings.Trim(low, "x*.") == "" {
		return true
	}
	words := strings.FieldsFunc(low, func(r rune) bool { return r == '-' || r == '_' || r == '.' || r == ' ' })
	if len(words) == 0 {
		return false
	}
	for _, w := range words {
		if !placeholderWords[w] {
			return false
		}
	}
	return true
}

// urlCredentialPattern matches the password in a URL's userinfo
// (`https://user:password@host`, `redis://:password@host`, as in
// .git-credentials or a DSN); group 2 is the password, which may be short or
// contain '/'.
var urlCredentialPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^/\s:@]*:)([^@\s]+)@`)

// urlKeyUserPattern matches a DSN whose userinfo is only a long key, such as a
// Sentry DSN (`https://<32 hex>@o1.ingest.sentry.io/1`); group 2 is the key.
var urlKeyUserPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)([A-Za-z0-9_-]{16,})@`)

// Secrets redacts text that is not source code — config files and other data
// — treating every assigned value as data: value-shaped credentials, URL
// userinfo passwords and keys, and the values of credential-named keys. It
// returns the redacted text and the number of spans withheld.
func Secrets(body string) (string, int) {
	return redact(body, false)
}

// SecretsInCode is Secrets for text that quotes source code (review comment
// bodies, source windows): an unquoted value that is a code expression is left
// readable and stops at statement punctuation. Literals are redacted as
// Secrets does.
func SecretsInCode(body string) (string, int) {
	return redact(body, true)
}

// Values redacts only the value-shaped credentials (valuePatterns): the
// high-precision formats a read tool withholds from any file it serves.
func Values(body string) (string, int) {
	hits := 0
	for _, re := range valuePatterns {
		body = re.ReplaceAllStringFunc(body, func(string) string {
			hits++
			return Placeholder
		})
	}
	return body, hits
}

func redact(body string, code bool) (string, int) {
	if body == "" {
		return body, 0
	}
	out, hits := Values(body)
	out = urlCredentialPattern.ReplaceAllStringFunc(out, func(m string) string {
		sub := urlCredentialPattern.FindStringSubmatch(m)
		if len(sub) < 3 || sub[2] == Placeholder || LooksLikePlaceholder(sub[2]) {
			return m
		}
		hits++
		return sub[1] + Placeholder + "@"
	})
	out = urlKeyUserPattern.ReplaceAllStringFunc(out, func(m string) string {
		sub := urlKeyUserPattern.FindStringSubmatch(m)
		if len(sub) < 3 || LooksLikePlaceholder(sub[2]) {
			return m
		}
		hits++
		return sub[1] + Placeholder + "@"
	})
	n := 0
	out, n = redactAssignments(out, code, 0)
	return out, hits + n
}

// redactAssignments redacts the value of every credential-named assignment. A
// candidate whose key is not a credential is searched again inside its value,
// so a connection string such as `STORAGE=…;AccountKey=…` is still found.
func redactAssignments(body string, code bool, depth int) (string, int) {
	re := assignPattern
	if code {
		re = assignCodePattern
	}
	hits := 0
	out := re.ReplaceAllStringFunc(body, func(m string) string {
		sub := re.FindStringSubmatch(m)
		if len(sub) < 7 {
			return m
		}
		quoted := sub[2] + sub[3] + sub[4] + sub[5]
		unquoted := strings.TrimRight(sub[6], " \t\r")
		value := quoted + unquoted
		if value == "" {
			return m
		}
		i := strings.LastIndex(m, value)
		if i < 0 {
			return m
		}
		if !KeyIsCredential(sub[1]) {
			if depth < 3 && unquoted != "" {
				inner, n := redactAssignments(value, code, depth+1)
				hits += n
				return m[:i] + inner + m[i+len(value):]
			}
			return m
		}
		// The placeholder check looks at the first word of an unquoted
		// config value (`your-token-here in the env`), the whole value
		// otherwise.
		placeholder := LooksLikePlaceholder(value)
		if !placeholder && unquoted != "" {
			placeholder = LooksLikePlaceholder(strings.Fields(unquoted)[0])
		}
		if len([]rune(strings.TrimSpace(value))) < 6 || placeholder || value == Placeholder {
			return m
		}
		// `:=` is a Go / Makefile assignment, so even config text treats a
		// code-shaped value after it as code; `=` and `:` do so only in code.
		codeSep := strings.HasSuffix(strings.TrimRight(m[:i], " \t"), ":=")
		if quoted == "" && (code || codeSep) && codeValuePattern.MatchString(value) {
			return m
		}
		hits++
		return m[:i] + Placeholder + m[i+len(value):]
	})
	return out, hits
}
