package contracts

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// EnvVarExtractor detects environment variable reads (consumers) and definitions (providers).
type EnvVarExtractor struct{}

type envConsumerPattern struct {
	re *regexp.Regexp
	// defaultGroup, when > 0, is the capture group whose non-empty match marks
	// an inline fallback default (e.g. `os.getenv("X", d)`, `process.env.X ?? d`).
	defaultGroup int
}

// pyEnvUnsetHandled matches what follows the closing paren of a Python
// os.environ.get("VAR") / os.getenv("VAR") read that handles VAR being unset
// on the spot, the way `process.env.VAR || d` does in JS: an `or` fallback, an
// equality, membership or identity check (`== "1"`, `in (...)`, `is None`).
// Ordering comparisons and method calls are left out: they fail on None. So
// is a bare `if os.getenv("VAR"):` — the same text ends
// `if "x" in os.getenv("VAR"):`, which fails on None too.
const pyEnvUnsetHandled = `\)[ \t]*(?:or\b|==|!=|in\b|not[ \t]+in\b|is\b)`

var (
	// Consumer patterns.
	envConsumerPatterns = []envConsumerPattern{
		// Go: os.Getenv("VAR"), os.LookupEnv("VAR")
		{re: regexp.MustCompile(`os\.Getenv\(\s*"([^"]+)"`)},
		{re: regexp.MustCompile(`os\.LookupEnv\(\s*"([^"]+)"`)},
		// TS/JS: process.env.VAR [?? / || default]
		{re: regexp.MustCompile(`process\.env\.([A-Z][A-Z0-9_]+)(?:[ \t]*(\?\?|\|\|))?`), defaultGroup: 2},
		// TS/JS: process.env["VAR"] [?? / || default]
		{re: regexp.MustCompile(`process\.env\[\s*["']([^"']+)["']\s*\](?:[ \t]*(\?\?|\|\|))?`), defaultGroup: 2},
		// Python: os.environ["VAR"], os.environ.get("VAR"[, default]), os.getenv("VAR"[, default]).
		// A get without a default still counts as defaulted when the read
		// handles the unset case on the spot (pyEnvUnsetHandled).
		{re: regexp.MustCompile(`os\.environ\[\s*["']([^"']+)["']\s*\]`)},
		{re: regexp.MustCompile(`os\.environ\.get\(\s*["']([^"']+)["'](?:\s*(,|` + pyEnvUnsetHandled + `))?`), defaultGroup: 2},
		{re: regexp.MustCompile(`os\.getenv\(\s*["']([^"']+)["'](?:\s*(,|` + pyEnvUnsetHandled + `))?`), defaultGroup: 2},
		// Java: System.getenv("VAR")
		{re: regexp.MustCompile(`System\.getenv\(\s*"([^"]+)"`)},
	}

	// Provider patterns.
	envProviderPatterns = []*regexp.Regexp{
		// Go: os.Setenv("VAR", value)
		regexp.MustCompile(`os\.Setenv\(\s*"([^"]+)"`),
	}

	// .env file lines: VAR=value, or `export VAR=value` (the form a file
	// that is also sourced by a shell uses).
	envFileLineRe = regexp.MustCompile(`(?m)^(?:export[ \t]+)?([A-Z][A-Z0-9_]+)\s*=`)

	// Commented optional lines in .env.example-style template files:
	// `# VAR=value` or `# export VAR=value`.
	envFileCommentedLineRe = regexp.MustCompile(`(?m)^#[ \t]*(?:export[ \t]+)?([A-Z][A-Z0-9_]+)[ \t]*=`)

	// docker-compose environment entries: - VAR=value or VAR: value
	dockerEnvRe = regexp.MustCompile(`(?m)^\s*-?\s*([A-Z][A-Z0-9_]+)\s*[=:]`)
)

func (e *EnvVarExtractor) SupportedLanguages() []string {
	return []string{"go", "typescript", "javascript", "python", "java", "env", "dotenv", "yaml"}
}

// envCodePrefilterMarkers covers every code-path regex (consumer
// + provider). A file must contain at least one of these before we
// run the seven consumer regexes and one provider regex — typical
// .go/.ts source files without env-var access short-circuit here.
// Env files and docker-compose are routed to separate extractors
// before this check.
var envCodePrefilterMarkers = [][]byte{
	[]byte("Getenv"),      // os.Getenv / System.getenv (both capitalised)
	[]byte("getenv"),      // python os.getenv / lowercase variants
	[]byte("LookupEnv"),   // os.LookupEnv
	[]byte("Setenv"),      // os.Setenv provider
	[]byte("process.env"), // TS/JS
	[]byte("os.environ"),  // python
}

func (e *EnvVarExtractor) Extract(filePath string, src []byte, nodes []*graph.Node, edges []*graph.Edge) []Contract {
	var contracts []Contract

	if isEnvFile(filePath) {
		contracts = append(contracts, e.extractEnvFileProviders(filePath, src)...)
		return contracts
	}
	if isDockerCompose(filePath) {
		contracts = append(contracts, e.extractDockerComposeProviders(filePath, src)...)
		return contracts
	}

	if !srcHasAnyMarker(src, envCodePrefilterMarkers) {
		return nil
	}

	// Thread file nodes into consumer extraction so each os.Getenv
	// site anchors on its enclosing function — required for tools
	// like get_dependencies(handler) to trace which env vars a
	// request needs read.
	fileNodes := filterFileNodes(filePath, nodes)
	sort.Slice(fileNodes, func(i, j int) bool {
		return fileNodes[i].StartLine < fileNodes[j].StartLine
	})
	contracts = append(contracts, e.extractCodeConsumers(filePath, src, fileNodes)...)
	contracts = append(contracts, e.extractCodeProviders(filePath, src)...)

	return contracts
}

func (e *EnvVarExtractor) extractCodeConsumers(filePath string, src []byte, fileNodes []*graph.Node) []Contract {
	var contracts []Contract
	text := string(src)
	lines := strings.Split(text, "\n")

	for _, pat := range envConsumerPatterns {
		for _, m := range pat.re.FindAllStringSubmatchIndex(text, -1) {
			varName := text[m[2]:m[3]]
			ln := lineNumber(lines, m[0])
			meta := map[string]any{"var": varName}
			if pat.defaultGroup > 0 && pat.defaultGroup*2+1 < len(m) {
				gStart := m[pat.defaultGroup*2]
				gEnd := m[pat.defaultGroup*2+1]
				if gStart >= 0 && gEnd > gStart {
					meta["has_default"] = true
				}
			}
			contracts = append(contracts, Contract{
				ID:         fmt.Sprintf("env::%s", varName),
				Type:       ContractEnv,
				Role:       RoleConsumer,
				SymbolID:   findEnclosingSymbol(fileNodes, ln),
				FilePath:   filePath,
				Line:       ln,
				Meta:       meta,
				Confidence: 0.9,
			})
		}
	}

	return contracts
}

func (e *EnvVarExtractor) extractCodeProviders(filePath string, src []byte) []Contract {
	var contracts []Contract
	text := string(src)
	lines := strings.Split(text, "\n")

	for _, re := range envProviderPatterns {
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			varName := text[m[2]:m[3]]
			contracts = append(contracts, Contract{
				ID:         fmt.Sprintf("env::%s", varName),
				Type:       ContractEnv,
				Role:       RoleProvider,
				FilePath:   filePath,
				Line:       lineNumber(lines, m[0]),
				Meta:       map[string]any{"var": varName},
				Confidence: 0.9,
			})
		}
	}

	return contracts
}

func (e *EnvVarExtractor) extractEnvFileProviders(filePath string, src []byte) []Contract {
	var contracts []Contract
	text := string(src)
	lines := strings.Split(text, "\n")

	declared := make(map[string]bool)
	for _, m := range envFileLineRe.FindAllStringSubmatchIndex(text, -1) {
		varName := text[m[2]:m[3]]
		declared[varName] = true
		contracts = append(contracts, Contract{
			ID:         fmt.Sprintf("env::%s", varName),
			Type:       ContractEnv,
			Role:       RoleProvider,
			FilePath:   filePath,
			Line:       lineNumber(lines, m[0]),
			Meta:       map[string]any{"var": varName, "source": "dotenv"},
			Confidence: 0.95,
		})
	}

	if isExampleEnvFile(filePath) {
		for _, m := range envFileCommentedLineRe.FindAllStringSubmatchIndex(text, -1) {
			varName := text[m[2]:m[3]]
			if declared[varName] {
				continue
			}
			declared[varName] = true
			contracts = append(contracts, Contract{
				ID:         fmt.Sprintf("env::%s", varName),
				Type:       ContractEnv,
				Role:       RoleProvider,
				FilePath:   filePath,
				Line:       lineNumber(lines, m[0]),
				Meta:       map[string]any{"var": varName, "source": "dotenv", "optional": true},
				Confidence: 0.9,
			})
		}
	}

	return contracts
}

func (e *EnvVarExtractor) extractDockerComposeProviders(filePath string, src []byte) []Contract {
	var contracts []Contract
	text := string(src)
	lines := strings.Split(text, "\n")

	// Only look within environment: sections.
	envIdx := strings.Index(text, "environment:")
	if envIdx < 0 {
		return nil
	}

	section := text[envIdx:]
	for _, m := range dockerEnvRe.FindAllStringSubmatchIndex(section, -1) {
		varName := section[m[2]:m[3]]
		contracts = append(contracts, Contract{
			ID:         fmt.Sprintf("env::%s", varName),
			Type:       ContractEnv,
			Role:       RoleProvider,
			FilePath:   filePath,
			Line:       lineNumber(lines, envIdx+m[0]),
			Meta:       map[string]any{"var": varName, "source": "docker-compose"},
			Confidence: 0.9,
		})
	}

	return contracts
}

// isEnvFile reports whether path names a dotenv file: `.env`, a `.env.*`
// variant (`.env.example`), or a `*.env` file (`prod.env`), which the
// registry also detects as dotenv.
func isEnvFile(path string) bool {
	base := path
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		base = path[idx+1:]
	}
	return base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env")
}

// isExampleEnvFile reports whether path names an example/template dotenv file
// where optional settings are commonly documented as commented assignments
// (`# VAR=value`). Live `.env` files are excluded so disabled entries do not
// masquerade as providers.
func isExampleEnvFile(path string) bool {
	base := path
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		base = path[idx+1:]
	}
	if idx := strings.LastIndex(base, "\\"); idx >= 0 {
		base = base[idx+1:]
	}
	lower := strings.ToLower(base)
	switch lower {
	case ".env.example", ".env.sample", ".env.template", ".env.dist", ".env.defaults", ".env.default",
		"example.env", "sample.env", "template.env", "defaults.env", "default.env":
		return true
	}
	return strings.HasPrefix(lower, ".env.") &&
		(strings.HasSuffix(lower, ".example") || strings.HasSuffix(lower, ".sample") ||
			strings.HasSuffix(lower, ".template") || strings.HasSuffix(lower, ".dist"))
}

func isDockerCompose(path string) bool {
	base := path
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		base = path[idx+1:]
	}
	return strings.HasPrefix(base, "docker-compose") && (strings.HasSuffix(base, ".yml") || strings.HasSuffix(base, ".yaml"))
}
