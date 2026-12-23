package hooks

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	jslang "github.com/zzet/gortex/internal/parser/tsitter/javascript"
)

const maxCodeModeCommands = 64

func CodeModeExecTool(name string) bool {
	return name == "exec" || name == "code_mode_exec"
}

func CodeModeShellCommands(source string) []string {
	if source == "" || len(source) > maxInlineScript {
		return nil
	}
	src := []byte(source)
	p := sitter.NewParser()
	defer p.Close()
	p.SetLanguage(jslang.GetLanguage())
	tree, err := p.ParseCtx(context.Background(), nil, src)
	if err != nil || tree == nil {
		return nil
	}
	defer tree.Close()
	var out []string
	collectCodeModeCommands(tree.RootNode(), src, &out)
	return out
}

func collectCodeModeCommands(n *sitter.Node, src []byte, out *[]string) {
	if n == nil || len(*out) >= maxCodeModeCommands {
		return
	}
	if n.Type() == "call_expression" {
		if cmd, ok := codeModeCmdLiteral(n, src); ok && cmd != "" {
			*out = append(*out, cmd)
		}
	}
	for i := range int(n.NamedChildCount()) {
		collectCodeModeCommands(n.NamedChild(i), src, out)
	}
}

func codeModeCmdLiteral(call *sitter.Node, src []byte) (string, bool) {
	fn := call.ChildByFieldName("function")
	if fn != nil && fn.Type() == "member_expression" {
		fn = fn.ChildByFieldName("property")
	}
	if fn == nil || fn.Content(src) != "exec_command" {
		return "", false
	}
	if fn.Type() != "identifier" && fn.Type() != "property_identifier" {
		return "", false
	}
	args := call.ChildByFieldName("arguments")
	if args == nil {
		return "", false
	}
	for i := range int(args.NamedChildCount()) {
		obj := args.NamedChild(i)
		if obj == nil || obj.Type() != "object" {
			continue
		}
		for j := range int(obj.NamedChildCount()) {
			pair := obj.NamedChild(j)
			if pair == nil || pair.Type() != "pair" {
				continue
			}
			key := pair.ChildByFieldName("key")
			if key == nil {
				continue
			}
			name := key.Content(src)
			if key.Type() == "string" {
				var ok bool
				name, ok = jsStringLiteral(key, src)
				if !ok {
					continue
				}
			} else if key.Type() != "property_identifier" {
				continue
			}
			if name == "cmd" {
				return jsStringLiteral(pair.ChildByFieldName("value"), src)
			}
		}
	}
	return "", false
}

func jsStringLiteral(n *sitter.Node, src []byte) (string, bool) {
	if n == nil || (n.Type() != "string" && n.Type() != "template_string") {
		return "", false
	}
	var b strings.Builder
	for i := range int(n.NamedChildCount()) {
		child := n.NamedChild(i)
		if child == nil {
			return "", false
		}
		switch child.Type() {
		case "string_fragment":
			b.WriteString(child.Content(src))
		case "escape_sequence":
			esc := child.Content(src)
			if len(esc) != 2 || esc[0] != '\\' {
				return "", false
			}
			switch esc[1] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(esc[1])
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func runCodexCodeMode(data []byte, port int, mode CodexMode) {
	started := time.Now()
	var hook HookInput
	if json.Unmarshal(data, &hook) != nil || hook.HookEventName != "PreToolUse" || !CodeModeExecTool(hook.ToolName) {
		return
	}
	script, _ := hook.ToolInput["command"].(string)
	if script == "" {
		script, _ = hook.ToolInput["input"].(string)
	}
	if script == "" {
		return
	}
	if mode == CodexModeRewrite {
		mode = CodexModeEnrich
	}
	daemonUp := daemonReachableFn()
	emitted := false
	segments := 0
	defer func() {
		logHookEffectiveness("PreToolUse", emitted, daemonUp, segments, time.Since(started))
	}()
	if !daemonUp {
		return
	}
	var contexts []string
	seen := map[string]struct{}{}
	for _, cmd := range CodeModeShellCommands(script) {
		bash := hook
		bash.ToolName = "Bash"
		bash.ToolInput = map[string]any{"command": cmd}
		segments += hookAlternationSegmentCount(bash)
		result := codexBashPreToolResult(bash, port, mode)
		if result.deny {
			emitted = true
			emitPreToolUse(HookOutput{HookSpecificOutput: &HookSpecificOutput{
				HookEventName: "PreToolUse", PermissionDecision: "deny",
				PermissionDecisionReason: result.reason,
			}})
			return
		}
		if result.context == "" {
			continue
		}
		if _, dup := seen[result.context]; !dup {
			seen[result.context] = struct{}{}
			contexts = append(contexts, result.context)
		}
	}
	if len(contexts) == 0 {
		return
	}
	emitted = true
	emitPreToolUse(HookOutput{HookSpecificOutput: &HookSpecificOutput{
		HookEventName: "PreToolUse", AdditionalContext: strings.Join(contexts, "\n"),
	}})
}
