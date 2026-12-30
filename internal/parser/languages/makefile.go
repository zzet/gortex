package languages

import (
	"regexp"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Makefile is target-and-recipe structured: a target line `NAME:` is
// followed by tab-indented recipe lines. We model targets and
// `define NAME ... endef` blocks as function nodes, variable
// assignments as variables, and `include` / `-include` / `sinclude`
// directives as imports.
var (
	makeTargetRe  = regexp.MustCompile(`(?m)^([A-Za-z_][\w./-]*(?:\.[A-Za-z_][\w./-]*)?)\s*:(?:[^=]|$)`)
	makeDefineRe  = regexp.MustCompile(`(?m)^define\s+([A-Za-z_]\w*)`)
	makeIncludeRe = regexp.MustCompile(`(?m)^(?:-include|sinclude|include)[ \t]+(.+)$`)
	makeVarRefRe  = regexp.MustCompile(`^\$(?:\([\w.-]+\)|\{[\w.-]+\})`)
	makeVarRe     = regexp.MustCompile(`(?m)^([A-Za-z_][\w]*)\s*(?::=|\?=|\+=|=)\s*`)

	// The next two add only what the ones above miss: the targets of a rule
	// that names several (`clean distclean:`), and prefixed variables.
	makeSharedRuleRe  = regexp.MustCompile(`(?m)^([A-Za-z_][\w./-]*(?:[ \t]+[A-Za-z_][\w./-]*)+)[ \t]*::?([^=:\n][^\n]*)?$`)
	makePrefixedVarRe = regexp.MustCompile(`(?m)^(?:(?:export|override|private)[ \t]+)+([A-Za-z_]\w*)[ \t]*(?:::?:?=|\?=|\+=|!=|=)`)
	makeDefineBlockRe = regexp.MustCompile(`(?m)^ *(?:(?:export|override)[ \t]+)*define[ \t]`)
	// `a b: CC = clang` after the colon sets a variable and is no rule.
	makeTargetVarRe = regexp.MustCompile(`^[ \t]*(?:(?:export|override|private)[ \t]+)*(?:[A-Za-z_.]|\$[({][\w.-]+[)}])[\w.-]*[ \t]*(?:::?:?=|\?=|\+=|!=|=)`)
)

// MakefileExtractor extracts Makefile source using regex.
type MakefileExtractor struct{}

func NewMakefileExtractor() *MakefileExtractor { return &MakefileExtractor{} }

func (e *MakefileExtractor) Language() string { return "makefile" }
func (e *MakefileExtractor) Extensions() []string {
	return []string{".mk", ".make", "Makefile", "GNUmakefile", "makefile"}
}

func (e *MakefileExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "makefile",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int) {
		if name == "" {
			return
		}
		id := filePath + "::" + name
		if seen[id] {
			return
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: start, EndLine: end,
			Language: "makefile",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	// Collect target lines to compute end = line before next top-level
	// definition (targets have no explicit terminator; indented tab
	// lines are the recipe).
	var tops []makeTopHit
	for _, m := range makeTargetRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		if isMakeDirective(name) {
			continue
		}
		line := lineAt(src, m[0])
		tops = append(tops, makeTopHit{name: name, line: line, kind: graph.KindFunction})
	}
	for _, m := range makeVarRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		if isMakeDirective(name) {
			continue
		}
		line := lineAt(src, m[0])
		tops = append(tops, makeTopHit{name: name, line: line, kind: graph.KindVariable})
	}
	// Sort-by-line so end-of-range computation is monotonic.
	for i := 0; i < len(tops); i++ {
		for j := i + 1; j < len(tops); j++ {
			if tops[j].line < tops[i].line {
				tops[i], tops[j] = tops[j], tops[i]
			}
		}
	}
	for i, t := range tops {
		add(t.name, t.kind, t.line, makeEndLine(tops, i, len(lines)))
	}

	for _, m := range makeDefineRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		add(name, graph.KindFunction, line, findKeywordBlockEnd(lines, line, "endef"))
	}

	// A match inside a define body is text, and one on a continued line is
	// the rest of the line above.
	skip := make(map[int]bool)
	for _, m := range makeDefineBlockRe.FindAllIndex(src, -1) {
		start := lineAt(src, m[0])
		for ln := start + 1; ln <= findKeywordBlockEnd(lines, start, "endef"); ln++ {
			skip[ln] = true
		}
	}
	for i := 1; i < len(lines); i++ {
		if strings.HasSuffix(strings.TrimSuffix(lines[i-1], "\r"), `\`) {
			skip[i+1] = true
		}
	}

	// The targets of a shared rule join the list after the declarations
	// above, so that theirs keep their lines and kinds.
	known := len(tops)
	for _, m := range makeSharedRuleRe.FindAllSubmatchIndex(src, -1) {
		names := strings.Fields(string(src[m[2]:m[3]]))
		line := lineAt(src, m[0])
		if skip[line] || isMakeDirective(names[0]) || m[4] >= 0 && makeTargetVarRe.Match(src[m[4]:m[5]]) {
			continue
		}
		for _, name := range names {
			// A variable of the same name keeps it.
			if !slices.ContainsFunc(tops[:known], func(t makeTopHit) bool { return t.name == name && t.kind == graph.KindVariable }) {
				tops = append(tops, makeTopHit{name: name, line: line, kind: graph.KindFunction, shared: true})
			}
		}
	}
	shared := slices.Clone(tops[known:])
	slices.SortStableFunc(tops, func(a, b makeTopHit) int { return a.line - b.line })
	for _, t := range shared {
		i := slices.Index(tops, t)
		add(t.name, t.kind, t.line, makeEndLine(tops, i, len(lines)))
	}

	// Last, so that a call of `test` does not end at `export test = 1`.
	for _, m := range makePrefixedVarRe.FindAllSubmatchIndex(src, -1) {
		if line := lineAt(src, m[0]); !skip[line] {
			add(string(src[m[2]:m[3]]), graph.KindVariable, line, line)
		}
	}

	for _, m := range makeIncludeRe.FindAllSubmatchIndex(src, -1) {
		arg := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		// A trailing backslash continues the list on the next line.
		for end := line; strings.HasSuffix(strings.TrimRight(arg, " \t\r"), "\\") && end < len(lines); end++ {
			arg = strings.TrimRight(arg, " \t\r") + " " + lines[end]
		}
		for _, f := range makeIncludeFiles(arg) {
			result.Edges = append(result.Edges, &graph.Edge{
				From: fileNode.ID, To: "unresolved::import::" + f,
				Kind: graph.EdgeImports, FilePath: filePath, Line: line,
			})
		}
	}

	emitMakeRecipeCallEdges(filePath, lines, tops, result)

	return result, nil
}

// emitMakeRecipeCallEdges walks each target's recipe lines and emits
// EdgeCalls when a recipe invokes another target in the same file.
// Recognised forms:
//
//	$(MAKE) <target>   →  emit edge to <target>
//	${MAKE} <target>   →  same
//	make <target>      →  same
//	                       (options and NAME=value settings before
//	                       <target> are skipped)
//	<bare-cmd>         →  emit edge to <bare-cmd> when it matches
//	                       another target name
//
// Recipe-line modifiers (`@`, `-`, `+`) are stripped. Subshell
// interpolations like `$(shell …)` are skipped — they're command
// substitutions, not direct call edges. External commands (`grep`,
// `git`, etc.) produce no edge unless they happen to match a target
// name; that's a small false-positive risk we accept for the much
// larger build-chain coverage win.
// makeTopHit is the package-scope form of the local topHit struct,
// shared between Extract and emitMakeRecipeCallEdges so the call-edge
// pass can reuse the same target/variable inventory.
type makeTopHit struct {
	name string
	line int
	kind graph.NodeKind
	// shared marks a target of a rule that names several.
	shared bool
}

// makeIncludeFiles lists the files an include directive names. A `$(...)`
// or `${...}` reference may hold spaces and stays in one word, a `#` outside
// one starts a comment, and `include = x` is an assignment. A word made of
// a function call or a reference alone (`$(wildcard *.d)`, `$(DEP)`) names no
// file. A word that starts with a plain reference is kept whole
// (`$(ROOT)/conf/$(ARCH).mk`); any other word that holds a reference is
// dropped (`conf-$(ARCH).mk`).
func makeIncludeFiles(arg string) []string {
	if t := strings.TrimLeft(arg, " \t"); strings.HasPrefix(t, "=") || strings.HasPrefix(t, ":=") || strings.HasPrefix(t, "::=") || strings.HasPrefix(t, "?=") || strings.HasPrefix(t, "+=") || strings.HasPrefix(t, "!=") {
		return nil
	}
	var files []string
	var word strings.Builder
	depth := 0
	flush := func() {
		w := word.String()
		word.Reset()
		if w == "" {
			return
		}
		if strings.Contains(w, "$") {
			ref := makeVarRefRe.FindString(w)
			if ref == "" || len(ref) == len(w) {
				return
			}
		}
		files = append(files, w)
	}
	for i := 0; i < len(arg); i++ {
		c := arg[i]
		switch {
		case c == '\\' && i+1 < len(arg) && arg[i+1] == '#':
			word.WriteByte('#')
			i++
			continue
		case c == '#' && depth == 0:
			flush()
			return files
		case (c == '(' || c == '{') && (depth > 0 || i > 0 && arg[i-1] == '$'):
			depth++
		case (c == ')' || c == '}') && depth > 0:
			depth--
		case (c == ' ' || c == '\t' || c == '\r' || c == '\\' && (i+1 == len(arg) || arg[i+1] == ' ' || arg[i+1] == '\t' || arg[i+1] == '\r')) && depth == 0:
			flush()
			continue
		}
		word.WriteByte(c)
	}
	flush()
	return files
}

func isMakeConditional(s string) bool {
	switch s {
	case "ifeq", "ifneq", "ifdef", "ifndef", "else", "endif":
		return true
	}
	return false
}

// makeEndLine returns the line before the first definition that starts
// after tops[i]. The targets of one rule share a line and so a recipe.
func makeEndLine(tops []makeTopHit, i, last int) int {
	for _, next := range tops[i+1:] {
		if next.line > tops[i].line {
			return next.line - 1
		}
	}
	return last
}

func emitMakeRecipeCallEdges(filePath string, lines []string, tops []makeTopHit, result *parser.ExtractionResult) {
	// Build target-name lookup so call resolution is O(1).
	targets := map[string]int{} // name → start line
	// A name that only a shared rule declares takes a `make` call, not a
	// bare command: `install -m 755 …` is the shell's install.
	makeOnly := map[string]bool{}
	for _, t := range tops {
		if t.kind == graph.KindFunction {
			if _, ok := targets[t.name]; !ok {
				makeOnly[t.name] = t.shared
			}
			if !t.shared {
				makeOnly[t.name] = false
			}
			targets[t.name] = t.line
		}
	}
	if len(targets) == 0 {
		return
	}
	// Cache of recipe lines per target.
	for i, t := range tops {
		if t.kind != graph.KindFunction {
			continue
		}
		end := makeEndLine(tops, i, len(lines))
		fromID := filePath + "::" + t.name
		// Recipe lines are indented (tab or space) — not the target
		// header line itself.
		for ln := t.line + 1; ln <= end && ln <= len(lines); ln++ {
			if ln-1 < 0 || ln-1 >= len(lines) {
				continue
			}
			raw := lines[ln-1]
			if !startsWithIndent(raw) {
				// A shared rule's recipe stops at the next unindented line,
				// which may be a `%.o:` rule that no hit marks. A comment or
				// a conditional does not end it.
				if text := strings.TrimSpace(raw); t.shared && text != "" && !strings.HasPrefix(text, "#") && !isMakeConditional(firstWord(text)) {
					break
				}
				continue
			}
			cmd := stripRecipePrefix(raw)
			callee := makeRecipeCallTarget(cmd, targets, makeOnly)
			if callee == "" || callee == t.name {
				continue
			}
			result.Edges = append(result.Edges, &graph.Edge{
				From:     fromID,
				To:       filePath + "::" + callee,
				Kind:     graph.EdgeCalls,
				FilePath: filePath,
				Line:     ln,
				Origin:   graph.OriginASTInferred,
			})
		}
	}
}

// startsWithIndent reports whether a recipe line begins with a tab or
// space indent. Plain Makefiles use tabs; some projects use leading
// spaces with `.RECIPEPREFIX`. Either is acceptable.
func startsWithIndent(s string) bool {
	if len(s) == 0 {
		return false
	}
	return s[0] == '\t' || s[0] == ' '
}

// stripRecipePrefix removes leading indent and the optional recipe
// modifiers (`@` silent, `-` keep-going, `+` always-execute).
func stripRecipePrefix(s string) string {
	s = strings.TrimLeft(s, " \t")
	for {
		if s == "" {
			return s
		}
		switch s[0] {
		case '@', '-', '+':
			s = s[1:]
		default:
			return s
		}
	}
}

// makeRecipeCallTarget returns the same-file target name a recipe
// command invokes, or "" when the command isn't a target call.
func makeRecipeCallTarget(cmd string, targets map[string]int, makeOnly map[string]bool) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	// `$(MAKE) <target>` / `${MAKE} <target>` / `make <target>`.
	words := strings.Fields(cmd)
	switch words[0] {
	case "$(MAKE)", "${MAKE}", "make":
		goal := firstMakeGoal(words[1:])
		if _, ok := targets[goal]; ok {
			return goal
		}
		return ""
	}
	// Bare command — emit edge only when it matches an existing
	// target. This avoids `grep`, `git`, etc. producing unresolved
	// edges. Strip any leading `$(...)` interpolation.
	if strings.HasPrefix(cmd, "$(") || strings.HasPrefix(cmd, "${") {
		return ""
	}
	tok := firstWord(cmd)
	if tok == "" {
		return ""
	}
	if _, ok := targets[tok]; ok && !makeOnly[tok] {
		return tok
	}
	return ""
}

// makeValueOptionRe matches the options that can take the next word as their
// value. `-C` and `-f` also move the call to another directory or Makefile.
var makeValueOptionRe = regexp.MustCompile(`^(?:-[A-Za-z]*[CfIoWE]|--(?:directory|file|makefile|include-dir|old-file|assume-old|new-file|assume-new|what-if|eval)(?:=|$))`)

// firstMakeGoal returns the first word of a make command line that is neither
// an option nor a NAME=value setting. It returns "" when a word can't be read
// on its own, so that a value is never taken for a target.
func firstMakeGoal(args []string) string {
	for _, arg := range args {
		switch {
		case makeValueOptionRe.MatchString(arg),
			strings.Count(arg, `"`)%2 != 0,
			strings.Count(arg, "'")%2 != 0,
			strings.Count(arg, "(") != strings.Count(arg, ")"),
			strings.Count(arg, "{") != strings.Count(arg, "}"),
			strings.ContainsAny(arg, ";|&"): // the make call ends here
			return ""
		case strings.HasPrefix(arg, "-"), strings.Contains(arg, "="):
			continue
		case strings.Trim(arg, "0123456789.") == "": // the 4 of `-j 4`
			continue
		}
		return arg
	}
	return ""
}

func firstWord(s string) string {
	for i, r := range s {
		if r == ' ' || r == '\t' {
			return s[:i]
		}
	}
	return s
}

// isMakeDirective filters out reserved-word collisions that the
// variable regex would otherwise catch.
func isMakeDirective(s string) bool {
	switch s {
	case "ifeq", "ifneq", "ifdef", "ifndef", "else", "endif",
		"define", "endef", "include", "sinclude", "export",
		"unexport", "override", "vpath", "VPATH":
		return true
	}
	return false
}

var _ parser.Extractor = (*MakefileExtractor)(nil)
