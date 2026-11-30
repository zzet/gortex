package secretredact

import (
	"path/filepath"
	"regexp"
	"strings"
)

// IsConfigLeafLanguage reports whether a detected parser language code denotes
// a configuration / data-leaf file whose literal values routinely carry
// credentials.
func IsConfigLeafLanguage(lang string) bool {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "yaml", "yml", "toml", "ini", "env", "dotenv", "properties", "java-properties", "hcl", "terraform":
		return true
	}
	return false
}

// IsConfigLeafPath reports whether a path is a configuration / data-leaf file
// by extension or basename: config formats (yaml, toml, ini, dotenv,
// properties, …) and files named like credential stores — .env variants, key
// material, credentials / secrets files, tool credential files (.npmrc, .netrc,
// .pgpass, .htpasswd, docker / kube / aws / vault / terraform config), and
// cloud-credential JSON (service accounts, client secrets, appsettings).
func IsConfigLeafPath(path string) bool {
	return isConfigFormatPath(path) || IsSecretNamedPath(path)
}

func isConfigFormatPath(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	switch filepath.Ext(base) {
	case ".yaml", ".yml", ".toml", ".ini", ".env", ".cfg", ".conf", ".properties", ".tfvars", ".hcl":
		return true
	}
	switch base {
	case "dockerfile", "makefile", ".gitignore", ".dockerignore":
		return true
	}
	return false
}

// IsSecretNamedPath reports whether a path reads like a file that holds
// credentials.
func IsSecretNamedPath(path string) bool {
	slash := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(slash)
	ext := filepath.Ext(base)
	switch {
	case isKeyMaterialPath(base):
		return true
	case base == ".env" || base == ".envrc" || strings.HasPrefix(base, ".env."):
		return true
	case base == ".npmrc" || base == ".pypirc" || base == ".git-credentials" || isNetrcPath(base):
		return true
	case base == ".htpasswd" || base == ".pgpass" || base == ".my.cnf" || base == ".vault-token" ||
		base == ".terraformrc" || base == ".dockercfg" || base == "kubeconfig" || base == "nuget.config" ||
		base == "settings.xml":
		return true
	case ext == ".tfvars" || ext == ".tfstate" || strings.HasSuffix(base, ".tfstate.backup"):
		return true
	case strings.HasSuffix(slash, "/.kube/config") || slash == ".kube/config" ||
		strings.HasSuffix(slash, "/kube/config") || slash == "kube/config" ||
		strings.HasSuffix(slash, "/.aws/config") || slash == ".aws/config" ||
		strings.HasSuffix(slash, "/.docker/config.json") || slash == ".docker/config.json" ||
		strings.HasSuffix(slash, "/docker/config.json") || slash == "docker/config.json":
		return true
	case ext == ".json" && (strings.HasPrefix(base, "appsettings") || strings.HasPrefix(base, "client_secret") ||
		strings.Contains(base, "service-account") || strings.Contains(base, "service_account") ||
		strings.Contains(base, "serviceaccount")):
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

// isKeyMaterialPath reports private-key files: *.pem, *.key, *.ppk, *.asc,
// *.p8, and ssh's id_rsa / id_ed25519 / id_ecdsa / id_dsa (not their .pub).
func isKeyMaterialPath(base string) bool {
	switch filepath.Ext(base) {
	case ".pem", ".key", ".ppk", ".asc", ".p8":
		return true
	}
	for _, name := range []string{"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa"} {
		if base == name {
			return true
		}
	}
	return false
}

func isNetrcPath(base string) bool {
	return base == ".netrc" || base == "_netrc"
}

// LooksLikeServiceAccountJSON reports JSON content shaped like a cloud
// credential file (a private key or a service-account type), so a read sink
// can treat it as a config leaf whatever the file is called.
func LooksLikeServiceAccountJSON(content string) bool {
	return strings.Contains(content, `"private_key"`) || strings.Contains(content, `"type": "service_account"`) ||
		strings.Contains(content, `"type":"service_account"`)
}

var (
	// netrcPasswordPattern matches a netrc `password <token>`, the token on
	// the same or a following line; group 1 keeps the keyword and spacing.
	netrcPasswordPattern = regexp.MustCompile(`(\bpassword[ \t\r\n]+)(\S+)`)
	// tfstateValuePattern matches every "value": "<string>" in a Terraform
	// state file, which stores resolved secrets in plain text.
	tfstateValuePattern = regexp.MustCompile(`("value"[ \t]*:[ \t]*")((?:[^"\\]|\\.)*)(")`)
	// ppkPrivatePattern matches the private block of a PuTTY key file.
	ppkPrivatePattern = regexp.MustCompile(`(?s)(Private-Lines:[^\n]*\n)(.*?)(\nPrivate-MAC|\z)`)
	// kubeSecretPattern recognises a Kubernetes Secret manifest.
	kubeSecretPattern = regexp.MustCompile(`(?m)^kind:[ \t]*Secret[ \t]*$`)
	// yamlKeyOnlyPattern matches a mapping key whose value is on the next
	// lines (`password:`, `password: |`, `"password":`); group 1 is the
	// indent, group 2 the key.
	yamlKeyOnlyPattern = regexp.MustCompile(`^([ \t]*)(?:- |\{[ \t]*)?["']?([A-Za-z0-9_.-]+)["']?[ \t]*:[ \t]*(?:[|>][-+0-9]*)?[ \t]*(?:#.*)?$`)
	// yamlDataPattern matches a Secret's data: / stringData: key; group 2 is
	// the key.
	yamlDataPattern = regexp.MustCompile(`^([ \t]*)(data|stringData)[ \t]*:[ \t]*$`)
	// base64ValuePattern matches a base64-encoded value as a Secret's data:
	// holds it.
	base64ValuePattern = regexp.MustCompile(`^[A-Za-z0-9+/]{12,}={0,2}$`)
	// yamlEntryPattern splits an indented line into indent, an optional list
	// marker and / or key, and the value.
	yamlEntryPattern = regexp.MustCompile(`^([ \t]*)((?:- )?(?:["']?[A-Za-z0-9_.-]+["']?[ \t]*:[ \t]*)?)(.*)$`)
)

// ConfigLeaf withholds secret-shaped values from a config file's text while
// keeping benign keys and values readable. It is Secrets plus the formats a
// path identifies: netrc password tokens, htpasswd and pgpass password fields,
// Terraform state values, PuTTY private blocks, unarmored key material, a
// Kubernetes Secret's data, and YAML / JSON values that sit on the lines after
// a credential key (block scalars, next-line values, list items).
func ConfigLeaf(path, body string) (string, int) {
	out, hits := Secrets(body)
	base := strings.ToLower(filepath.Base(filepath.ToSlash(path)))
	count := func(n int) { hits += n }
	switch {
	case isNetrcPath(base):
		out = replaceGroup(netrcPasswordPattern, out, 2, count)
	case base == ".htpasswd":
		out = redactFields(out, ":", 1, count)
	case base == ".pgpass":
		out = redactFields(out, ":", 4, count)
	case strings.HasSuffix(base, ".tfstate") || strings.HasSuffix(base, ".tfstate.backup"):
		out = replaceGroup(tfstateValuePattern, out, 2, count)
	case strings.HasSuffix(base, ".ppk"):
		out = replaceGroup(ppkPrivatePattern, out, 2, count)
	}
	if isKeyMaterialPath(base) && hits == 0 && strings.TrimSpace(out) != "" && !strings.Contains(out, "-----BEGIN") {
		// Unarmored key material (base64 DER, a bare token): withhold it all.
		return Placeholder + "\n", 1
	}
	out, n := redactFollowingLines(out, kubeSecretPattern.MatchString(out))
	return out, hits + n
}

// replaceGroup replaces capture group g of every match of re with Placeholder.
func replaceGroup(re *regexp.Regexp, s string, g int, count func(int)) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		idx := re.FindStringSubmatchIndex(m)
		if idx == nil || idx[2*g] < 0 || idx[2*g+1]-idx[2*g] == 0 {
			return m
		}
		value := m[idx[2*g]:idx[2*g+1]]
		if value == Placeholder || LooksLikePlaceholder(value) {
			return m
		}
		count(1)
		return m[:idx[2*g]] + Placeholder + m[idx[2*g+1]:]
	})
}

// redactFields replaces field index f (0-based, sep-separated) of every
// non-comment line, keeping everything after it.
func redactFields(s, sep string, f int, count func(int)) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		parts := strings.SplitN(line, sep, f+2)
		if len(parts) <= f || strings.TrimSpace(parts[f]) == "" || parts[f] == Placeholder {
			continue
		}
		parts[f] = Placeholder
		lines[i] = strings.Join(parts, sep)
		count(1)
	}
	return strings.Join(lines, "\n")
}

// redactFollowingLines handles values that YAML (and multi-line JSON) puts on
// the lines after their key: under a credential key (`password: |`,
// `password:` then the value, `"password":` then a quoted value, or a list of
// tokens), and every value under a Secret's data: or stringData:. Lines indented deeper than the key (or list items at its
// indent) are its value; a nested `key: value` under a credential key is left
// to the assignment pass.
func redactFollowingLines(s string, kubeSecret bool) (string, int) {
	lines := strings.Split(s, "\n")
	hits := 0
	for i := 0; i < len(lines); i++ {
		// data: values are withheld when the text is a Secret manifest, or —
		// for a fragment such as one symbol's source, where the kind line is
		// out of view — when they are base64 as a Secret stores them.
		// stringData: exists only on Secrets.
		indent, data, onlyBase64 := "", false, false
		if m := yamlKeyOnlyPattern.FindStringSubmatch(lines[i]); m != nil && KeyIsCredential(m[2]) {
			indent = m[1]
		} else if m := yamlDataPattern.FindStringSubmatch(lines[i]); m != nil {
			indent, data = m[1], true
			onlyBase64 = !kubeSecret && m[2] == "data"
		} else {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			line := lines[j]
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			lineIndent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			item := strings.HasPrefix(trimmed, "- ")
			if len(lineIndent) < len(indent) || (len(lineIndent) == len(indent) && !item) {
				break
			}
			e := yamlEntryPattern.FindStringSubmatch(line)
			if e == nil {
				break
			}
			hasKey := strings.Contains(e[2], ":")
			if hasKey && !data {
				continue
			}
			value := strings.TrimSpace(e[3])
			value = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(value, "}"), ","))
			value = strings.Trim(value, `"'`)
			if value == "" || value == Placeholder || LooksLikePlaceholder(value) || (onlyBase64 && !base64ValuePattern.MatchString(value)) {
				continue
			}
			lines[j] = e[1] + e[2] + Placeholder
			hits++
		}
	}
	return strings.Join(lines, "\n"), hits
}

// mappingValuePattern matches a `key: value` / `key = value` line; group 1 is
// the key and separator, group 2 the value.
var mappingValuePattern = regexp.MustCompile(`(?m)^([ \t]*(?:- )?["']?[A-Za-z0-9_.-]+["']?[ \t]*[:=][ \t]*)(\S[^\n]*?)[ \t]*$`)

// MappingValues withholds the value of every `key: value` line, whatever the
// key is called. It is for text known to be secret data — a Kubernetes
// Secret's data entries — where the key names a datum, not a credential.
func MappingValues(body string) (string, int) {
	hits := 0
	out := mappingValuePattern.ReplaceAllStringFunc(body, func(m string) string {
		sub := mappingValuePattern.FindStringSubmatch(m)
		if len(sub) < 3 || sub[2] == Placeholder || strings.HasPrefix(sub[2], "#") || LooksLikePlaceholder(sub[2]) {
			return m
		}
		hits++
		return sub[1] + Placeholder
	})
	return out, hits
}
