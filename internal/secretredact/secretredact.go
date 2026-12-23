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

// valuePattern is one value-shaped credential matcher: a secret recognised by
// the SHAPE of the string regardless of any surrounding key name. keep, when
// set, vetoes a match that only looks like the shape (an AWS documentation
// id, a CSS class that happens to start with sk-).
type valuePattern struct {
	re   *regexp.Regexp
	keep func(match string) bool
	// guard is a cheap necessary condition for the regex to match. It keeps
	// ordinary source from paying for a provider-shaped regex unless its
	// literal prefix is present; a false or uncertain guard only costs a
	// regex run. It never replaces keep or the regex itself.
	guard func(body string) bool
}

// containsAny reports whether body contains one of the literal needles.
func containsAny(body string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(body, needle) {
			return true
		}
	}
	return false
}

// guardContains builds a case-sensitive guard: every regex it protects
// requires its literal prefix.
func guardContains(needles ...string) func(string) bool {
	return func(body string) bool { return containsAny(body, needles...) }
}

// containsFoldASCIIString reports whether s contains lowerNeedle ignoring
// ASCII case. lowerNeedle must be lower-case ASCII. One forward pass with a
// bounded compare at each candidate is linear for fixed guards and allocates
// no lower-case copy.
func containsFoldASCIIString(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := lowerNeedle[0]
	firstUpper := first
	if firstUpper >= 'a' && firstUpper <= 'z' {
		firstUpper -= 'a' - 'A'
	}
	for i := 0; i <= len(s)-n; i++ {
		c := s[i]
		if c != first && c != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			c = s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// guardContainsFold builds an ASCII case-folding guard for a regex written
// with (?i). Go's (?i) uses Unicode simple folding, so the guard is a
// necessary condition only when needle has no ASCII letter with a non-ASCII
// simple-fold equivalent (s/ſ, k/K). Guards for such regexes must use a
// containing literal without those letters: authorization, not basic.
func guardContainsFold(needle string) func(string) bool {
	return func(body string) bool { return containsFoldASCIIString(body, needle) }
}

// sourceValuePatterns are the high-precision provider formats and key blocks
// Values withholds from any file a read tool serves, source included: they
// essentially never occur except as real (or test-fixture) credentials.
var sourceValuePatterns = []valuePattern{
	// PEM private-key block (RSA / EC / OPENSSH / ENCRYPTED / generic) and
	// PGP private-key armor, replaced whole (line count preserved).
	{re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), guard: guardContains("PRIVATE KEY-----")},
	{re: regexp.MustCompile(`(?s)-----BEGIN PGP PRIVATE KEY BLOCK-----.*?-----END PGP PRIVATE KEY BLOCK-----`), guard: guardContains("PGP PRIVATE KEY BLOCK")},
	// AWS access-key id; AWS's documentation ids end in EXAMPLE.
	{re: regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), keep: func(m string) bool { return strings.HasSuffix(m, "EXAMPLE") }, guard: guardContains("AKIA", "ASIA")},
	// GitHub personal-access / OAuth / user-to-server / server / refresh
	// tokens and fine-grained PATs.
	{re: regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`), guard: guardContains("ghp_", "gho_", "ghu_", "ghs_", "ghr_")},
	{re: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{40,}\b`), guard: guardContains("github_pat_")},
	// GitLab personal access token.
	{re: regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}\b`), guard: guardContains("glpat-")},
	// OpenAI / Anthropic style secret keys: a known prefix, or a long key
	// with a digit and an upper-case letter (sk-cube-grid is a CSS class).
	{re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}\b`), guard: guardContains("sk-"), keep: func(m string) bool {
		if strings.HasPrefix(m, "sk-proj-") || strings.HasPrefix(m, "sk-ant-") {
			return false
		}
		return len(m) < 35 || !strings.ContainsAny(m, "0123456789") || !strings.ContainsAny(m, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	}},
	// Stripe live secret / restricted keys.
	{re: regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{16,}\b`), guard: guardContains("sk_live_", "rk_live_")},
	// Slack tokens and incoming-webhook URLs.
	{re: regexp.MustCompile(`\bxox[abpers]-[A-Za-z0-9-]{10,}\b`), guard: guardContains("xox")},
	{re: regexp.MustCompile(`https://hooks\.slack\.com/services/T[A-Za-z0-9]+/B[A-Za-z0-9]+/[A-Za-z0-9]+`), guard: guardContains("hooks.slack.com/services/")},
	// npm access token.
	{re: regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`), guard: guardContains("npm_")},
	// SendGrid API key.
	{re: regexp.MustCompile(`\bSG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}\b`), guard: guardContains("SG.")},
}

// configValuePatterns are shapes that also appear in ordinary source and docs
// (sample JWTs, `"Bearer " + token`, Google browser keys), so they are only
// applied to config files and to review comment bodies leaving the machine.
var configValuePatterns = []valuePattern{
	// Any sk- key: in a config file it is a key, not a CSS class.
	{re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}\b`), guard: guardContains("sk-")},
	// Google API key.
	{re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`), guard: guardContains("AIza")},
	// JWT (three base64url segments).
	{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`), guard: guardContains("eyJ")},
	// Bearer token (same line, at least one digit) and an Authorization
	// header with Basic credentials.
	{re: regexp.MustCompile(`(?i)\bbearer[ \t]+[A-Za-z0-9._~+/=-]{12,}`), guard: guardContainsFold("bearer"), keep: func(m string) bool {
		return !strings.ContainsAny(m[6:], "0123456789")
	}},
	{re: regexp.MustCompile(`(?i)\bauthorization["']?[ \t]*[:=][ \t]*["']?basic[ \t]+[A-Za-z0-9+/=]{8,}`), guard: guardContainsFold("authorization")},
}

// applyValuePatterns replaces every match of patterns with Placeholder,
// keeping a multi-line match's line count so line numbers stay valid.
func applyValuePatterns(body string, patterns []valuePattern) (string, int) {
	hits := 0
	for _, p := range patterns {
		if p.guard != nil && !p.guard(body) {
			continue
		}
		body = p.re.ReplaceAllStringFunc(body, func(m string) string {
			if p.keep != nil && p.keep(m) {
				return m
			}
			hits++
			return Placeholder + strings.Repeat("\n", strings.Count(m, "\n"))
		})
	}
	return body, hits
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
// spaces. Group 6 is only the first character (rune) of an unquoted value: where
// the value ends depends on the mode (unquotedEnd), so the match stays short and
// the scan can go on from the end of the key rather than from the end of the
// line.
var (
	assignPattern     = assignRegexp(`[^'"`+"`"+`\s]`, true)
	assignCodePattern = assignRegexp(`[^'"`+"`"+`\s,;)]`, true)
	// anyKeyAssignPattern is assignPattern for every key, not only
	// credential-shaped ones: inside an object under a credential key every
	// entry is checked (schemaStructuralKey).
	anyKeyAssignPattern = anyKeyRegexp(true)

	// The Mid variants cannot start a key at the very start of the text they
	// search. The scan uses them after a match it has consumed: the character
	// before the resumed position is the end of that match (a closing quote),
	// not the start of a text, so it neither begins a key nor lets one begin
	// right there.
	assignPatternMid       = assignRegexp(`[^'"`+"`"+`\s]`, false)
	assignCodePatternMid   = assignRegexp(`[^'"`+"`"+`\s,;)]`, false)
	anyKeyAssignPatternMid = anyKeyRegexp(false)
)

// valueAlternatives is the value part shared by the assignment patterns;
// unquoted is the class of an unquoted value's first character.
func valueAlternatives(unquoted string) string {
	return `(?:"""([^"]*?)"""|"((?:[^"\\\n]|\\.)*)"|'((?:[^'\\\n]|\\.)*)'|` + "`([^`\\n]*)`" + `|(` + unquoted + `))`
}

// keyStart is what may come before a key: the start of the text, or a character
// that cannot belong to a key.
func keyStart(class string, atStart bool) string {
	if atStart {
		return `(?:^|` + class + `)`
	}
	return `(?:` + class + `)`
}

func assignRegexp(unquoted string, atStart bool) *regexp.Regexp {
	return regexp.MustCompile(
		`(?i)` + keyStart(`[^A-Za-z0-9_.-]`, atStart) +
			`([A-Za-z0-9_.-]*?(?:pass|pwd|secret|key|token|auth|credential)[A-Za-z0-9_.-]*)['"]?[ \t]*(?::=|[:=])[ \t]*` +
			valueAlternatives(unquoted),
	)
}

func anyKeyRegexp(atStart bool) *regexp.Regexp {
	return regexp.MustCompile(
		keyStart(`[^A-Za-z0-9_.$-]`, atStart) +
			`([A-Za-z0-9_.$-]+)['"]?[ \t]*(?::=|[:=])[ \t]*` +
			valueAlternatives(`[^'"`+"`"+`\s]`),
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

// pluralCredentialSegments are the credential words whose plural names a
// list of credentials (api_keys, secrets, passwords). "tokens" is left out:
// max_tokens and tokens_total count tokens, they do not hold any.
var pluralCredentialSegments = map[string]bool{
	"password": true, "passwd": true, "passphrase": true, "secret": true,
	"apikey": true, "accesskey": true, "privatekey": true, "encryptionkey": true,
	"signingkey": true, "masterkey": true, "accountkey": true, "key": true,
}

// singularCredentialSegment maps a plural credential word to its singular.
func singularCredentialSegment(seg string) string {
	if len(seg) > 1 && strings.HasSuffix(seg, "s") && pluralCredentialSegments[seg[:len(seg)-1]] {
		return seg[:len(seg)-1]
	}
	return seg
}

// KeyIsCredential reports whether a key names a credential: one of its
// segments (or a keyPairPrefixes word followed by "key") is a credential
// word, and its last segment does not turn it into a setting about the
// credential (TOKEN_URL, PASSWORD_FILE, SECRET_NAME, API_KEY_HEADER). "auth"
// counts only as the last segment (REDIS_AUTH, a docker `auth`), and "pwd"
// only beside another segment (DB_PWD), since AUTH_PROVIDER and a bare PWD
// are settings.
// A plural credential word (api_keys, secrets, passwords) counts as its
// singular: it names a list of credentials.
func KeyIsCredential(key string) bool {
	segs := keySegments(key)
	if len(segs) == 0 || nonSecretSuffixes[segs[len(segs)-1]] {
		return false
	}
	last := len(segs) - 1
	for i, seg := range segs {
		seg = singularCredentialSegment(seg)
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
		if keyPairPrefixes[seg] && i+1 < len(segs) && singularCredentialSegment(segs[i+1]) == "key" {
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
	"mode": true, "policy": true, "version": true, "limit": true, "ref": true, "id": true,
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

// URLPasswords withholds the password in every URL userinfo
// (`scheme://user:pass@host`, including an empty user or a short password) and
// leaves ordinary URLs without credentials untouched. It is the broad form for
// config files, where the password may contain '/'.
func URLPasswords(body string) (string, int) {
	return replaceURLPasswords(body, urlCredentialPattern)
}

// urlCredentialStrictPattern is the narrower shape for prose, Markdown and
// source: the userinfo comes before the first '/', '?' or '#', the password has
// no '/', and a host follows the '@' (letters, digits, '.', '[', '_', '$', '%',
// '<', '{' or '-'), so `http://host:8080/x@y` and `…?email=a@b` are not
// mistaken for credentials. The password runs to the last '@' before the host.
var urlCredentialStrictPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://[^/\s:@?#]*:)([^\s/?#]+)@([\p{L}\p{N}.\[_$%<{-])`)

// URLPasswordsStrict is URLPasswords for files that are not config files.
func URLPasswordsStrict(body string) (string, int) {
	return replaceURLPasswords(body, urlCredentialStrictPattern)
}

// redactURLKeys withholds a long userinfo-only DSN key. The :// and @ checks
// are necessary conditions for urlKeyUserPattern; both contain no case-
// foldable letters, so ASCII strings.Contains is safe here.
func redactURLKeys(body string) (string, int) {
	if !strings.Contains(body, "://") || !strings.Contains(body, "@") {
		return body, 0
	}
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

func replaceURLPasswords(body string, re *regexp.Regexp) (string, int) {
	if !strings.Contains(body, "://") || !strings.Contains(body, "@") {
		return body, 0
	}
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

// Secrets redacts text that is not source code — config files and other data
// — treating every assigned value as data: value-shaped credentials, URL
// userinfo passwords and keys, and the values of credential-named keys. It
// returns the redacted text and the number of spans withheld.
func Secrets(body string) (string, int) {
	return redact(body, false, false)
}

// SecretsInCode is Secrets for text that quotes source code (review comment
// bodies, source windows): an unquoted value that is a code expression is left
// readable and stops at statement punctuation. Literals are redacted as
// Secrets does.
func SecretsInCode(body string) (string, int) {
	return redact(body, true, false)
}

// Values redacts only the high-precision value-shaped credentials
// (sourceValuePatterns): what a read tool withholds from any file it serves,
// source code included.
func Values(body string) (string, int) {
	return applyValuePatterns(body, sourceValuePatterns)
}

// redact is Secrets / SecretsInCode; env marks dotenv-style text, where a
// quoted sentence is still a value, never a UI string.
func redact(body string, code, env bool) (string, int) {
	if body == "" {
		return body, 0
	}
	out, hits := Values(body)
	out, more := redactAfterValues(out, code, env)
	return out, hits + more
}

func redactAfterValues(out string, code, env bool) (string, int) {
	hits := 0
	more := 0
	out, more = applyValuePatterns(out, configValuePatterns)
	hits += more
	out, more = URLPasswords(out)
	hits += more
	out, more = redactURLKeys(out)
	hits += more
	n := 0
	out, n = redactAssignments(out, code, env, false)
	return out, hits + n
}

// structuredValue reports an unquoted value that opens an object or a list of
// objects.
func structuredValue(value string) bool {
	v := strings.TrimSpace(value)
	if strings.HasPrefix(v, "{") {
		return true
	}
	if rest, ok := strings.CutPrefix(v, "["); ok {
		return strings.HasPrefix(strings.TrimSpace(rest), "{")
	}
	return false
}

// schemaStructuralKeys are the JSON Schema / OpenAPI keys that describe a
// value rather than hold one. Inside an object under a credential key only
// these stay readable; every other scalar entry is withheld.
var schemaStructuralKeys = map[string]bool{
	"type": true, "format": true, "description": true, "title": true, "$ref": true, "$id": true,
	"$schema": true, "items": true, "properties": true, "additionalproperties": true,
	"required": true, "enum": true, "const": true, "pattern": true, "minlength": true,
	"maxlength": true, "minimum": true, "maximum": true, "nullable": true, "readonly": true,
	"writeonly": true, "deprecated": true, "oneof": true, "anyof": true, "allof": true,
	"in": true, "name": true, "schema": true, "style": true, "explode": true,
}

// schemaStructuralKey reports a key schemaStructuralKeys names, or an x-*
// extension.
func schemaStructuralKey(key string) bool {
	k := strings.ToLower(strings.Trim(strings.TrimSpace(key), `"'`))
	return strings.HasPrefix(k, "x-") || schemaStructuralKeys[k]
}

// maxKeepScan bounds how much of an unquoted value the keep checks read. An
// unquoted value runs to the end of the line, so checking it whole at every
// pair of a long chain would read the line once per pair. A value longer than
// this (more than maxKeepScan bytes) is judged by its first word only; it is
// never a placeholder, a reference, a short literal or a code expression, so it
// is withheld unless that word is a non-secret. A value of exactly maxKeepScan
// bytes is still checked whole. The bound is only on the checks: a withheld
// value is always replaced to its real end.
const maxKeepScan = 1024

// stopSet picks which characters end an unquoted value: the end of the line;
// in code whitespace and statement punctuation; for a command-line flag
// (`--token=…`) the first blank.
type stopSet int

const (
	stopLine stopSet = iota
	stopCode
	stopFlag
	stopSets
)

var stopChars = [stopSets]string{stopLine: "\n", stopCode: " \t\n\f\r'\"`,;)", stopFlag: " \t\n"}

// stopCache remembers, per stop set, where the first stop character at or
// after some earlier position is, so a chain of pairs on one long line looks
// for the end of its values once rather than once per pair.
type stopCache struct {
	valid     bool
	from, idx int // no stop character in body[from:idx]; idx is len(body) if none
}

// unquotedEnd returns where the unquoted value that starts at start ends: at
// the first stop character of the set, or at limit, whichever comes first.
// Outside code the trailing blanks of a value that runs to the end of the line
// are dropped.
func unquotedEnd(body string, start, limit int, set stopSet, cache *[stopSets]stopCache) int {
	c := &cache[set]
	if !c.valid || start < c.from || start > c.idx {
		i := strings.IndexAny(body[start:], stopChars[set])
		if i < 0 {
			i = len(body) - start
		}
		*c = stopCache{valid: true, from: start, idx: start + i}
	}
	end := min(c.idx, limit)
	if set != stopCode && (end == limit || body[end] == '\n') {
		for end > start+1 && strings.IndexByte(" \t\r", body[end-1]) >= 0 {
			end--
		}
	}
	return end
}

func pick(first bool, a, b *regexp.Regexp) *regexp.Regexp {
	if first {
		return a
	}
	return b
}

// firstField returns the first whitespace-separated word of v and whether v
// goes on after it.
func firstField(v string) (word string, more bool) {
	t := strings.TrimSpace(v)
	if i := strings.IndexFunc(t, unicode.IsSpace); i >= 0 {
		return t[:i], true
	}
	return t, false
}

// shorterThan reports whether s has fewer than n runes.
func shorterThan(s string, n int) bool {
	for range s {
		if n--; n == 0 {
			return false
		}
	}
	return true
}

// redactAssignments withholds credential-named values in one pass over body.
// The pattern finds the next `key: value` pair; the pair is judged on its own
// and the scan goes on after the value if it was withheld, and from the start
// of the value if it was kept, because a kept unquoted value can hold more
// pairs (`"auth": true , "password": "…"`, or a connection string such as
// `STORAGE=…;AccountKey=…`). However many pairs a line chains there is no depth
// limit, and the search for the next pair never starts over from the line
// start. What a pair's checks read is bounded (maxKeepScan bytes of an
// unquoted value), so a check may read up to that many bytes again for each
// pair.
//
// A kept unquoted value is scanned only inside its own extent: the pattern
// cannot open a quoted value there that runs on past the value's end (a flag
// ending at a blank, a code value ending at punctuation, a line ending at a
// newline — a TOML triple quote could otherwise swallow the next line). The
// ends of the values being scanned are held in bounds, innermost last; when the
// scan reaches one it goes on after it, outside the value.
//
// under marks text that lies inside an object under a credential key: there
// only schema structural keys keep their scalar values (schemaStructuralKey),
// nested objects get the same rule, and every other scalar entry is withheld.
func redactAssignments(body string, code, env, under bool) (string, int) {
	var (
		out    strings.Builder
		hits   int
		copied int // body[:copied] is already in out
		pos    int // where the scan goes on
		// body[pos:structEnd] is inside an object under a credential key.
		structEnd int
		bounds    []int // ends of the kept unquoted values being scanned, innermost last
		// fresh: pos is the start of the text or of a kept unquoted value, where
		// a key may begin; otherwise a match ended just before pos.
		fresh  = true
		stops  [stopSets]stopCache
		isCred map[string]bool // KeyIsCredential memo, by key
	)
	credential := func(key string) bool {
		v, ok := isCred[key]
		if !ok {
			if isCred == nil {
				isCred = make(map[string]bool)
			}
			v = KeyIsCredential(key)
			isCred[key] = v
		}
		return v
	}
	if under {
		structEnd = len(body)
	}
	for pos < len(body) {
		for len(bounds) > 0 && bounds[len(bounds)-1] <= pos {
			bounds = bounds[:len(bounds)-1]
		}
		scanEnd := len(body)
		if len(bounds) > 0 {
			scanEnd = bounds[len(bounds)-1]
		}
		structure := pos < structEnd
		var re *regexp.Regexp
		limit := scanEnd
		switch {
		case structure:
			re, limit = pick(fresh, anyKeyAssignPattern, anyKeyAssignPatternMid), min(structEnd, scanEnd)
		case code:
			re = pick(fresh, assignCodePattern, assignCodePatternMid)
		default:
			re = pick(fresh, assignPattern, assignPatternMid)
		}
		idx := re.FindStringSubmatchIndex(body[pos:limit])
		if idx == nil {
			if limit == len(body) {
				break
			}
			pos, fresh = limit, false
			continue
		}
		for i := range idx {
			if idx[i] >= 0 {
				idx[i] += pos
			}
		}
		key := body[idx[2]:idx[3]]
		// The value is whichever of groups 2–6 matched.
		start, end, quoted := -1, -1, false
		for g := 2; g <= 6; g++ {
			if idx[2*g] >= 0 {
				start, end, quoted = idx[2*g], idx[2*g+1], g < 6
				break
			}
		}
		set := stopLine
		switch {
		case code && !structure:
			set = stopCode // a superset of the blanks that end a flag
		case strings.HasPrefix(key, "-"):
			set = stopFlag
		}
		if !quoted {
			end = unquotedEnd(body, start, limit, set, &stops)
		}
		// value is what the checks read: all of a quoted value, at most
		// maxKeepScan bytes of an unquoted one (whole: it is all of it).
		whole := quoted || end-start <= maxKeepScan
		value := body[start:end]
		if !whole {
			value = body[start : start+maxKeepScan]
		}
		// A flag ends at its first blank but the rest of its line is scanned too,
		// as a region of its own that ends with the line.
		lineEnd := end
		if !quoted && set == stopFlag {
			lineEnd = unquotedEnd(body, start, limit, stopLine, &stops)
		}
		// bound limits the scan to body[:e] from here on.
		top := scanEnd
		bound := func(e int) {
			if e < top {
				bounds = append(bounds, e)
				top = e
			}
		}
		// keep leaves the pair as it is and goes on after a quoted value, inside
		// an unquoted one, which is then scanned only up to its end.
		keep := func() {
			if quoted {
				pos, fresh = idx[1], false
				return
			}
			pos, fresh = start, true
			bound(lineEnd)
			bound(end)
		}
		// withhold replaces the value and goes on after it, keeping the
		// matched value's newline count so line numbers stay valid.
		withhold := func() {
			out.WriteString(body[copied:start])
			out.WriteString(Placeholder)
			if nl := strings.Count(body[start:end], "\n"); nl > 0 {
				out.WriteString(strings.Repeat("\n", nl))
			}
			copied, pos, fresh = end, end, false
			if quoted {
				pos = idx[1]
			} else {
				bound(lineEnd)
			}
			hits++
		}
		if value == "" {
			keep()
			continue
		}
		// An object, or a list of objects, under a credential key may be
		// structure — a JSON Schema / OpenAPI property definition such as
		// "password": {"type": "string"} — so it is not withheld whole: its
		// structural entries stay readable and every other scalar entry in
		// it, at any depth, is withheld ("password": {"value": "…"}).
		// Scalars and scalar lists under a credential key stay withheld.
		if !quoted && structuredValue(value) && (structure || credential(key)) {
			if !structure {
				structEnd = end
			}
			keep()
			continue
		}
		if structure {
			// An unquoted structural value runs to the end of the line and
			// can carry further pairs (`"minLength": 8, "default": "…"`).
			// An obvious non-secret (a placeholder, a reference such as
			// `key: password` naming a Secret's key) is left as everywhere
			// else in the redactor.
			if schemaStructuralKey(key) || (whole && (value == Placeholder || IsNonSecretValue(strings.TrimSpace(value)))) {
				keep()
			} else {
				withhold()
			}
			continue
		}
		// A key that is not a credential keeps its value, which is scanned on
		// for further pairs.
		if !credential(key) {
			keep()
			continue
		}
		// The non-secret check looks at the whole value and, for an
		// unquoted config value, at its first word (`your-token-here in the
		// env`, `${{ secrets.X }} --access public`).
		nonSecret := whole && IsNonSecretValue(value)
		if !nonSecret && !quoted {
			word, more := firstField(value)
			nonSecret = (whole || more) && IsNonSecretValue(word)
		}
		// A quoted human sentence (a locale string under forgot_password) is
		// UI text — except in a dotenv file, where every value is a value.
		if !nonSecret && quoted && !env {
			nonSecret = sentencePattern.MatchString(strings.TrimSpace(value))
		}
		if nonSecret || value == Placeholder || (whole && shorterThan(strings.TrimSpace(value), 6)) {
			keep()
			continue
		}
		// `:=` is a Go / Makefile assignment, so even config text treats a
		// code-shaped value after it as code; `=` and `:` do so only in code.
		codeSep := strings.HasSuffix(strings.TrimRight(body[idx[0]:start], " \t"), ":=")
		if !quoted && whole && (code || codeSep) && codeValuePattern.MatchString(value) {
			keep()
			continue
		}
		withhold()
	}
	if hits == 0 {
		return body, 0
	}
	out.WriteString(body[copied:])
	return out.String(), hits
}

// referencePattern matches a value that refers to a secret held elsewhere
// rather than holding it: ${VAR}, $VAR, ${{ expr }}, {{ template }}, %(name)s,
// #{interp}, <%= erb %>.
var referencePattern = regexp.MustCompile(`^(?:\$\{\{.*\}\}|\$\{[^}]*\}|\$[A-Z_][A-Z0-9_]*|\{\{.*\}\}|%\([A-Za-z0-9_.-]+\)[sdr]|#\{[^}]*\}|<%=?.*%>)(?:\s|$)`)

// nonSecretWords are values a credential-named key takes when it holds a
// setting, not a secret: booleans and the enums auth / fetch options use.
var nonSecretWords = map[string]bool{
	"true": true, "false": true, "yes": true, "no": true, "on": true, "off": true,
	"enabled": true, "disabled": true, "enable": true, "disable": true, "required": true,
	"optional": true, "include": true, "exclude": true, "omit": true, "same-origin": true,
	"none": true, "null": true, "nil": true, "always": true, "never": true, "auto": true,
	"default": true, "basic": true, "bearer": true, "digest": true, "oauth": true, "oauth2": true,
	"jwt": true, "hmac": true, "token": true, "password": true, "secret": true, "inherit": true,
}

// pathRoots are the top-level directories a credential's file path starts
// with; an arbitrary leading slash is not enough (base64 contains '/').
var pathRoots = []string{"/etc/", "/run/", "/var/", "/usr/", "/opt/", "/home/", "/Users/", "/tmp/",
	"/private/", "/srv/", "/mnt/", "/proc/", "/dev/", "/root/", "/secrets/", "/certs/"}

// pathExtPattern matches a file extension on a path's last segment.
var pathExtPattern = regexp.MustCompile(`/[^/\s]*\.[A-Za-z0-9]{1,8}$`)

// base64SecretPattern matches a long base64 run, which is a secret even when
// it happens to start with or contain '/'.
var base64SecretPattern = regexp.MustCompile(`^[A-Za-z0-9+/=]{20,}$`)

// isPathValue reports a file-system path (/etc/ssl/private/client.key,
// ./certs/key.pem, ~/.ssh/id_rsa, C:\keys\a.pfx): where a secret lives, not
// the secret. A long base64 value with mixed case and digits never counts.
func isPathValue(t string) bool {
	if t == "" || strings.ContainsAny(t, " \t") {
		return false
	}
	if base64SecretPattern.MatchString(t) && strings.ContainsAny(t, "0123456789") &&
		strings.ToLower(t) != t && strings.ToUpper(t) != t {
		return false
	}
	switch {
	case strings.HasPrefix(t, "./") || strings.HasPrefix(t, "../") || strings.HasPrefix(t, "~/"):
		return true
	case len(t) > 3 && t[1] == ':' && (t[2] == '\\' || t[2] == '/'):
		return true
	case strings.HasPrefix(t, "/"):
		for _, root := range pathRoots {
			if strings.HasPrefix(t, root) {
				return true
			}
		}
		return pathExtPattern.MatchString(t)
	}
	return false
}

// sentencePattern matches human text such as a locale string under a key like
// forgot_password: three or more words of letters ending in punctuation. It
// only exempts quoted values outside dotenv files (see redactAssignments).
var sentencePattern = regexp.MustCompile(`^[\p{L}'’,]+(?:\s+[\p{L}'’,]+){2,}[.?!…:]$`)

// IsNonSecretValue reports a value that is evidently not a secret even under
// a credential-named key: a placeholder, a reference to a secret held
// elsewhere (${VAR}, $UPPER_CASE, ${{ … }}, {{ … }}, …), a boolean or enum
// setting, or a file path.
func IsNonSecretValue(v string) bool {
	t := strings.TrimSpace(v)
	if LooksLikePlaceholder(t) {
		return true
	}
	if referencePattern.MatchString(t) || nonSecretWords[strings.ToLower(t)] {
		return true
	}
	return isPathValue(t)
}
