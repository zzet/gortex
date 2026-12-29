package hooks

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
)

const (
	greetBefore = "package main\n\nfunc Greet(name string) {}\n"
	greetAfter  = "package main\n\nfunc Greet(name, title string) {}\n"
)

// editRepo writes a Go module and returns its root.
func editRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files["go.mod"] = "module example.com/demo\n"
	for name, body := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
	return root
}

// setBudget replaces the time limit, which a loaded CI runner under -race can
// overrun.
func setBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	prev := postEditBudget
	postEditBudget = budget
	t.Cleanup(func() { postEditBudget = prev })
}

// stubCallers answers every symbol with the given calling files and their
// verified lines, and counts how often the daemon was asked.
func stubCallers(t *testing.T, root string, files map[string][]int) *int {
	t.Helper()
	setBudget(t, time.Minute)
	asked := 0
	prev := symbolCallersFn
	symbolCallersFn = func(_ string, symbols []daemon.CalledSymbol, _ time.Duration) (daemon.SymbolCallersResult, bool) {
		asked++
		out := daemon.SymbolCallersResult{Answered: true}
		for _, symbol := range symbols {
			for name, lines := range files {
				out.Files = append(out.Files, daemon.CallingFile{
					Symbol: symbol, Path: filepath.Join(root, filepath.FromSlash(name)), Verified: lines,
				})
			}
		}
		return out, true
	}
	t.Cleanup(func() { symbolCallersFn = prev })
	return &asked
}

func editInput(root, file, before string) postHookInput {
	return postHookInput{
		ToolName:     "Edit",
		CWD:          root,
		ToolInput:    map[string]any{"file_path": filepath.Join(root, filepath.FromSlash(file))},
		ToolResponse: map[string]any{"originalFile": before},
	}
}

func TestPostEditNamesCallsThatNoLongerMatch(t *testing.T) {
	root := editRepo(t, map[string]string{
		"greet.go": greetAfter,
		"main.go":  "package main\n\nfunc main() {\n\tGreet(\"a\")\n\tGreet(\"b\", \"c\")\n\tGreet(\"d\")\n}\n",
	})
	stubCallers(t, root, map[string][]int{"main.go": {4, 5, 6}})

	assert.Equal(t,
		"[Gortex] Greet now takes 2 arguments; 2 calls don't match: main.go:4 (passes 1), main.go:6 (passes 1)\n",
		postEdit(editInput(root, "greet.go", greetBefore)))
}

func TestPostEditFindsCallersInOtherPackages(t *testing.T) {
	root := editRepo(t, map[string]string{
		"greet/greet.go": "package greet\n\nfunc Greet(name, title string) {}\n",
		"cmd/main.go": "package main\n\nimport g \"example.com/demo/greet\"\n\n" +
			"func main() {\n\tg.Greet(\"a\")\n}\n",
	})
	stubCallers(t, root, map[string][]int{"cmd/main.go": {6}})

	assert.Equal(t, "[Gortex] Greet now takes 2 arguments; 1 call doesn't match: cmd/main.go:6 (passes 1)\n",
		postEdit(editInput(root, "greet/greet.go", "package greet\n\nfunc Greet(name string) {}\n")))
}

func TestPostEditIsSilent(t *testing.T) {
	broken := "package main\n\nfunc main() { Greet(\"a\") }\n"
	cases := []struct {
		name, before, after, caller string
		wantAsked                   int
	}{
		{"callers already updated", greetBefore, greetAfter, "package main\n\nfunc main() { Greet(\"a\", \"b\") }\n", 1},
		{"argument count unknown", greetBefore, greetAfter, "package main\n\nfunc main() { Greet(both()) }\n", 1},
		{"caller does not parse", greetBefore, greetAfter, "package main\n\nfunc main( {", 1},
		{"optional variadic added", greetBefore, "package main\n\nfunc Greet(name string, rest ...int) {}\n", broken, 1},
		// These never reach the daemon.
		{"same argument count", greetBefore, "package main\n\nfunc Greet(name []byte) {}\n", broken, 0},
		{"edited file does not parse", greetBefore, "package main\n\nfunc Greet(name, {}\n", broken, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := editRepo(t, map[string]string{"greet.go": tc.after, "main.go": tc.caller})
			asked := stubCallers(t, root, map[string][]int{"main.go": {3}})
			assert.Empty(t, postEdit(editInput(root, "greet.go", tc.before)))
			assert.Equal(t, tc.wantAsked, *asked)
		})
	}

	t.Run("not a Go file", func(t *testing.T) {
		root := editRepo(t, map[string]string{"a.py": "def f(a, b): pass\n"})
		asked := stubCallers(t, root, nil)
		assert.Empty(t, postEdit(editInput(root, "a.py", "def f(a): pass\n")))
		assert.Zero(t, *asked)
	})
	t.Run("daemon gave no answer", func(t *testing.T) {
		root := editRepo(t, map[string]string{"greet.go": greetAfter, "main.go": broken})
		stubCallers(t, root, map[string][]int{"main.go": {3}})
		symbolCallersFn = func(string, []daemon.CalledSymbol, time.Duration) (daemon.SymbolCallersResult, bool) {
			return daemon.SymbolCallersResult{Files: []daemon.CallingFile{{
				Symbol: daemon.CalledSymbol{Name: "Greet"}, Path: filepath.Join(root, "main.go"), Verified: []int{3},
			}}}, true
		}
		assert.Empty(t, postEdit(editInput(root, "greet.go", greetBefore)))
	})
	t.Run("budget spent on the last file", func(t *testing.T) {
		root := editRepo(t, map[string]string{"greet.go": greetAfter, "main.go": broken})
		stubCallers(t, root, map[string][]int{"main.go": {3}})
		setBudget(t, time.Second)
		prev := readCallerFn
		t.Cleanup(func() { readCallerFn = prev })
		read := 0
		readCallerFn = func(file string) ([]byte, bool) {
			read++
			time.Sleep(postEditBudget + 10*time.Millisecond)
			return prev(file)
		}
		assert.Empty(t, postEdit(editInput(root, "greet.go", greetBefore)))
		assert.Equal(t, 1, read, "the limit must run out in the file, not before it")
	})
	t.Run("budget spent", func(t *testing.T) {
		root := editRepo(t, map[string]string{"greet.go": greetAfter, "main.go": broken})
		stubCallers(t, root, map[string][]int{"main.go": {3}})
		setBudget(t, 20*time.Millisecond)
		answer := symbolCallersFn
		symbolCallersFn = func(p string, s []daemon.CalledSymbol, d time.Duration) (daemon.SymbolCallersResult, bool) {
			time.Sleep(d + 10*time.Millisecond)
			return answer(p, s, d)
		}
		assert.Empty(t, postEdit(editInput(root, "greet.go", greetBefore)))
	})
}

// A caller built only where another variant of the function is keeps compiling.
func TestPostEditRespectsBuildConstraints(t *testing.T) {
	const (
		tag    = "//go:build unix\n\n"
		before = tag + "package sys\n\ntype P struct{}\n\nfunc Open() {}\n\nfunc (P) Kill() {}\n"
		after  = tag + "package sys\n\ntype P struct{}\n\nfunc Open(mode int) {}\n\nfunc (P) Kill(sig int) {}\n"
		caller = "package sys\n\nfunc f(p P) {\n\tOpen()\n\tp.Kill()\n}\n"
	)
	root := editRepo(t, map[string]string{
		"sys_unix.go":    after,
		"use.go":         caller,
		"use_linux.go":   caller,
		"use_windows.go": caller,
		"use_other.go":   "//go:build !unix\n\n" + caller,
	})
	callers := func(names ...string) string {
		files := make(map[string][]int)
		for _, name := range names {
			files[name] = []int{4, 5}
		}
		stubCallers(t, root, files)
		return postEdit(editInput(root, "sys_unix.go", before))
	}

	assert.Empty(t, callers("use_windows.go", "use_other.go"))
	for _, name := range []string{"use.go", "use_linux.go"} {
		assert.Equal(t, "[Gortex] Open now takes 1 argument; 1 call doesn't match: "+name+":4 (passes 0)\n"+
			"[Gortex] P.Kill now takes 1 argument; 1 call doesn't match: "+name+":5 (passes 0)\n", callers(name))
	}
}

func TestPostEditWordsASpread(t *testing.T) {
	root := editRepo(t, map[string]string{
		"sum.go":  "package main\n\nfunc Sum(ns []int) {}\n",
		"main.go": "package main\n\nfunc f(xs []int) {\n\tSum(xs...)\n\tSum(xs)\n}\n",
	})
	stubCallers(t, root, map[string][]int{"main.go": nil})
	assert.Empty(t, postEdit(editInput(root, "sum.go", "package main\n\nfunc Sum(ns []string) {}\n")))
	assert.Equal(t, "[Gortex] Sum now takes 1 argument; 1 call doesn't match: main.go:4 (passes a spread)\n",
		postEdit(editInput(root, "sum.go", "package main\n\nfunc Sum(ns ...int) {}\n")))
}

// The graph knows a receiver by its bare type name, so the file has to show the
// type, or a language server must have resolved the call.
func TestPostEditMethodCallsNeedAKnownReceiver(t *testing.T) {
	const (
		before = "package store\n\ntype Client struct{}\n\nfunc Dial() (*Client, error) { return nil, nil }\n\nfunc (c *Client) Do() {}\n"
		after  = "package store\n\ntype Client struct{}\n\nfunc Dial() (*Client, error) { return nil, nil }\n\nfunc (c *Client) Do(n int) {}\n"
		head   = "package web\n\nimport (\n\t\"net/http\"\n\n\t\"example.com/demo/store\"\n)\n\n"
	)
	cases := []struct {
		name, body string
		verified   []int
		want       string
	}{
		{"declared type", "func f(c *store.Client) { c.Do() }", nil, "web/web.go:9 (passes 0)"},
		{"constructor", "func f() { c, _ := store.Dial(); c.Do() }", nil, "web/web.go:9 (passes 0)"},
		{"same type name in another package", "func f(c *http.Client) { c.Do(nil, nil) }", nil, ""},
		{"unknown receiver", "func f() { c := open(); c.Do() }", nil, ""},
		{"unknown receiver, verified", "func f() { c := open(); c.Do() }", []int{9}, "web/web.go:9 (passes 0)"},
		{"field, verified", "func f(h holder) { h.c.Do() }", []int{9}, "web/web.go:9 (passes 0)"},
		{"another line verified", "func f() { c := open(); c.Do() }", []int{8}, ""},
		{"two on a line, one declared", "func f(a *store.Client, b other) { a.Do(1); b.Do() }", nil, ""},
		{"two on a line, one broken", "func f(a *store.Client, b other) { a.Do(); b.Do() }", nil, "web/web.go:9 (passes 0)"},
		{"two on a line, line verified", "func f(a holder, b other) { a.c.Do(1); b.Do() }", []int{9}, ""},
		{"method expression", "func f(c *store.Client) { (*store.Client).Do(c, 1) }", []int{9}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := editRepo(t, map[string]string{"store/store.go": after, "web/web.go": head + tc.body + "\n"})
			stubCallers(t, root, map[string][]int{"web/web.go": tc.verified})
			want := ""
			if tc.want != "" {
				want = "[Gortex] Client.Do now takes 1 argument; 1 call doesn't match: " + tc.want + "\n"
			}
			assert.Equal(t, want, postEdit(editInput(root, "store/store.go", before)))
		})
	}

	t.Run("verified lines of the edited file have moved", func(t *testing.T) {
		tail := "\nfunc f(h holder) { h.c.Do() }\n"
		root := editRepo(t, map[string]string{"store/store.go": after + tail})
		stubCallers(t, root, map[string][]int{"store/store.go": {9}})
		assert.Empty(t, postEdit(editInput(root, "store/store.go", before+tail)))
	})
}

// Every native edit starts the hook, so one outside Go must cost nothing more.
func TestRunPostToolUseLeavesOtherFilesAlone(t *testing.T) {
	log := filepath.Join(t.TempDir(), "effectiveness.jsonl")
	t.Setenv("GORTEX_HOOK_EFFECTIVENESS_LOG", log)
	probes := 0
	prev := daemonReachableFn
	daemonReachableFn = func() bool { probes++; return false }
	t.Cleanup(func() { daemonReachableFn = prev })
	run := func(tool, file string) {
		runPostToolUse(mustJSON(t, map[string]any{
			"hook_event_name": "PostToolUse", "tool_name": tool, "cwd": t.TempDir(),
			"tool_input": map[string]any{"file_path": file},
		}))
	}
	for _, tool := range []string{"Edit", "Write", "MultiEdit"} {
		run(tool, "/r/README.md")
		run(tool, "")
	}
	assert.Zero(t, probes)
	assert.NoFileExists(t, log)

	run("Edit", "/r/a.go")
	assert.Equal(t, 1, probes)
	assert.FileExists(t, log)
}

func TestPostEditCapsTheList(t *testing.T) {
	body := "package main\n\nfunc main() {\n"
	for range postEditMaxSites + 3 {
		body += "\tGreet(\"a\")\n"
	}
	root := editRepo(t, map[string]string{"greet.go": greetAfter, "main.go": body + "}\n"})
	stubCallers(t, root, map[string][]int{"main.go": {4}})

	out := postEdit(editInput(root, "greet.go", greetBefore))
	assert.Contains(t, out, "13 calls don't match")
	assert.Contains(t, out, "main.go:13 (passes 1), and 3 more\n")
	assert.NotContains(t, out, "main.go:14")
}

func TestSourceBeforeEdit(t *testing.T) {
	edit := func(oldText, newText string) map[string]any {
		return map[string]any{"old_string": oldText, "new_string": newText}
	}
	cases := []struct {
		name  string
		input postHookInput
		after string
		want  string
		ok    bool
	}{
		{"originalFile wins", postHookInput{ToolName: "Edit", ToolInput: edit("x", "b"),
			ToolResponse: map[string]any{"originalFile": "orig"}}, "a b", "orig", true},
		{"null originalFile undoes the edit", postHookInput{ToolName: "Edit", ToolInput: edit("x", "b"),
			ToolResponse: map[string]any{"originalFile": nil}}, "a b", "a x", true},
		{"ambiguous replacement", postHookInput{ToolName: "Edit", ToolInput: edit("x", "b")}, "b b", "", false},
		{"replacement gone", postHookInput{ToolName: "Edit", ToolInput: edit("x", "b")}, "a", "", false},
		{"deletion", postHookInput{ToolName: "Edit", ToolInput: edit("x", "")}, "a", "", false},
		{"edits undone in reverse", postHookInput{ToolName: "MultiEdit",
			ToolInput: map[string]any{"edits": []any{edit("one", "two"), edit("two", "three")}}}, "three", "one", true},
		{"write without originalFile", postHookInput{ToolName: "Write",
			ToolInput: map[string]any{"content": "a"}}, "a", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := sourceBeforeEdit(tc.input, tc.after)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

type callersController struct {
	*fakeController
	asked  daemon.SymbolCallersParams
	result daemon.SymbolCallersResult
}

func (c *callersController) SymbolCallers(_ context.Context, p daemon.SymbolCallersParams) (daemon.SymbolCallersResult, error) {
	c.asked = p
	return c.result, nil
}

// TestRunPostToolUseEditOverTheSocket runs the whole hook on a payload shaped
// like the one Claude Code sends, against a real control socket.
func TestRunPostToolUseEditOverTheSocket(t *testing.T) {
	root := editRepo(t, map[string]string{
		"greet.go": greetAfter,
		"main.go":  "package main\n\nfunc main() { Greet(\"a\") }\n",
	})
	symbol := daemon.CalledSymbol{Name: "Greet"}
	ctrl := &callersController{fakeController: &fakeController{}, result: daemon.SymbolCallersResult{
		Answered: true,
		Files:    []daemon.CallingFile{{Symbol: symbol, Path: filepath.Join(root, "main.go"), Verified: []int{3}}},
	}}
	startTestDaemon(t, ctrl)
	withDaemonReachable(t, true)
	setBudget(t, time.Minute)

	file := filepath.Join(root, "greet.go")
	payload := mustJSON(t, map[string]any{
		"hook_event_name": "PostToolUse",
		"tool_name":       "Edit",
		"cwd":             root,
		"tool_input":      map[string]any{"file_path": file, "old_string": "name string", "new_string": "name, title string"},
		"tool_response":   map[string]any{"filePath": file, "originalFile": greetBefore},
	})
	var out HookOutput
	require.NoError(t, json.Unmarshal([]byte(captureHookStdout(t, func() { runPostToolUse(payload) })), &out))
	require.NotNil(t, out.HookSpecificOutput)
	assert.Equal(t, "[Gortex] Greet now takes 2 arguments; 1 call doesn't match: main.go:3 (passes 1)\n",
		out.HookSpecificOutput.AdditionalContext)
	assert.Empty(t, out.Decision, "an edit is reported on, never blocked")
	assert.Equal(t, daemon.SymbolCallersParams{Path: file, Symbols: []daemon.CalledSymbol{symbol}}, ctrl.asked)
}
