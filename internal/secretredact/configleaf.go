package secretredact

import (
	"bytes"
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
// properties, HCL / Terraform, …) and files named like credential stores — .env variants, key
// material, credentials / secrets files, tool credential files (.npmrc, .netrc,
// .pgpass, .htpasswd, docker / kube / aws / vault / terraform config), and
// cloud-credential JSON (service accounts, client secrets, appsettings).
func IsConfigLeafPath(path string) bool {
	return isConfigFormatPath(path) || IsSecretNamedPath(path)
}

func isConfigFormatPath(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	switch filepath.Ext(base) {
	case ".yaml", ".yml", ".toml", ".ini", ".env", ".cfg", ".conf", ".properties", ".tf", ".tofu", ".tfvars", ".hcl":
		return true
	}
	switch base {
	case "dockerfile", "makefile", ".gitignore", ".dockerignore", "kustomization":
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

// isKeyMaterialPath reports private-key files: *.pem, *.key, *.ppk, *.p8,
// and ssh's id_rsa / id_ed25519 / id_ecdsa / id_dsa (not their .pub). An .asc
// file is usually AsciiDoc; an armored PGP key in one is caught by its shape.
func isKeyMaterialPath(base string) bool {
	switch filepath.Ext(base) {
	case ".pem", ".key", ".ppk", ".p8":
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
	return strings.Contains(content, `"private_key"`) || serviceAccountTypePattern.MatchString(content)
}

// serviceAccountTypePattern matches the service-account type member with at
// most one space after the colon. It is a pattern, not a literal, so secret
// scanners do not mistake the detector for a credential file.
var serviceAccountTypePattern = regexp.MustCompile(`"type": ?"service_account"`)

var (
	// netrcPasswordPattern matches a netrc `password <token>`, the token on
	// the same or a following line; group 1 keeps the keyword and spacing.
	netrcPasswordPattern = regexp.MustCompile(`(\bpassword[ \t\r\n]+)(\S+)`)
	// tfstateValuePattern matches every "value": "<string>" in a Terraform
	// state file, which stores resolved secrets in plain text.
	tfstateValuePattern = regexp.MustCompile(`("value"[ \t]*:[ \t]*")((?:[^"\\]|\\.)*)(")`)
	// ppkPrivatePattern matches the private block of a PuTTY key file.
	ppkPrivatePattern = regexp.MustCompile(`(?s)(Private-Lines:[^\n]*\n)(.*?)(\nPrivate-MAC|\z)`)
	// kubeSecretPattern recognises a Kubernetes Secret manifest, in YAML or JSON,
	// on its own or as an item of a list; group 1 is what precedes the key.
	kubeSecretPattern = regexp.MustCompile(`(?m)^([ \t]*(?:-[ \t]+)?)["']?kind["']?[ \t]*:[ \t]*["']?Secret["']?[ \t]*,?[ \t]*(?:#.*)?\r?$`)
	// yamlKeyOnlyPattern matches a mapping key whose value is on the next
	// lines (`password:`, `password: |`, `"password":`, `"password": {`);
	// group 1 is the indent, group 2 the key.
	yamlKeyOnlyPattern = regexp.MustCompile(`^([ \t]*)(?:- |\{[ \t]*)?["']?([A-Za-z0-9_.-]+)["']?[ \t]*:[ \t]*(?:[|>][-+0-9]*|[{\[])?[ \t]*(?:#.*)?$`)
	// yamlDataPattern matches a Secret's data: / stringData: key; group 1 is what
	// precedes it, group 2 the key, group 3 what follows a brace on the same line.
	yamlDataPattern = regexp.MustCompile(`^([ \t]*(?:-[ \t]+)?)["']?(data|stringData)["']?[ \t]*:[ \t]*(?:&[^ \t]+[ \t]*)?(?:#.*|\{[ \t]*(?:#.*|([^ \t#].*))?)?$`)
	// topKindPattern matches a top-level kind: key; group 1 is set for a ConfigMap.
	topKindPattern = regexp.MustCompile(`^["']?kind["']?[ \t]*:(?:[ \t]*["']?(ConfigMap)["']?[ \t]*(?:#.*)?\r?$)?`)
	// yamlEntryPattern splits an indented line into indent, an optional list
	// marker and / or key, and the value.
	yamlEntryPattern = regexp.MustCompile(`^([ \t]*)((?:- )?(?:["']?[A-Za-z0-9_.-]+["']?[ \t]*:[ \t]*)?)(.*)$`)
)

// ConfigLeaf withholds secret-shaped values from a config file's text while
// keeping benign keys and values readable. It is Secrets plus the formats a
// path identifies: netrc password tokens, htpasswd and pgpass password fields,
// Terraform state values, PuTTY private blocks, unarmored key material, a
// Kubernetes Secret's data, and YAML / JSON values that sit on the lines after
// a credential key (block scalars, next-line values, list items), plus
// multiline TOML strings, HCL heredocs, and quoted dotenv values.
func ConfigLeaf(path, body string) (string, int) {
	base := strings.ToLower(filepath.Base(filepath.ToSlash(path)))
	env := isDotenv(base)
	// Withhold private-key blocks before inspecting the surrounding config
	// syntax, then handle multiline values before scanning assignments.
	out, hits := Values(body)
	out, n := redactMultiline(base, out)
	hits += n
	out, n = redactAfterValues(out, false, env)
	hits += n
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
	}
	if strings.Contains(out, "PuTTY-User-Key-File") {
		out = replaceGroup(ppkPrivatePattern, out, 2, count)
	}
	if isKeyMaterialPath(base) && hits == 0 && looksLikeBareKeyMaterial(out) {
		// Unarmored key material (base64 DER): withhold every non-empty line
		// while keeping the file's line count so windowed offsets stay aligned.
		return redactBareKeyMaterialLines(out), 1
	}
	out, n = redactFollowingLines(out)
	return out, hits + n
}

// kubeSecretData returns the lines with the data: and stringData: keys of the
// Secrets in lines: the keys next to a `kind: Secret`. An API description that
// only names the kind has none. For a manifest that is not nested, all is true
// and every such key of the file counts but the ones in at, which are ConfigMaps'.
func kubeSecretData(lines []string) (at map[int]bool, all bool) {
	at = map[int]bool{}
	scanned := map[int]int{} // by column, the end of the last object looked at
	for i, line := range lines {
		if !strings.Contains(line, "Secret") {
			continue
		}
		m := kubeSecretPattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		column := len(m[1])
		if column == 0 {
			return configMapData(lines), true
		}
		if i < scanned[column] {
			continue
		}
		mark := func(j int) {
			if d := yamlDataPattern.FindStringSubmatch(strings.TrimSuffix(lines[j], "\r")); d != nil && len(d[1]) == column {
				at[j] = true
			}
		}
		// Up to the first line of the object, which can be a list item.
		for j := i; j >= 0; j-- {
			indent, key, blank := lineColumns(lines[j])
			if blank {
				continue
			}
			if key < column {
				break
			}
			mark(j)
			if indent < column {
				break
			}
		}
		j := i + 1
		for ; j < len(lines); j++ {
			indent, _, blank := lineColumns(lines[j])
			if blank {
				continue
			}
			if indent < column {
				break
			}
			mark(j)
		}
		scanned[column] = j
	}
	return at, false
}

// configMapData returns the lines with the top-level data: key of the YAML
// documents in lines that are a ConfigMap and name no other top-level kind and no
// Secret at all.
func configMapData(lines []string) map[int]bool {
	at := map[int]bool{}
	for start := 0; start < len(lines); {
		end := start + 1
		for end < len(lines) && !isDocumentStart(lines[end]) {
			end++
		}
		maps, kinds := 0, 0
		for _, line := range lines[start:end] {
			if m := topKindPattern.FindStringSubmatch(line); m != nil {
				kinds++
				if m[1] != "" {
					maps++
				}
			} else if strings.Contains(line, "Secret") && kubeSecretPattern.MatchString(line) {
				kinds++
			}
		}
		for i := start; i < end && maps == 1 && kinds == 1; i++ {
			if m := yamlDataPattern.FindStringSubmatch(strings.TrimSuffix(lines[i], "\r")); m != nil && m[1] == "" {
				at[i] = true
			}
		}
		start = end
	}
	return at
}

// isDocumentStart reports a line that begins a new YAML document.
func isDocumentStart(line string) bool {
	rest, ok := strings.CutPrefix(line, "---")
	return ok && (strings.TrimSpace(rest) == "" || rest[0] == ' ' || rest[0] == '\t')
}

// lineColumns returns the width of a line's leading space, the column of its key
// (after the marker, if a list item starts there), and whether the line has no
// content of its own: empty, a comment or a template action.
func lineColumns(line string) (indent, key int, blank bool) {
	rest := strings.TrimLeft(line, " \t")
	indent = len(line) - len(rest)
	key = indent
	if strings.HasPrefix(rest, "- ") {
		key = len(line) - len(strings.TrimLeft(rest[1:], " \t"))
	}
	return indent, key, strings.TrimSpace(rest) == "" || rest[0] == '#' || strings.HasPrefix(rest, "{{")
}

// NeedsWholeFileRedaction reports whether a full non-binary file buffer may
// carry multi-line secret context that a per-window redaction pass alone could
// miss: PEM/PGP private-key blocks, PuTTY private blocks, triple-quoted TOML
// assignments, bare base64 key-material files, netrc/tfstate multi-line entries,
// Kubernetes Secret manifests, or YAML/JSON credential keys whose values span
// following lines.
//
// When configLeaf is false (ordinary source/doc files), only PEM/PGP armor can
// cross line boundaries in Values + URLPasswordsStrict, so files without a
// private-key marker return false after a bytes.Contains scan with zero string
// copies or allocations. Certificates and public keys are not secret.
func NeedsWholeFileRedaction(path string, raw []byte, configLeaf bool) bool {
	if len(raw) == 0 {
		return false
	}
	if bytes.Contains(raw, []byte("-----BEGIN")) && bytes.Contains(raw, []byte("PRIVATE KEY")) {
		return true
	}
	if !configLeaf {
		return false
	}
	base := strings.ToLower(filepath.Base(filepath.ToSlash(path)))
	if isKeyMaterialPath(base) || isNetrcPath(base) ||
		strings.HasSuffix(base, ".tfstate") || strings.HasSuffix(base, ".tfstate.backup") {
		return true
	}
	if bytes.Contains(raw, []byte("PuTTY-User-Key-File")) || bytes.Contains(raw, []byte(`"""`)) || MayContainMultilineConfig(path, raw) {
		return true
	}
	if bytes.IndexByte(raw, ':') < 0 {
		return false
	}
	if bytes.Contains(raw, []byte("Secret")) && kubeSecretPattern.Match(raw) {
		return true
	}
	return hasMultilineCredentialKey(raw)
}

var credentialKeyStemsASCII = [...]string{
	"pass", "pwd", "secret", "key", "token", "auth", "credential",
}

func hasMultilineCredentialKey(raw []byte) bool {
	for len(raw) > 0 {
		var line []byte
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			line, raw = raw[:nl], raw[nl+1:]
		} else {
			line, raw = raw, nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 || !isYAMLKeyOnlySuffix(line[colon+1:]) {
			continue
		}
		if !containsAnyCredentialStemASCII(line[:colon]) {
			continue
		}
		if m := yamlKeyOnlyPattern.FindSubmatch(line); m != nil && KeyIsCredential(string(m[2])) {
			return true
		}
	}
	return false
}

func isYAMLKeyOnlySuffix(after []byte) bool {
	i := 0
	for i < len(after) && (after[i] == ' ' || after[i] == '\t') {
		i++
	}
	if i < len(after) {
		switch after[i] {
		case '{', '[':
			i++
		case '|', '>':
			i++
			for i < len(after) && (after[i] == '-' || after[i] == '+' || (after[i] >= '0' && after[i] <= '9')) {
				i++
			}
		}
	}
	for i < len(after) && (after[i] == ' ' || after[i] == '\t') {
		i++
	}
	return i == len(after) || after[i] == '#'
}

func containsAnyCredentialStemASCII(b []byte) bool {
	for _, stem := range credentialKeyStemsASCII {
		if containsFoldASCII(b, stem) {
			return true
		}
	}
	return false
}

func containsFoldASCII(haystack []byte, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 || len(haystack) < n {
		return false
	}
	for i := 0; i <= len(haystack)-n; i++ {
		match := true
		for j := 0; j < n; j++ {
			c := haystack[i+j]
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

// looksLikeBareKeyMaterial reports text that is only base64 lines of key
// material, with no armor around it.
func looksLikeBareKeyMaterial(s string) bool {
	lines := 0
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !base64LinePattern.MatchString(line) {
			return false
		}
		lines++
	}
	return lines > 0
}

var base64LinePattern = regexp.MustCompile(`^[A-Za-z0-9+/]{16,}={0,2}$`)

func redactBareKeyMaterialLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "" {
			lines[i] = Placeholder
		}
	}
	return strings.Join(lines, "\n")
}

// replaceGroup replaces capture group g of every match of re with Placeholder,
// keeping a multi-line match's newline count so line numbers stay valid.
func replaceGroup(re *regexp.Regexp, s string, g int, count func(int)) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		idx := re.FindStringSubmatchIndex(m)
		if idx == nil || idx[2*g] < 0 || idx[2*g+1]-idx[2*g] == 0 {
			return m
		}
		value := m[idx[2*g]:idx[2*g+1]]
		if value == Placeholder || IsNonSecretValue(value) {
			return m
		}
		count(1)
		return m[:idx[2*g]] + Placeholder + strings.Repeat("\n", strings.Count(value, "\n")) + m[idx[2*g+1]:]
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
func redactFollowingLines(s string) (string, int) {
	lines := strings.Split(s, "\n")
	secretData, everyData := kubeSecretData(lines) // with everyData, secretData holds the exceptions
	hits := 0
	// The end of the last value handled for a credential key and for data:. A key
	// inside such a value needs no pass of its own, and one for every item of a
	// long list would take quadratic time.
	keyEnd, dataEnd := 0, 0
	for i := 0; i < len(lines); i++ {
		// data: / stringData: values are withheld only inside a Secret
		// manifest; a ConfigMap's data is ordinary configuration. (A
		// Secret's data entries served one at a time are handled by the
		// node-aware read sink.)
		line, _ := strings.CutSuffix(lines[i], "\r")
		indent, data := "", false
		if m := yamlKeyOnlyPattern.FindStringSubmatch(line); m != nil && KeyIsCredential(m[2]) {
			if i < keyEnd {
				continue
			}
			indent = m[1]
		} else if m := yamlDataPattern.FindStringSubmatch(line); m != nil && secretData[i] != everyData {
			if i < dataEnd {
				continue
			}
			indent, data = m[1], true
			// Entries on the line of the key: data: {a: b}.
			if entries := strings.TrimRight(m[3], " \t},"); entries != "" && entries != Placeholder && entries[0] != '{' {
				rest := m[3][len(entries):]
				lines[i] = lines[i][:strings.LastIndex(lines[i], m[3])] + Placeholder + rest + lines[i][len(line):]
				hits++
				if strings.Contains(rest, "}") {
					continue
				}
			}
		} else {
			continue
		}
		j := i + 1
		for ; j < len(lines); j++ {
			line, hadCR := strings.CutSuffix(lines[j], "\r")
			cr := ""
			if hadCR {
				cr = "\r"
			}
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || trimmed[0] == '#' || (data && j == i+1 && trimmed == "{") {
				continue
			}
			lineIndent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			item := strings.HasPrefix(trimmed, "- ")
			if len(lineIndent) < len(indent) || (len(lineIndent) == len(indent) && !item) {
				if strings.HasPrefix(trimmed, "{{") {
					continue // a template action does not end the value
				}
				break
			}
			e := yamlEntryPattern.FindStringSubmatch(line)
			if e == nil {
				break
			}
			if !data {
				// Inside a credential key's value every pair on the line is
				// checked (redactAssignments in structure mode): schema
				// structural keys ($ref and x-* included) keep their values,
				// every other scalar entry is withheld, and nested objects
				// get the same rule. A key whose value is on the next line
				// leaves that line to the scalar check below.
				body := strings.TrimLeft(line, " \t")
				marker := ""
				if strings.HasPrefix(body, "- ") {
					marker, body = "- ", body[2:]
				}
				if anyKeyAssignPattern.MatchString(body) || structuredValue(body) {
					red, n := redactAssignments(body, false, false, true)
					lines[j] = lineIndent + marker + red + cr
					hits += n
					continue
				}
				if strings.Contains(e[2], ":") {
					continue // a key whose value is on the following lines
				}
			}
			value := strings.TrimSpace(e[3])
			value = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(value, "}"), ","))
			value = strings.Trim(value, `"'`)
			if value == "" || value == Placeholder || IsNonSecretValue(value) {
				continue
			}
			lines[j] = e[1] + e[2] + Placeholder + cr
			hits++
		}
		if data {
			dataEnd = j
		} else {
			keyEnd = j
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
