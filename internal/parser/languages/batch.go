package languages

import (
	"regexp"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Batch (.bat / .cmd) structures code around labels. `:NAME` is a
// jump target — we model it as a function node whose range extends
// to the line before the next label. `call :NAME` and `goto NAME`
// are intra-file call edges; `call FILE.BAT` (no leading colon) is
// a cross-file import. cmd.exe ignores text after a label's name and
// compares label names without regard to case.
var (
	batchLabelRe = regexp.MustCompile(`(?m)^[ \t]*:([A-Za-z0-9_][\w.-]*)(?:[ \t].*)?\r?$`)
	batchJumpRe  = regexp.MustCompile(`(?i)^(goto|call)([ \t:].*)$`)
	batchNameRe  = regexp.MustCompile(`^[A-Za-z0-9_][\w.-]*`)
)

// BatchExtractor extracts Windows batch-file source using regex.
type BatchExtractor struct{}

func NewBatchExtractor() *BatchExtractor { return &BatchExtractor{} }

func (e *BatchExtractor) Language() string     { return "batch" }
func (e *BatchExtractor) Extensions() []string { return []string{".bat", ".cmd"} }

func (e *BatchExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "batch",
	}
	result.Nodes = append(result.Nodes, fileNode)

	// labelIDs maps the lower-cased name of a label to its node.
	labelIDs := make(map[string]string)

	type labelHit struct {
		name string
		line int
	}
	var labels []labelHit
	for _, m := range batchLabelRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		line := lineAt(src, m[0])
		labels = append(labels, labelHit{name: name, line: line})
	}
	for i, lh := range labels {
		endLine := len(lines)
		if i+1 < len(labels) {
			endLine = labels[i+1].line - 1
			if endLine < lh.line {
				endLine = lh.line
			}
		}
		key := strings.ToLower(lh.name)
		if labelIDs[key] != "" {
			continue
		}
		id := filePath + "::" + lh.name
		labelIDs[key] = id
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: graph.KindFunction, Name: lh.name,
			FilePath: filePath, StartLine: lh.line, EndLine: endLine,
			Language: "batch",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: lh.line,
		})
	}

	funcRanges := buildFuncRanges(result)
	for i, text := range lines {
		line := i + 1
		for _, jump := range batchJumps(text) {
			if jump.file {
				result.Edges = append(result.Edges, &graph.Edge{
					From: fileNode.ID, To: "unresolved::import::" + jump.target,
					Kind: graph.EdgeImports, FilePath: filePath, Line: line,
				})
				continue
			}
			target := jump.target
			targetID := labelIDs[strings.ToLower(target)]
			if targetID != "" {
				target = strings.TrimPrefix(targetID, filePath+"::")
			}
			callerID := findEnclosingFunc(funcRanges, line)
			if callerID == "" || callerID == targetID {
				continue
			}
			result.Edges = append(result.Edges, &graph.Edge{
				From: callerID, To: "unresolved::" + target,
				Kind: graph.EdgeCalls, FilePath: filePath, Line: line,
			})
		}
	}

	return result, nil
}

// batchJump is one `goto` or `call`: to a label, or to another batch file.
type batchJump struct {
	target string
	file   bool
}

// batchJumps returns the jumps of a line. A command can stand behind `if`,
// `else`, `do`, `@`, `(`, `&` and `|`; what `echo`, `set` or `rem` are given is text.
func batchJumps(line string) []batchJump {
	if !strings.Contains(strings.ToLower(line), "goto") && !strings.Contains(strings.ToLower(line), "call") {
		return nil
	}
	var jumps []batchJump
	for _, command := range splitBatchLine(line) {
		words := batchWords(command)
		inCondition, isOperand := false, false
		for i := 0; i < len(words); i++ {
			start := words[i]
			rest := strings.TrimLeft(command[start:], "@()")
			if rest == "" {
				continue
			}
			word := batchWord(rest)
			if isOperand {
				isOperand = false // the `set.txt` of `if exist set.txt goto x`
				continue
			}
			if m := batchJumpRe.FindStringSubmatch(rest); m != nil {
				if jump, ok := parseBatchJump(m[1], m[2]); ok {
					jumps = append(jumps, jump)
				}
			} else if word == "rem" || strings.HasPrefix(word, "::") {
				return jumps
			} else if word == "if" || word == "for" || word == "else" {
				inCondition = true
				continue
			} else if inCondition && (word == "exist" || word == "defined" || word == "errorlevel") {
				isOperand = true
				continue
			} else if inCondition && !isBatchTextCommand(word) {
				continue // the condition, or the set a `for` runs over
			}
			// Another command of the line can only follow in an `else`.
			for i+1 < len(words) && !isBatchElse(command[:words[i+1]], command[words[i+1]:]) {
				i++
			}
		}
	}
	return jumps
}

// batchWord returns the word at the start of s in lower case. A parenthesis ends
// it too, as in `else(goto x)`.
func batchWord(s string) string {
	if end := strings.IndexAny(s, " \t("); end >= 0 {
		s = s[:end]
	}
	return strings.ToLower(s)
}

// isBatchTextCommand reports whether the arguments of a command are plain text.
func isBatchTextCommand(word string) bool {
	for _, name := range []string{"echo", "set", "title", "prompt"} {
		if rest, ok := strings.CutPrefix(word, name); ok && (rest == "" || strings.ContainsAny(rest[:1], ".:/")) {
			return true
		}
	}
	return false
}

// isBatchElse reports whether rest starts with an `else` that closes a block.
func isBatchElse(before, rest string) bool {
	if after, ok := strings.CutPrefix(rest, ")"); ok {
		rest = after
	} else if !strings.HasSuffix(strings.TrimRight(before, " \t"), ")") {
		return false
	}
	return batchWord(rest) == "else"
}

func parseBatchJump(command, args string) (batchJump, bool) {
	args = strings.TrimLeft(args, " \t")
	isLabel := strings.HasPrefix(args, ":")
	if isLabel || strings.EqualFold(command, "goto") {
		name := batchNameRe.FindString(strings.TrimPrefix(args, ":"))
		return batchJump{target: name}, name != "" && !strings.EqualFold(name, "eof")
	}
	var path string
	if quoted, ok := strings.CutPrefix(args, `"`); ok {
		path, _, _ = strings.Cut(quoted, `"`)
	} else {
		path = args
		if end := strings.IndexAny(path, " \t)"); end >= 0 {
			path = path[:end]
		}
	}
	// `%~dp0` is the folder of the script itself.
	if len(path) > 5 && strings.EqualFold(path[:5], "%~dp0") {
		path = strings.TrimLeft(path[5:], `\/`)
	}
	ext := strings.ToLower(path)
	isBatch := strings.HasSuffix(ext, ".bat") || strings.HasSuffix(ext, ".cmd")
	return batchJump{target: path, file: true}, isBatch && !strings.Contains(path, "%")
}

// splitBatchLine splits a line at `&` and `|`, except in quotes and after `^`.
func splitBatchLine(line string) []string {
	line = strings.TrimRight(line, "\r")
	var parts []string
	quoted := false
	start := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			quoted = !quoted
		case '^':
			if !quoted {
				i++
			}
		case '&', '|':
			if !quoted {
				parts = append(parts, line[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, line[start:])
}

// batchWords returns the offsets at which the words of a command start. Quoted
// text belongs to the word it is in. A block that opens right behind `do` or
// `else` starts a new word.
func batchWords(command string) []int {
	var words []int
	quoted := false
	inWord := false
	for i := 0; i < len(command); i++ {
		c := command[i]
		if !quoted && (c == ' ' || c == '\t') {
			inWord = false
			continue
		}
		if !inWord {
			words = append(words, i)
			inWord = true
		}
		if c == '"' {
			quoted = !quoted
		} else if start := words[len(words)-1]; c == '(' && !quoted && i-start <= len(")else") {
			if word := batchWord(strings.TrimLeft(command[start:i], ")")); word == "do" || word == "else" {
				words = append(words, i)
			}
		}
	}
	return words
}

var _ parser.Extractor = (*BatchExtractor)(nil)
