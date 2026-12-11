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
}

// sourceValuePatterns are the high-precision provider formats and key blocks
// Values withholds from any file a read tool serves, source included: they
// essentially never occur except as real (or test-fixture) credentials.
var sourceValuePatterns = []valuePattern{
	// PEM private-key block (RSA / EC / OPENSSH / ENCRYPTED / generic) and
	// PGP private-key armor, replaced whole (line count preserved).
	{re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)},
	{re: regexp.MustCompile(`(?s)-----BEGIN PGP PRIVATE KEY BLOCK-----.*?-----END PGP PRIVATE KEY BLOCK-----`)},
	// AWS access-key id; AWS's documentation ids end in EXAMPLE.
	{re: regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), keep: func(m string) bool { return strings.HasSuffix(m, "EXAMPLE") }},
	// GitHub personal-access / OAuth / user-to-server / server / refresh
	// tokens and fine-grained PATs.
	{re: regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`)},
	{re: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{40,}\b`)},
	// GitLab personal access token.
	{re: regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}\b`)},
	// OpenAI / Anthropic style secret keys: a known prefix, or a long key
	// with a digit and an upper-case letter (sk-cube-grid is a CSS class).
	{re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}\b`), keep: func(m string) bool {
		if strings.HasPrefix(m, "sk-proj-") || strings.HasPrefix(m, "sk-ant-") {
			return false
		}
		return len(m) < 35 || !strings.ContainsAny(m, "0123456789") || !strings.ContainsAny(m, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	}},
	// Stripe live secret / restricted keys.
	{re: regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{16,}\b`)},
	// Slack tokens and incoming-webhook URLs.
	{re: regexp.MustCompile(`\bxox[abpers]-[A-Za-z0-9-]{10,}\b`)},
	{re: regexp.MustCompile(`https://hooks\.slack\.com/services/T[A-Za-z0-9]+/B[A-Za-z0-9]+/[A-Za-z0-9]+`)},
	// npm access token.
	{re: regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`)},
	// SendGrid API key.
	{re: regexp.MustCompile(`\bSG\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}\b`)},
}

// configValuePatterns are shapes that also appear in ordinary source and docs
// (sample JWTs, `"Bearer " + token`, Google browser keys), so they are only
// applied to config files and to review comment bodies leaving the machine.
var configValuePatterns = []valuePattern{
	// Any sk- key: in a config file it is a key, not a CSS class.
	{re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}\b`)},
	// Google API key.
	{re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
	// JWT (three base64url segments).
	{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)},
	// Bearer token (same line, at least one digit) and an Authorization
	// header with Basic credentials.
	{re: regexp.MustCompile(`(?i)\bbearer[ \t]+[A-Za-z0-9._~+/=-]{12,}`), keep: func(m string) bool {
		return !strings.ContainsAny(m[6:], "0123456789")
	}},
	{re: regexp.MustCompile(`(?i)\bauthorization["']?[ \t]*[:=][ \t]*["']?basic[ \t]+[A-Za-z0-9+/=]{8,}`)},
}

// applyValuePatterns replaces every match of patterns with Placeholder,
// keeping a multi-line match's line count so line numbers stay valid.
func applyValuePatterns(body string, patterns []valuePattern) (string, int) {
	hits := 0
	for _, p := range patterns {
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

// assignKeyPrefix matches a credential-shaped key and its separator; the
// value follows. assignValuePattern appends the value alternation to build
// the full candidate pattern. It only finds candidates: a key, an optional
// closing quote (JSON / YAML keys), a separator that stays on the line, and
// a value. keyIsCredential then decides on the key's segments, so a
// credential word must be a whole `_` / `-` / `.` / camelCase segment —
// DB_PASSWORD, GITHUB_TOKEN, AWS_ACCESS_KEY_ID, _authToken, clientSecret —
// never part of a longer word (TOKENIZER, tokens_total, passwordless).
//
// In the full pattern, group 1 is the key. Groups 2–5 are a quoted value —
// TOML triple quotes, double, single or backtick quotes, with backslash
// escapes — which may hold spaces. Group 6 is an unquoted value: in config
// text it runs to the end of the line (a value may contain spaces, commas,
// parentheses or ';'); in code it stops at whitespace and statement
// punctuation. pairValue reads a value by hand in exactly that grammar.
const assignKeyPrefix = `(?i)(?:^|[^A-Za-z0-9_.-])([A-Za-z0-9_.-]*?(?:pass|pwd|secret|key|token|auth|credential)[A-Za-z0-9_.-]*)['"]?[ \t]*(?::=|[:=])[ \t]*`

const anyKeyPrefix = `(?:^|[^A-Za-z0-9_.$-])([A-Za-z0-9_.$-]+)['"]?[ \t]*(?::=|[:=])[ \t]*`

func assignValuePattern(unquoted string) string {
	return `(?:"""([^"]*?)"""|"((?:[^"\\\n]|\\.)*)"|'((?:[^'\\\n]|\\.)*)'|` + "`([^`\\n]*)`" + `|(` + unquoted + `))`
}

var (
	// assignHeaderPattern and anyKeyAssignHeaderPattern match only the key
	// and separator of the corresponding full pattern, with the leading
	// character optional: redactAssignments enumerates a line's pairs with
	// one FindAll run, which resumes at the previous match's end, so a
	// pair whose key starts immediately there (after the separator's
	// trailing space, which the previous match consumed) needs the empty
	// prefix. A full-pattern match ends at the end of an unquoted value,
	// so finding each pair with it would re-scan the rest of the line
	// every time — quadratic on a long line. A header match is short, and
	// one FindAll run costs a single scan; pairValue then reads the value
	// extent by hand.
	assignHeaderPattern       = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_.-])?([A-Za-z0-9_.-]*?(?:pass|pwd|secret|key|token|auth|credential)[A-Za-z0-9_.-]*)['"]?[ \t]*(?::=|[:=])[ \t]*`)
	anyKeyAssignHeaderPattern = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.$-])?([A-Za-z0-9_.$-]+)['"]?[ \t]*(?::=|[:=])[ \t]*`)
	// anyKeyAssignPattern is the full candidate pattern for every key, not
	// only credential-shaped ones: inside an object under a credential key
	// every entry is checked (schemaStructuralKey).
	anyKeyAssignPattern = regexp.MustCompile(anyKeyPrefix + assignValuePattern(`[^'"`+"`"+`\s][^\n]*`))
)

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

func replaceURLPasswords(body string, re *regexp.Regexp) (string, int) {
	if !strings.Contains(body, "://") {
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
	more := 0
	out, more = applyValuePatterns(out, configValuePatterns)
	hits += more
	out, more = URLPasswords(out)
	hits += more
	out = urlKeyUserPattern.ReplaceAllStringFunc(out, func(m string) string {
		sub := urlKeyUserPattern.FindStringSubmatch(m)
		if len(sub) < 3 || LooksLikePlaceholder(sub[2]) {
			return m
		}
		hits++
		return sub[1] + Placeholder + "@"
	})
	n := 0
	out, n = redactAssignments(out, code, env, false)
	return out, hits + n
}

// redactAssignments withholds credential-named values. A candidate whose
// key is not a credential is searched again inside its value, so a
// connection string such as `STORAGE=…;AccountKey=…` is still found.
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

// redactAssignments withholds credential-named values. under marks text that
// lies inside an object under a credential key: there only schema structural
// keys keep their scalar values (schemaStructuralKey), nested objects get the
// same rule, and every other scalar entry is withheld.
//
// It scans the body once, left to right, judging each pair on its own. An
// unquoted value runs to the end of the line, so it can carry further pairs
// (`"auth": true , "password": "…"`); a kept value is not re-scanned — the
// scan simply resumes at the next pair inside it, so a line holds any number
// of chained pairs with no depth bound. An object or a list of objects under
// a credential key is still entered with the structure rule, one recursive
// call per nesting level over a strictly smaller span.
//
// Pairs are found with one FindAll run of a header-only pattern (key +
// separator) and the value extent is read by pairValue: a full-pattern
// match would run to the end of the line for an unquoted value, so finding
// each pair with it would re-scan the rest of the line every time. The line
// end is found once per line and cached in lineEnd. A pair resumed inside
// another pair's value only sees that value: its own value is capped at
// the enclosing pair's end (limit), as the old code's re-scan of the value
// substring was.
func redactAssignments(body string, code, env bool, under bool) (string, int) {
	headerRe := assignHeaderPattern
	if under {
		headerRe = anyKeyAssignHeaderPattern
	}
	matches := headerRe.FindAllStringSubmatchIndex(body, -1)
	var out strings.Builder
	out.Grow(len(body))
	hits := 0
	pos := 0
	lineEnd := -1
	// limit caps the span a resumed pair's value may run in: when the scan
	// resumes at a pair inside another pair's value, that pair only sees
	// the enclosing value, so its own value ends at the enclosing pair's
	// end (vend). At the top level there is no enclosing pair.
	limit := len(body)
	mi := 0
	for mi < len(matches) {
		loc := matches[mi]
		mi++
		ms, headerEnd := loc[0], loc[1]
		if ms < pos {
			// Inside a quoted, withheld or structured value, already
			// dealt with: the pairs there are not pairs of this scan.
			continue
		}
		if ms >= limit {
			// Past the enclosing pair's value: its cap no longer applies.
			limit = len(body)
		}
		key := body[loc[2]:loc[3]]
		// The line end is the same for every pair on the line, so find it
		// once; pairValue needs it for an unquoted config value.
		if lineEnd < headerEnd {
			if i := strings.IndexByte(body[headerEnd:], '\n'); i < 0 {
				lineEnd = len(body)
			} else {
				lineEnd = headerEnd + i
			}
		}
		start, end, me, quoted, ok := pairValue(body, headerEnd, code, lineEnd, limit)
		if !ok {
			// A header with no value — an unterminated quote, or nothing
			// after the separator — is left as it is, and the scan
			// continues inside it, as the full pattern would.
			out.WriteString(body[pos:headerEnd])
			pos = headerEnd
			continue
		}
		// A command-line flag (`--token=…`) ends at whitespace; the rest
		// of the line can hold further flags, so the scan resumes there.
		vend := end
		flag := false
		if !quoted && strings.HasPrefix(key, "-") {
			if j := strings.IndexAny(body[start:end], " \t"); j >= 0 {
				vend, flag = start+j, true
			}
		}
		value := body[start:vend]
		if value == "" {
			out.WriteString(body[pos:me])
			pos = me
			continue
		}
		// keep leaves the value readable and resumes the scan at the next
		// pair inside it, or after the pair when there is none. A quoted
		// value holds no pairs, and a flag's value ends at whitespace.
		// The next pair inside this value is the next header match
		// starting before the value ends; matches are in order, so it is
		// matches[mi] or there is none. The resumed pair lives inside
		// this value, so its own value is capped at this value's end.
		keep := func() {
			if !quoted {
				if mi < len(matches) && matches[mi][0] < vend {
					out.WriteString(body[pos:matches[mi][0]])
					pos = matches[mi][0]
					limit = vend
					return
				}
			}
			if flag {
				out.WriteString(body[pos:vend])
				pos = vend
				return
			}
			out.WriteString(body[pos:me])
			pos = me
		}
		// redactValue withholds the value. A flag's value ends at
		// whitespace, so the rest of the line is still scanned after it.
		redactValue := func() {
			hits++
			out.WriteString(body[pos:start])
			out.WriteString(Placeholder)
			if flag {
				pos = vend
				return
			}
			out.WriteString(body[vend:me])
			pos = me
		}
		// An object, or a list of objects, under a credential key may be
		// structure — a JSON Schema / OpenAPI property definition such as
		// "password": {"type": "string"} — so it is not withheld whole: its
		// structural entries stay readable and every other scalar entry in
		// it, at any depth, is withheld ("password": {"value": "…"}).
		// Scalars and scalar lists under a credential key stay withheld.
		if !quoted && structuredValue(value) && (under || KeyIsCredential(key)) {
			inner, n := redactAssignments(value, code, env, true)
			hits += n
			out.WriteString(body[pos:start])
			out.WriteString(inner)
			if flag {
				pos = vend
			} else {
				out.WriteString(body[vend:me])
				pos = me
			}
			continue
		}
		if under {
			if schemaStructuralKey(key) {
				// An unquoted value runs to the end of the line and can
				// carry further pairs (`"minLength": 8, "default": "…"`).
				keep()
				continue
			}
			// An obvious non-secret (a placeholder, a reference such as
			// `key: password` naming a Secret's key) is left as everywhere
			// else in the redactor.
			if value == Placeholder || IsNonSecretValue(strings.TrimSpace(value)) {
				keep()
				continue
			}
			redactValue()
			continue
		}
		if !KeyIsCredential(key) {
			keep()
			continue
		}
		// The non-secret check looks at the whole value and, for an
		// unquoted config value, at its first word (`your-token-here in the
		// env`, `${{ secrets.X }} --access public`).
		keepValue := IsNonSecretValue(value)
		if !keepValue && !quoted {
			keepValue = IsNonSecretValue(strings.Fields(value)[0])
		}
		// A quoted human sentence (a locale string under forgot_password) is
		// UI text — except in a dotenv file, where every value is a value.
		if !keepValue && quoted && !env {
			keepValue = sentencePattern.MatchString(strings.TrimSpace(value))
		}
		if len([]rune(strings.TrimSpace(value))) < 6 || keepValue || value == Placeholder {
			keep()
			continue
		}
		// `:=` is a Go / Makefile assignment, so even config text treats a
		// code-shaped value after it as code; `=` and `:` do so only in code.
		codeSep := strings.HasSuffix(strings.TrimRight(body[ms:start], " \t"), ":=")
		if !quoted && (code || codeSep) && codeValuePattern.MatchString(value) {
			keep()
			continue
		}
		redactValue()
	}
	out.WriteString(body[pos:])
	return out.String(), hits
}

// pairValue reads the value starting at vs in body, in the grammar of the
// value groups of the full candidate pattern: a quoted value (TOML triple
// quotes, double, single or backtick quotes, with backslash escapes where
// the pattern allows them), or an unquoted value — to the end of the line in
// config text, to the next whitespace or statement punctuation in code.
// start/end span the value's content (inside the quotes, or trailing
// whitespace trimmed for an unquoted value) and matchEnd is just past the
// value. ok is false when there is no value at all: nothing after the
// separator, an unterminated quote, or a first character the unquoted form
// cannot start with. lineEnd is the index of the newline ending vs's line,
// or len(body). limit caps the value: a pair found inside another pair's
// value only sees that value, so its own value cannot run past the
// enclosing pair's end (a flag's value ends at whitespace, so a pair
// inside it ends there too). At the top level limit is len(body).
func pairValue(body string, vs int, code bool, lineEnd, limit int) (start, end, matchEnd int, quoted, ok bool) {
	if vs >= limit {
		return 0, 0, 0, false, false
	}
	switch body[vs] {
	case '"':
		// Triple quotes first, as in the alternation: the content holds
		// no quote, so the first quote after the opener must open the
		// closer. Otherwise the double-quoted form applies — its value
		// is the empty string between the first two quotes.
		if vs+3 <= limit && strings.HasPrefix(body[vs:limit], `"""`) {
			rest := body[vs+3 : limit]
			if q := strings.IndexByte(rest, '"'); q >= 0 && strings.HasPrefix(rest[q:], `"""`) {
				return vs + 3, vs + 3 + q, vs + 3 + q + 3, true, true
			}
		}
		return scanQuoted(body, vs, '"', limit)
	case '\'':
		return scanQuoted(body, vs, '\'', limit)
	case '`':
		if j := strings.IndexAny(body[vs+1:limit], "`\n"); j >= 0 && body[vs+1+j] == '`' {
			return vs + 1, vs + 1 + j, vs + 1 + j + 1, true, true
		}
		return 0, 0, 0, false, false
	}
	if code {
		// An unquoted code value stops at whitespace or statement
		// punctuation, or at the span's end.
		if j := strings.IndexAny(body[vs:limit], "\"'` \t\n\f\r,;)"); j < 0 {
			return vs, limit, limit, false, true
		} else if j == 0 {
			return 0, 0, 0, false, false
		} else {
			return vs, vs + j, vs + j, false, true
		}
	}
	// An unquoted config value runs to the end of the line, or to the
	// span's end, whichever comes first.
	end = lineEnd
	if limit < end {
		end = limit
	}
	if vs >= end {
		return 0, 0, 0, false, false
	}
	switch body[vs] {
	case ' ', '\t', '\n', '\f', '\r':
		return 0, 0, 0, false, false
	}
	matchEnd = end
	for end > vs && (body[end-1] == ' ' || body[end-1] == '\t' || body[end-1] == '\r') {
		end--
	}
	return vs, end, matchEnd, false, true
}

// scanQuoted reads a double- or single-quoted value starting at vs: the
// content runs to the closing quote, with a backslash escaping the next
// character (but not a newline). An unterminated quote, or one that closes
// past limit, is no value.
func scanQuoted(body string, vs int, quote byte, limit int) (start, end, matchEnd int, quoted, ok bool) {
	i := vs + 1
	for i < limit {
		switch body[i] {
		case '\\':
			if i+1 >= limit || body[i+1] == '\n' {
				return 0, 0, 0, false, false
			}
			i += 2
		case quote:
			return vs + 1, i, i + 1, true, true
		case '\n':
			return 0, 0, 0, false, false
		default:
			i++
		}
	}
	return 0, 0, 0, false, false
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
