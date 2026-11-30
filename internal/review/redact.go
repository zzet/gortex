package review

import (
	"regexp"
	"strings"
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
// The credential word may be any `_` / `-` / `.`-separated segment of the key —
// DB_PASSWORD, GITHUB_TOKEN, AWS_ACCESS_KEY_ID, app.db-password — but never part
// of a longer word (TOKENIZER, tokens_total, passwordless). The key may be quoted
// (JSON / YAML). The key (group 1) and value run (group 2) are captured
// separately so only the value is redacted, leaving the key readable.
var secretAssignPattern = regexp.MustCompile(
	`(?i)(?:^|[^A-Za-z0-9])((?:[A-Za-z0-9]+[_.-])*(?:password|passwd|secret|api[_-]?key|token|aws[_-]?secret(?:[_-]?key)?|access[_-]?key|private[_-]?key)(?:[_.-][A-Za-z0-9]+)*)['"]?\s*[:=]\s*['"` + "`" + `]?([^'"` + "`" + `\s,;)]{6,})['"` + "`" + `]?`,
)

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

// secretKeyNamesSetting reports whether a matched credential key ends in a
// segment that names a property of the credential, not the credential.
func secretKeyNamesSetting(key string) bool {
	low := strings.ToLower(key)
	i := strings.LastIndexAny(low, "_.-")
	if i < 0 {
		return false
	}
	return secretKeyNonSecretSuffixes[low[i+1:]]
}

// secretPlaceholderMarkers are obvious non-secret values the assignment matcher
// must NOT redact: example / fixture / placeholder strings that happen to sit
// under a credential-looking key. This is the same rejection vocabulary the SAST
// secret detectors apply (secretLiteralLooksReal), so a body quoting
// `password = changeme` is left intact rather than noisily redacted.
//
// A marker exempts a value only when it IS the whole value (`password = test`)
// or, for the markers in secretPlaceholderPrefixes, when it opens the value
// (`your-api-key-here`, `TODO_set_me_later`). A real secret that merely contains
// one (`MyTestPass123`, `prod-demo-cluster-7731`) is still redacted.
var secretPlaceholderMarkers = []string{
	"todo", "fixme", "changeme", "placeholder", "example", "your-", "xxx",
	"***", "...", "<", "redacted", "dummy", "sample", "test", "demo", "none", "null",
}

// secretPlaceholderPrefixes are the markers that read as a placeholder even
// with more text after them.
var secretPlaceholderPrefixes = []string{
	"todo", "fixme", "changeme", "placeholder", "example", "your-", "your_", "<",
}

// looksLikePlaceholder reports whether a value is an obvious non-secret
// placeholder, so the assignment-form redactor can leave it untouched.
func looksLikePlaceholder(val string) bool {
	low := strings.ToLower(strings.TrimSpace(val))
	if low == "" {
		return true
	}
	for _, m := range secretPlaceholderMarkers {
		if low == m {
			return true
		}
	}
	for _, p := range secretPlaceholderPrefixes {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	// A mask: xxxxxx, ******, ......
	return strings.Trim(low, "x*.") == ""
}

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
func RedactSecrets(body string) (string, int) {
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
	out = secretAssignPattern.ReplaceAllStringFunc(out, func(m string) string {
		sub := secretAssignPattern.FindStringSubmatch(m)
		if len(sub) < 3 || secretKeyNamesSetting(sub[1]) || looksLikePlaceholder(sub[2]) {
			return m
		}
		hits++
		// Preserve the leading `key<sep>` framing, redact the value span.
		keyPart := m[:strings.LastIndex(m, sub[2])]
		return keyPart + redactPlaceholder
	})

	return out, hits
}
