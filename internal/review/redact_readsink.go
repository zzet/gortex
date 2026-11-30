package review

import (
	"path/filepath"
	"regexp"
	"strings"
)

// IsConfigLeafLanguage reports whether a detected parser language code denotes a
// configuration / data-leaf file — one whose literal values (yaml, toml, ini,
// dotenv, properties) routinely carry credentials. It is the language-keyed
// companion to IsConfigLeafPath: a read sink that has a detected language but an
// ambiguous path can still classify the buffer.
func IsConfigLeafLanguage(lang string) bool {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "yaml", "yml", "toml", "ini", "env", "dotenv", "properties", "java-properties":
		return true
	}
	return false
}

// IsConfigLeafPath reports whether a path is a configuration / data-leaf file by
// extension or basename. It is the exported entry point over the internal
// isConfigPath classifier, so the extension / basename set stays a single source
// of truth shared with the review pipeline. Read sinks also treat secret-named
// files as config leaves — .env variants (.env.local, .envrc), key material
// (*.pem, *.key) and credentials / secrets files — so their secret-shaped
// values are withheld by default too.
func IsConfigLeafPath(path string) bool {
	return isConfigPath(path) || isSecretNamedPath(path)
}

// isSecretNamedPath reports whether a basename reads like a file that holds
// credentials.
func isSecretNamedPath(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	ext := filepath.Ext(base)
	switch {
	case ext == ".pem" || ext == ".key":
		return true
	case base == ".env" || base == ".envrc" || strings.HasPrefix(base, ".env."):
		return true
	case base == ".npmrc" || base == ".pypirc" || base == ".git-credentials" || isNetrcPath(base):
		return true
	case strings.HasPrefix(base, "credentials") || strings.HasPrefix(base, "secrets"):
		// Data files only: secrets.go or credentials.py is source code.
		switch ext {
		case "", ".json", ".yaml", ".yml", ".toml", ".ini", ".txt", ".conf", ".cfg", ".properties", ".xml":
			return true
		}
	}
	return false
}

// RedactConfigLeaf withholds secret-shaped values from a config-leaf file body
// while keeping benign keys and values readable, returning the redacted body and
// the count of values withheld. It is the single chokepoint the content-serving
// read sinks call before returning a config-leaf file's contents; it reuses the
// value-shape redactor, so an obvious placeholder (changeme / example / ...) is
// left intact.
func RedactConfigLeaf(body string) (string, int) {
	return RedactSecrets(body)
}

// RedactConfigLeafFile is RedactConfigLeaf with the file's path, so formats
// that are not `key = value` can be handled too: a .netrc / _netrc file's
// `password <value>` tokens are withheld as well.
func RedactConfigLeafFile(path, body string) (string, int) {
	out, hits := RedactSecrets(body)
	if isNetrcPath(strings.ToLower(filepath.Base(path))) {
		out = netrcPasswordPattern.ReplaceAllStringFunc(out, func(m string) string {
			sub := netrcPasswordPattern.FindStringSubmatch(m)
			if len(sub) < 3 || sub[2] == redactPlaceholder {
				return m
			}
			hits++
			return sub[1] + redactPlaceholder
		})
	}
	return out, hits
}

// netrcPasswordPattern matches a netrc `password <token>`; group 1 keeps the
// keyword and its spacing.
var netrcPasswordPattern = regexp.MustCompile(`(\bpassword[ \t]+)(\S+)`)

func isNetrcPath(base string) bool {
	return base == ".netrc" || base == "_netrc"
}
