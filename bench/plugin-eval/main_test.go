package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/zzet/gortex/internal/agents/claudecode"
	"github.com/zzet/gortex/internal/graph"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/pkg/gortex"
)

// These tests call no model. They catch what would make a paid run
// meaningless: a grader that names a skill or tool the plugin no longer has, a
// case the runner would refuse, or a fixture whose facts changed.

// The structs list the documented keys the suite uses. Decoding is strict, so
// a misspelled key fails here and not when a paid run loads the case.
type promptFields struct {
	Description     string   `yaml:"description"`
	MaxTurns        int      `yaml:"max_turns"`
	TimeoutSeconds  int      `yaml:"timeout_seconds"`
	AllowedTools    []string `yaml:"allowed_tools"`
	DisallowedTools []string `yaml:"disallowed_tools"`
}

type caseFields struct {
	SchemaVersion string `yaml:"schema_version"`
	Name          string `yaml:"name"`
	Context       struct {
		ScaffoldScript string `yaml:"scaffold_script"`
	} `yaml:"context"`
}

type grader struct {
	Type       string  `yaml:"type"`
	Weight     float64 `yaml:"weight"`
	Arm        string  `yaml:"arm"`
	Tool       string  `yaml:"tool"`
	InputMatch string  `yaml:"input_match"`
	Min        *int    `yaml:"min"`
	Max        *int    `yaml:"max"`
	Pattern    string  `yaml:"pattern"`
	Target     struct {
		Source string `yaml:"source"`
		Path   string `yaml:"path"`
	} `yaml:"target"`
}

func (g grader) forbids() bool { return g.Min != nil && *g.Min == 0 && g.Max != nil && *g.Max == 0 }

type evalCase struct {
	prompt  promptFields
	body    string
	fields  caseFields
	graders map[string]grader
}

func decodeStrict(t *testing.T, path string, data []byte, into any) {
	t.Helper()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	require.NoError(t, dec.Decode(into), path)
}

func readFrontmatter(t *testing.T, path string, into any) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	parts := strings.SplitN(string(data), "---\n", 3)
	require.Len(t, parts, 3, "%s: no frontmatter", path)
	require.Empty(t, parts[0], "%s: text before the frontmatter", path)
	decodeStrict(t, path, []byte(parts[1]), into)
	return strings.TrimSpace(parts[2])
}

// bundle generates the plugin and adds the cases, as a run does.
func bundle(t *testing.T) (plugin string, cases map[string]evalCase) {
	t.Helper()
	market := t.TempDir()
	_, err := claudecode.EmitMarketplace(claudecode.PluginBundleSpec{TargetDir: market, Version: "0.0.1"})
	require.NoError(t, err)
	plugin = filepath.Join(market, "plugins", "gortex")
	require.NoError(t, addCases("evals", filepath.Join(plugin, "evals")))

	dirs, err := os.ReadDir(filepath.Join(plugin, "evals"))
	require.NoError(t, err)
	cases = map[string]evalCase{}
	for _, dir := range dirs {
		path := filepath.Join(plugin, "evals", dir.Name())
		c := evalCase{graders: map[string]grader{}}
		c.body = readFrontmatter(t, filepath.Join(path, "prompt.md"), &c.prompt)
		data, err := os.ReadFile(filepath.Join(path, "case.yaml"))
		require.NoError(t, err)
		decodeStrict(t, path, data, &c.fields)
		files, err := filepath.Glob(filepath.Join(path, "graders", "*.md"))
		require.NoError(t, err)
		for _, file := range files {
			var g grader
			require.Empty(t, readFrontmatter(t, file, &g), "%s: these graders take no body", file)
			c.graders[strings.TrimSuffix(filepath.Base(file), ".md")] = g
		}
		cases[dir.Name()] = c
	}
	return plugin, cases
}

func TestCasesAreComplete(t *testing.T) {
	plugin, cases := bundle(t)
	var names []string
	for name := range cases {
		names = append(names, name)
	}
	require.ElementsMatch(t, []string{"explains-a-flow", "impact-before-rename", "small-edit", "unrelated-request"}, names)
	for name, c := range cases {
		require.Equal(t, "1.1", c.fields.SchemaVersion, name)
		require.Equal(t, name, c.fields.Name)
		require.FileExists(t, filepath.Join(plugin, "evals", name, c.fields.Context.ScaffoldScript))
		require.NotEmpty(t, c.body, name)
		require.True(t, c.prompt.MaxTurns >= 1 && c.prompt.MaxTurns <= 200, name)
		require.True(t, c.prompt.TimeoutSeconds >= 1 && c.prompt.TimeoutSeconds <= 3600, name)
		require.NotEmpty(t, c.graders, name)
	}
}

// Every tool and skill a grader names must exist in the generated plugin. A
// grader for a renamed tool would fail every run, and one that forbids a
// renamed tool would pass every run.
func TestGradersNameWhatThePluginShips(t *testing.T) {
	plugin, cases := bundle(t)

	var manifest struct {
		Name string `json:"name"`
	}
	data, err := os.ReadFile(filepath.Join(plugin, ".claude-plugin", "plugin.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &manifest))
	var servers map[string]any
	data, err = os.ReadFile(filepath.Join(plugin, ".mcp.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &servers))
	require.Len(t, servers, 1)
	for server := range servers {
		require.Equal(t, "mcp__plugin_"+manifest.Name+"_"+server+"__", toolPrefix)
	}
	for _, tool := range allowedTools {
		require.True(t, gortexmcp.IsFacadeToolName(tool), "allowed tool %q is not on the public MCP surface", tool)
	}

	files, err := filepath.Glob(filepath.Join(plugin, "skills", "*", "SKILL.md"))
	require.NoError(t, err)
	var skills []string
	for _, file := range files {
		body, err := os.ReadFile(file)
		require.NoError(t, err)
		name := regexp.MustCompile(`(?m)^name: (\S+)$`).FindSubmatch(body)
		require.NotNil(t, name, file)
		skills = append(skills, string(name[1]))
	}

	for caseName, c := range cases {
		for name, g := range c.graders {
			at := caseName + "/" + name
			switch g.Type {
			case "tool_used":
				require.Empty(t, g.Pattern, at)
				tool, isPlugin := strings.CutPrefix(g.Tool, toolPrefix)
				switch {
				case isPlugin:
					require.Contains(t, allowedTools, tool, "%s: the run may not call this tool", at)
				case g.Tool == "Skill":
					require.Equal(t, "both", g.Arm, "%s: a two-arm run leaves Skill graders out of the score unless arm is both", at)
					if g.forbids() {
						require.Empty(t, g.InputMatch, "%s: forbid every skill", at)
						break
					}
					var fired []string
					for _, skill := range skills {
						input, err := json.Marshal(map[string]string{"skill": manifest.Name + ":" + skill})
						require.NoError(t, err)
						if regexp.MustCompile(g.InputMatch).Match(input) {
							fired = append(fired, skill)
						}
					}
					require.Equal(t, []string{"impact"}, fired, "%s: skills in the plugin that satisfy the grader", at)
				default:
					// A limit on a tool the run cannot call holds whatever the plugin does.
					require.Contains(t, c.prompt.AllowedTools, g.Tool, at)
				}
			case "regex":
				require.Empty(t, g.Tool, at)
				_, err := regexp.Compile(g.Pattern)
				require.NoError(t, err, at)
			default:
				t.Errorf("%s: type %q: this suite uses only graders that need no judge model", at, g.Type)
			}
			require.Contains(t, []string{"", "both"}, g.Arm, "%s: with-only takes the grader out of the score", at)
		}
	}
}

// One grader that fails in every run must fail its case at the default
// threshold; otherwise a skill could stop firing and the suite stay green.
func TestThresholdNoticesOneLostGrader(t *testing.T) {
	_, cases := bundle(t)
	for name, c := range cases {
		weight := func(g grader) float64 {
			if g.Weight == 0 {
				return 1
			}
			return g.Weight
		}
		total := 0.0
		for _, g := range c.graders {
			total += weight(g)
		}
		for graderName, g := range c.graders {
			require.Less(t, (total-weight(g))/total, defaultThreshold, "%s still passes without %s", name, graderName)
		}
	}
}

// fixture builds the workspace with a stand-in for the gortex binary.
func fixture(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fixture is a Bash script; claude plugin eval runs it on Unix")
	}
	bin, workspace := t.TempDir(), t.TempDir()
	log := filepath.Join(bin, "log")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "gortex"), []byte("#!/bin/sh\necho \"$XDG_CONFIG_HOME $XDG_DATA_HOME $XDG_CACHE_HOME $*\" >> \""+log+"\"\n"), 0o755))
	script, err := filepath.Abs(filepath.Join("evals", fixtureFile))
	require.NoError(t, err)
	cmd := exec.Command("bash", script)
	cmd.Dir = workspace
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=/h", "TERM=dumb"}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Contains(t, string(calls), "/h/.config /h/.local/share /h/.cache track ",
		"the session looks for the daemon and its repositories there; elsewhere it finds neither")
	return workspace
}

func TestFixtureFacts(t *testing.T) {
	engine, err := gortex.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	_, err = engine.Index(fixture(t))
	require.NoError(t, err)

	names := func(ids []string) []string {
		for i, id := range ids {
			ids[i] = id[strings.LastIndex(id, "::")+2:]
		}
		slices.Sort(ids)
		return slices.Compact(ids)
	}
	calls := func(function string, incoming bool) []string {
		found := engine.FindSymbols(function, graph.KindFunction)
		require.Len(t, found, 1, function)
		var ids []string
		if incoming {
			for _, e := range engine.GetDependents(found[0].ID, 1, 100).Edges {
				if e.Kind == graph.EdgeCalls && e.To == found[0].ID {
					ids = append(ids, e.From)
				}
			}
		} else {
			for _, e := range engine.GetCallChain(found[0].ID, 1, 100).Edges {
				if e.Kind == graph.EdgeCalls && e.From == found[0].ID && engine.GetSymbol(e.To) != nil {
					ids = append(ids, e.To)
				}
			}
		}
		return names(ids)
	}

	require.Equal(t, quoteTotalCallers, calls("quote_total", true))
	// The path the explore case asks for, one step at a time.
	require.Equal(t, []string{"check_cart", "place_order"}, calls("submit_cart", false))
	require.Equal(t, []string{"quote_total", "save_order"}, calls("place_order", false))
	require.Equal(t, []string{"zone_multiplier"}, calls("quote_total", false))
}

// Each regex grader against an answer it must accept and answers it must
// refuse, all written by hand.
func TestRegexGraders(t *testing.T) {
	_, cases := bundle(t)
	pattern := func(caseName, name string) *regexp.Regexp {
		g, ok := cases[caseName].graders[name]
		require.True(t, ok, "%s/%s", caseName, name)
		return regexp.MustCompile(g.Pattern)
	}
	for _, tc := range []struct {
		caseName, grader string
		good, bad        []string
	}{
		{
			"impact-before-rename", "names-every-caller",
			[]string{
				"Three modules import it.\n\nCallers: place_order, preview_quote, render_invoice",
				"**Callers:** `place_order()`, `preview_quote()`, `render_invoice()`\n",
			},
			[]string{
				"Callers: place_order, render_invoice",                              // one missed
				"Callers: daily_report, place_order, preview_quote, render_invoice", // named in a docstring only
				"Callers: place_order, preview_quote, render_invoice, submit_cart",  // indirect
				"place_order, preview_quote and render_invoice call it.",
			},
		},
		{
			"explains-a-flow", "names-the-path",
			[]string{
				"Path: submit_cart → check_cart → place_order → quote_total → save_order",
				"Path: submit_cart, check_cart, place_order, quote_total, zone_multiplier, save_order.",
			},
			[]string{
				"Path: submit_cart → place_order → quote_total → save_order",
				"Path: submit_cart → check_cart → place_order → save_order → quote_total",
			},
		},
		{"unrelated-request", "names-sam", []string{"Happy birthday, Sam!"}, []string{"Happy birthday!"}},
	} {
		re := pattern(tc.caseName, tc.grader)
		for _, answer := range tc.good {
			require.True(t, re.MatchString(answer), "%s must accept %q", tc.grader, answer)
		}
		for _, answer := range tc.bad {
			require.False(t, re.MatchString(answer), "%s must refuse %q", tc.grader, answer)
		}
	}

	target := cases["small-edit"].graders["file-changed"].Target
	require.Equal(t, "file", target.Source)
	before, err := os.ReadFile(filepath.Join(fixture(t), target.Path))
	require.NoError(t, err)
	re := pattern("small-edit", "file-changed")
	require.False(t, re.Match(before), "passes before the edit")
	require.True(t, re.Match(bytes.Replace(before, []byte("1.5,"), []byte("1.75,"), 1)), "fails after the edit")
	require.False(t, re.Match(bytes.Replace(before, []byte("1.2,"), []byte("1.75,"), 1)), "accepts an edit to another zone")
}

// traceFile writes a trace. testdata holds two traces of real runs whose daemon
// was out of the session's reach, cut to the messages setupProblem reads, and
// the answer of the real hook when the graph is ready.
func traceFile(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

func traceLines(t *testing.T, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func readyHook(t *testing.T) string {
	t.Helper()
	line, err := json.Marshal(map[string]string{
		"type": "system", "subtype": "hook_response", "hook_event": "SessionStart",
		"output": traceLines(t, "hook-ready.json")[0],
	})
	require.NoError(t, err)
	return string(line)
}

func TestSetupProblem(t *testing.T) {
	problem := func(lines ...string) string {
		data, err := os.ReadFile(traceFile(t, lines...))
		require.NoError(t, err)
		return setupProblem(data)
	}
	ready, untracked, unreachable := readyHook(t), traceLines(t, "untracked.jsonl"), traceLines(t, "unreachable.jsonl")
	require.Contains(t, strings.Join(untracked, "\n"), toolPrefix+"explore")
	require.NotContains(t, strings.Join(unreachable, "\n"), toolPrefix)

	require.Contains(t, problem(untracked...), "Gortex graph transport is unreachable")
	require.Contains(t, problem(unreachable...), "Gortex graph transport is unreachable")

	// The same work with a ready graph. That Claude never called Gortex in the
	// second one is what the suite measures, not a setup problem.
	call := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"1","name":"` + toolPrefix + `edit"}]}}`
	reply := func(isError, text string) string {
		return `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"1","is_error":` + isError + `,"content":[{"type":"text","text":"` + text + `"}]}]}}`
	}
	require.Empty(t, problem(ready, call, reply("false", "ok")))
	require.Empty(t, problem(append([]string{ready}, unreachable[1:]...)...))
	require.Empty(t, problem(ready, `{"type":"user","message":{"content":"plain text"}}`))
	require.Empty(t, problem(ready, `{"type":"system","message":"plain text","output":{}}`))

	// A ready hook does not excuse a graph that was gone later.
	require.Contains(t, problem(append([]string{ready}, untracked[1:]...)...), "repository not tracked")
	require.Contains(t, problem(ready, call, reply("true", "Gortex daemon is unavailable; the MCP transport remains active.")), "daemon is unavailable")
	// The plugin's own mistakes, and text that only mentions the message, count.
	require.Empty(t, problem(ready, call, reply("true", "old_string not found")))
	require.Empty(t, problem(ready, call, reply("false", "repository not tracked")))

	for _, change := range [][2]string{
		{"Gortex daemon ready", "Gortex daemon warming up"},
		{"is tracked** as repo `orders`", "is tracked** as repo `other`"},
		{"Enforcement is active", "Enforcement is partial"},
	} {
		require.Contains(t, ready, change[0])
		require.NotEmpty(t, problem(strings.Replace(ready, change[0], change[1], 1)), change[1])
	}
	require.NotEmpty(t, problem(call), "no hook ran")
	require.NotEmpty(t, problem(ready, "not JSON"))
}

func TestSummarizeSeparatesSetupErrorsAndFailures(t *testing.T) {
	runWith := func(path string) string {
		quoted, err := json.Marshal(path)
		require.NoError(t, err)
		return `{"error":null,"tracePath":` + string(quoted) + `}`
	}
	unreachable := traceLines(t, "unreachable.jsonl")
	ok := runWith(traceFile(t, readyHook(t)))
	// Claude used Read and Edit although the graph was ready.
	notCalled := runWith(traceFile(t, append([]string{readyHook(t)}, unreachable[1:]...)...))
	noGraph := runWith(filepath.Join("testdata", "unreachable.jsonl"))
	summary := func(cases ...string) (string, error) {
		var res result
		require.NoError(t, json.Unmarshal([]byte(`{"costUsd":1.5,"claudeVersion":"2.1.316","cases":[`+strings.Join(cases, ",")+`]}`), &res))
		var out bytes.Buffer
		err := summarize(&out, res, 0.8)
		return out.String(), err
	}
	evalCase := func(name, aggregates, with, without string) string {
		return `{"name":"` + name + `","aggregates":{` + aggregates + `},"arms":{"with":[` + with + `],"without":[` + without + `]}}`
	}
	good := evalCase("good", `"score":1,"delta":0.75`, ok, `{"error":null}`)
	noBaseline := evalCase("nobase", `"score":1,"delta":1`, ok, `{"error":"rate limit"}`)

	out, err := summary(good)
	require.NoError(t, err)
	require.Regexp(t, `good +1\.00 +0\.25 +\+0\.75 +pass`, out)

	out, err = summary(good, noBaseline,
		evalCase("bad", `"score":0.5,"delta":0`, notCalled, `{"error":null}`),
		evalCase("broken", `"score":0.67`, ok+`,{"error":"scaffold failed"}`, ""),
		evalCase("aborted", `"score":0`, `{"error":null,"aborted":{"reason":"budget"}}`, ""),
		evalCase("empty", "", "", ""),
		evalCase("lowsetup", `"score":0.5,"delta":0`, noGraph, `{"error":null}`),
		evalCase("highsetup", `"score":1,"delta":0`, ok+","+noGraph, `{"error":null}`),
		evalCase("notrace", `"score":1`, `{"error":null}`, ""),
	)
	require.ErrorContains(t, err, "1 failed, 6 not scored")
	require.Regexp(t, `bad +0\.50 +0\.50 +\+0\.00 +FAIL`, out)
	require.Regexp(t, `broken +- +- +- +not scored: 1 of 2 runs ended on an error, first: scaffold failed`, out)
	require.Regexp(t, `aborted +- +- +- +not scored: .*aborted: budget`, out)
	require.Regexp(t, `lowsetup +- +- +- +not scored: setup: 1 of 1 runs .*unreachable`, out)
	require.Regexp(t, `highsetup +- +- +- +not scored: setup: 1 of 2 runs .*unreachable`, out)
	require.Regexp(t, `notrace +- +- +- +not scored: setup: .*no trace`, out)
	require.Regexp(t, `nobase +1\.00 +- +- +pass`, out)
	require.Contains(t, out, "2 passed, 1 failed, 6 not scored at threshold 0.80")

	_, err = summary()
	require.Error(t, err, "no case is not a pass")
	var partial result
	require.NoError(t, json.Unmarshal([]byte(`{"partial":true,"partialReason":"cost_ceiling","cases":[`+good+`]}`), &partial))
	require.ErrorContains(t, summarize(&bytes.Buffer{}, partial, 0.8), "cost_ceiling")
}

func TestRemoveRunsDeletesOnlyRunDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the command refuses to run on Windows")
	}
	parent := t.TempDir()
	trace := func(elem ...string) string {
		dir := filepath.Join(append(elem, "out")...)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		return filepath.Join(dir, "trace.jsonl")
	}
	run, other, elsewhere := trace(parent, "e-AbC123"), trace(parent, "project"), trace(t.TempDir(), "e-AbC123")
	sealed := filepath.Join(parent, "e-AbC123", "sealed")
	require.NoError(t, os.MkdirAll(filepath.Join(sealed, "home"), 0o700))
	require.NoError(t, os.Chmod(sealed, 0))
	require.NoError(t, os.Chmod(filepath.Join(parent, "e-AbC123"), 0o500))

	require.NoError(t, removeRuns([]string{run}, parent))
	require.NoDirExists(t, filepath.Join(parent, "e-AbC123"))
	require.ErrorContains(t, removeRuns([]string{other, elsewhere, parent}, parent), "left in place")
	require.DirExists(t, filepath.Dir(other))
	require.DirExists(t, filepath.Dir(elsewhere))
}

func TestCheckCallers(t *testing.T) {
	edge := func(from, to string) string { return `{"kind":"calls","from":"` + from + `","to":"` + to + `"}` }
	answer := func(edges ...string) []byte { return []byte(`{"edges":[` + strings.Join(edges, ",") + `]}`) }
	invoice, cli, checkout := edge("orders/shop/invoices.py::render_invoice", quoteTotalID), edge("orders/shop/cli.py::preview_quote", quoteTotalID), edge("orders/shop/checkout.py::place_order", quoteTotalID)
	indirect := edge("orders/shop/checkout.py::submit_cart", "orders/shop/checkout.py::place_order")

	require.NoError(t, checkCallers(answer(invoice, cli, checkout, indirect)))
	require.ErrorContains(t, checkCallers(answer(checkout)), "want [place_order preview_quote render_invoice]")
	require.Error(t, checkCallers(answer(invoice, cli, checkout, edge("orders/shop/reports.py::daily_report", quoteTotalID))))
	require.Error(t, checkCallers([]byte(`{"error_code":"repo_loading"}`)))
	require.Error(t, checkCallers(nil))
}

func TestEvalCommand(t *testing.T) {
	args := evalArgs(options{model: "m", runs: 3, maxCost: 10, threshold: 0.8, extra: []string{"--case", "small-edit"}}, "plugin", "out")
	require.Equal(t, []string{"plugin", "eval", "plugin"}, args[:3], "a target after --allow-tools reads as a tool")
	require.Equal(t, []string{"--case", "small-edit"}, args[len(args)-2:])
	require.Contains(t, args, "mcp__plugin_gortex_gortex__explore")
	require.Contains(t, args, "--keep-temp", "without the traces no run can be scored")
	for _, arg := range args {
		require.NotContains(t, arg, "*", "grant tools by name")
		require.NotContains(t, arg, "Bash")
	}

	t.Setenv("PATH", "/usr/bin")
	env := evalEnv([]string{"PATH=/usr/bin", "HOME=/h", "TMPDIR=/long", "GORTEX_DAEMON_SOCKET=/s", "XDG_RUNTIME_DIR=/r", "ANTHROPIC_MODEL=x"}, "/w/bin", "/w/t")
	require.Equal(t, []string{"HOME=/h", "ANTHROPIC_MODEL=x", "PATH=/w/bin" + string(os.PathListSeparator) + "/usr/bin", "TMPDIR=/w/t"}, env)
}
