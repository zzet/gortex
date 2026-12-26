// Command plugin-eval measures whether the Claude Code plugin's skills and
// hooks lead Claude to use Gortex. It generates the plugin into a temporary
// directory, adds the cases in evals/, checks the setup without a model, and
// then runs `claude plugin eval`. See README.md.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	evalsDir    = "bench/plugin-eval/evals"
	fixtureFile = "fixture.sh"
	keepTemp    = "--keep-temp"
	toolPrefix  = "mcp__plugin_gortex_gortex__"

	// defaultThreshold fails a case that loses any one grader in every run and
	// tolerates one that slips once in three.
	defaultThreshold = 0.8

	// quoteTotalID is the server's ID for quote_total in the tracked fixture.
	quoteTotalID = "orders/shop/pricing.py::quote_total"
)

// allowedTools are the plugin tools a run may call: what the cases need, and
// nothing that publishes, stores memories or administers the daemon. Claude
// can still try another tool; the call is refused.
var allowedTools = []string{
	"analyze", "capabilities", "change", "edit", "explore", "read",
	"refactor", "relations", "response", "review", "search", "trace",
}

// quoteTotalCallers are the direct callers of quote_total in fixture.sh,
// worked out by reading it. The impact case's grader expects this list.
var quoteTotalCallers = []string{"place_order", "preview_quote", "render_invoice"}

type options struct {
	check     bool
	model     string
	runs      int
	maxCost   float64
	threshold float64
	out       string
	extra     []string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := command(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "plugin-eval:", err)
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string) error {
	var opts options
	flags := flag.NewFlagSet("plugin-eval", flag.ContinueOnError)
	flags.BoolVar(&opts.check, "check", false, "check the setup and stop before the first model call")
	flags.StringVar(&opts.model, "model", "", "model under test (required without -check)")
	flags.IntVar(&opts.runs, "runs", 3, "runs per case and arm")
	flags.Float64Var(&opts.maxCost, "max-cost-usd", 10, "stop starting runs once the list-price estimate reaches this")
	flags.Float64Var(&opts.threshold, "threshold", defaultThreshold, "score a case needs to pass")
	flags.StringVar(&opts.out, "out", "bench/results/plugin-eval", "directory for the report and the JSON result")
	if err := flags.Parse(args); err != nil {
		return err
	}
	opts.extra = flags.Args()
	if runtime.GOOS == "windows" {
		return errors.New("needs bash; run it under WSL2")
	}
	if !opts.check && opts.model == "" {
		return errors.New("-model is required, so that a model rollout is not mistaken for a plugin change")
	}

	// A short path: the daemon's socket lives below the run's temporary home,
	// and a Unix socket path is limited to about 104 bytes.
	work, err := os.MkdirTemp("/tmp", "gxe-")
	if err != nil {
		return err
	}
	if work, err = filepath.EvalSymlinks(work); err != nil {
		return err
	}
	bin, tmp := filepath.Join(work, "bin"), filepath.Join(work, "t")
	var kept []string
	defer func() {
		// A leftover must not turn a paid result into a failure.
		if err := errors.Join(stopDaemons(bin), removeRuns(kept, filepath.Dir(work)), os.RemoveAll(work)); err != nil {
			fmt.Fprintln(os.Stderr, "plugin-eval: cleanup:", err)
		}
	}()
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return err
	}

	gortex, market := filepath.Join(bin, "gortex"), filepath.Join(work, "claude-plugin")
	plugin := filepath.Join(market, "plugins", "gortex")
	if err := runCommand(ctx, nil, "go", "build", "-trimpath", "-o", gortex, "./cmd/gortex"); err != nil {
		return err
	}
	if err := runCommand(ctx, nil, gortex, "plugin", "emit", "--target", market); err != nil {
		return err
	}
	if err := addCases(evalsDir, filepath.Join(plugin, "evals")); err != nil {
		return err
	}
	if err := runCommand(ctx, nil, "claude", "plugin", "validate", "--strict", plugin); err != nil {
		return err
	}
	if err := checkSession(ctx, plugin, bin, tmp); err != nil {
		return fmt.Errorf("setup check, before any model call: %w", err)
	}
	fmt.Println("✓ the hook, the MCP server and the tracked fixture work together; no model was called")
	if opts.check {
		return nil
	}

	out, err := filepath.Abs(filepath.Join(opts.out, time.Now().UTC().Format("20060102T150405Z")))
	if err != nil {
		return err
	}
	runErr := runCommand(ctx, evalEnv(os.Environ(), bin, tmp), "claude", evalArgs(opts, plugin, out)...)
	data, err := os.ReadFile(filepath.Join(out, "aggregate-result.json"))
	if err != nil {
		return errors.Join(runErr, err)
	}
	var res result
	if err := json.Unmarshal(data, &res); err != nil {
		return errors.Join(runErr, fmt.Errorf("aggregate-result.json: %w", err))
	}
	if !slices.Contains(opts.extra, keepTemp) {
		kept = res.traces()
	}
	return errors.Join(runErr, summarize(os.Stdout, res, opts.threshold))
}

func runCommand(ctx context.Context, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	// An interrupted eval still writes its partial results, so ask it to stop.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 30 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", filepath.Base(name), args[0], err)
	}
	return nil
}

// addCases copies the cases into the generated plugin. The runner only accepts
// a scaffold script inside the case directory, so each case gets a copy of the
// shared fixture.
func addCases(src, dst string) error {
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		return err
	}
	fixture, err := os.ReadFile(filepath.Join(src, fixtureFile))
	if err != nil {
		return err
	}
	cases, err := filepath.Glob(filepath.Join(dst, "*", "prompt.md"))
	if err != nil {
		return err
	}
	for _, prompt := range cases {
		if err := os.WriteFile(filepath.Join(filepath.Dir(prompt), fixtureFile), fixture, 0o755); err != nil {
			return err
		}
	}
	return os.Remove(filepath.Join(dst, fixtureFile))
}

// checkSession builds the fixture the way a run does, then starts what Claude
// Code starts in a session: the plugin's SessionStart hook and its MCP server.
// The hook must report the graph ready and the server must name the callers of
// quote_total. A broken setup then stops here and not as a paid run that looks
// like a routing failure.
func checkSession(ctx context.Context, plugin, bin, tmp string) error {
	home := filepath.Join(tmp, "check", "home")
	workspace := filepath.Join(home, "cwd")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return err
	}
	scaffoldEnv := []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + tmp, "TERM=dumb"}
	// Claude Code points these into the run's home for the session, but not for
	// the scaffold script. Seen with 2.1.358 on macOS; not documented.
	sessionEnv := append(slices.Clone(scaffoldEnv), "CLAUDE_PLUGIN_ROOT="+plugin, "CLAUDE_PROJECT_DIR="+workspace,
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"),
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"))

	script, err := filepath.Abs(filepath.Join(evalsDir, fixtureFile))
	if err != nil {
		return err
	}
	scaffold := exec.CommandContext(ctx, "bash", script)
	scaffold.Dir, scaffold.Env, scaffold.Stderr = workspace, scaffoldEnv, os.Stderr
	if err := scaffold.Run(); err != nil {
		return fmt.Errorf("%s: %w", fixtureFile, err)
	}
	if err := checkHook(ctx, plugin, workspace, sessionEnv); err != nil {
		return err
	}
	return checkServer(ctx, plugin, bin, workspace, sessionEnv)
}

// checkHook runs the plugin's SessionStart hook. Its answer goes through the
// check that later reads the traces, so a reworded hook fails here for free.
func checkHook(ctx context.Context, plugin, workspace string, env []string) error {
	var config struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := readJSON(filepath.Join(plugin, "hooks", "hooks.json"), &config); err != nil {
		return err
	}
	groups := config.Hooks["SessionStart"]
	if len(groups) != 1 || len(groups[0].Hooks) != 1 {
		return errors.New("hooks.json: want one SessionStart hook")
	}
	input, err := json.Marshal(map[string]string{
		"hook_event_name": "SessionStart", "source": "startup", "session_id": "check", "cwd": workspace,
	})
	if err != nil {
		return err
	}
	hook := exec.CommandContext(ctx, "bash", "-c", groups[0].Hooks[0].Command)
	hook.Dir, hook.Env, hook.Stdin, hook.Stderr = workspace, env, bytes.NewReader(input), os.Stderr
	out, err := hook.Output()
	if err != nil {
		return fmt.Errorf("SessionStart hook: %w", err)
	}
	if problem := hookProblem(string(out)); problem != "" {
		return errors.New(problem)
	}
	return nil
}

// checkServer asks the plugin's MCP server who calls quote_total.
func checkServer(ctx context.Context, plugin, bin, workspace string, env []string) error {
	var servers map[string]struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if err := readJSON(filepath.Join(plugin, ".mcp.json"), &servers); err != nil {
		return err
	}
	server, ok := servers["gortex"]
	if !ok || server.Command != "gortex" {
		return fmt.Errorf(".mcp.json: no server that starts gortex: %v", servers)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	session, err := client.NewStdioMCPClientWithOptions(filepath.Join(bin, "gortex"), env, server.Args,
		transport.WithCommandFunc(func(ctx context.Context, name string, env, args []string) (*exec.Cmd, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Dir, cmd.Env = workspace, env
			return cmd, nil
		}))
	if err != nil {
		return fmt.Errorf("MCP server: %w", err)
	}
	defer session.Close()
	hello := mcp.InitializeRequest{}
	hello.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	hello.Params.ClientInfo = mcp.Implementation{Name: "plugin-eval-check", Version: "1"}
	if _, err := session.Initialize(ctx, hello); err != nil {
		return fmt.Errorf("MCP server: %w", err)
	}
	call := mcp.CallToolRequest{}
	call.Params.Name = "relations"
	call.Params.Arguments = map[string]any{
		"operation": "callers", "target": map[string]any{"symbol": quoteTotalID}, "format": "json",
	}
	answer, err := session.CallTool(ctx, call)
	if err != nil {
		return fmt.Errorf("MCP server: relations: %w", err)
	}
	if len(answer.Content) == 0 {
		return errors.New("MCP server: relations: empty answer")
	}
	text, _ := answer.Content[0].(mcp.TextContent)
	return checkCallers([]byte(text.Text))
}

func readJSON(path string, into any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return nil
}

// checkCallers compares the direct callers in the server's answer with the
// hand-worked list. The answer also holds callers of callers.
func checkCallers(answer []byte) error {
	var graph struct {
		Edges []struct {
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"edges"`
	}
	if err := json.Unmarshal(answer, &graph); err != nil {
		return fmt.Errorf("callers of quote_total: %w: %s", err, answer)
	}
	var found []string
	for _, edge := range graph.Edges {
		if edge.To == quoteTotalID {
			found = append(found, edge.From[strings.LastIndex(edge.From, ":")+1:])
		}
	}
	slices.Sort(found)
	if !slices.Equal(found, quoteTotalCallers) {
		return fmt.Errorf("the server names %v as direct callers of quote_total, want %v", found, quoteTotalCallers)
	}
	return nil
}

// evalEnv puts the built binary first on PATH and removes what could lead a
// run to the user's own daemon, store or settings instead of its temporary home.
func evalEnv(environ []string, bin, tmp string) []string {
	path := os.Getenv("PATH")
	env := slices.DeleteFunc(slices.Clone(environ), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return name == "PATH" || name == "TMPDIR" ||
			strings.HasPrefix(name, "GORTEX_") || strings.HasPrefix(name, "XDG_")
	})
	return append(env, "PATH="+bin+string(os.PathListSeparator)+path, "TMPDIR="+tmp)
}

func evalArgs(opts options, plugin, out string) []string {
	args := []string{
		"plugin", "eval", plugin,
		// The plugin and its cases were generated from this checkout just now.
		"--trust-plugin", "--scaffold", "--allow-real-servers", "--no-publish",
		"--model", opts.model,
		"--runs", strconv.Itoa(opts.runs),
		"--max-cost-usd", strconv.FormatFloat(opts.maxCost, 'f', -1, 64),
		"--threshold", strconv.FormatFloat(opts.threshold, 'f', -1, 64),
		"--output-dir", out,
		// Edit and Write too: the baseline needs a way to make the edit, and
		// the plugin must win against the native tools, not replace them.
		"--allow-tools", "Edit", "Write",
	}
	for _, tool := range allowedTools {
		args = append(args, toolPrefix+tool)
	}
	// Without it the traces are gone before setupProblem can read them.
	if !slices.Contains(opts.extra, keepTemp) {
		args = append(args, keepTemp)
	}
	return append(args, opts.extra...)
}

// result holds the fields of aggregate-result.json that the summary needs. All
// but tracePath are documented:
// https://code.claude.com/docs/en/plugin-evals#json-result
type result struct {
	Partial       bool    `json:"partial"`
	PartialReason string  `json:"partialReason"`
	CostUSD       float64 `json:"costUsd"`
	ClaudeVersion string  `json:"claudeVersion"`
	Cases         []struct {
		Name       string `json:"name"`
		Aggregates struct {
			Score *float64 `json:"score"`
			Delta *float64 `json:"delta"`
		} `json:"aggregates"`
		Arms struct {
			With    []evalRun `json:"with"`
			Without []evalRun `json:"without"`
		} `json:"arms"`
	} `json:"cases"`
}

type evalRun struct {
	Error   *string `json:"error"`
	Aborted *struct {
		Reason string `json:"reason"`
	} `json:"aborted"`
	TracePath string `json:"tracePath"`
}

// traces lists the trace files of every run.
func (r result) traces() []string {
	var paths []string
	for _, c := range r.Cases {
		for _, run := range slices.Concat(c.Arms.With, c.Arms.Without) {
			if run.TracePath != "" {
				paths = append(paths, run.TracePath)
			}
		}
	}
	return paths
}

// setupProblems returns why runs with the plugin did not show a working graph.
func setupProblems(runs []evalRun) []string {
	var problems []string
	for _, run := range runs {
		trace, err := os.ReadFile(run.TracePath)
		if err != nil {
			problems = append(problems, fmt.Sprintf("no trace to check: %v", err))
		} else if problem := setupProblem(trace); problem != "" {
			problems = append(problems, problem)
		}
	}
	return problems
}

// setupProblem reads the trace of a run with the plugin and says why Gortex was
// not usable in it, or returns "". Such a run says nothing about routing: the
// hooks stand down and Claude rightly works without the graph. The hook must
// have reported a working graph; a trace that does not show one is a problem.
func setupProblem(trace []byte) string {
	hook := "the trace has no SessionStart hook"
	calls := map[string]bool{}
	for line := range bytes.Lines(trace) {
		var event struct {
			Type      string `json:"type"`
			Subtype   string `json:"subtype"`
			HookEvent string `json:"hook_event"`
			Output    string `json:"output"`
			Message   struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		// Another kind of message may use these names for other types; Unmarshal
		// then skips the field.
		var otherType *json.UnmarshalTypeError
		if err := json.Unmarshal(line, &event); err != nil && !errors.As(err, &otherType) {
			return fmt.Sprintf("unreadable trace: %v", err)
		}
		if event.Subtype == "hook_response" && event.HookEvent == "SessionStart" {
			if hook = hookProblem(event.Output); hook != "" {
				return hook
			}
		}
		var blocks []struct {
			Type      string          `json:"type"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
			Content   json.RawMessage `json:"content"`
		}
		if json.Unmarshal(event.Message.Content, &blocks) != nil {
			continue // no message, or one that is plain text
		}
		for _, block := range blocks {
			if block.Type == "tool_use" && strings.HasPrefix(block.Name, toolPrefix) {
				calls[block.ID] = true
			}
			if !block.IsError || !calls[block.ToolUseID] {
				continue
			}
			for _, lost := range []string{"repository not tracked", "Gortex daemon is unavailable"} {
				if bytes.Contains(block.Content, []byte(lost)) {
					return "a graph call failed: " + lost
				}
			}
		}
	}
	return hook
}

// hookProblem says why the SessionStart hook's answer does not report a ready
// graph that tracks the fixture, or returns "".
func hookProblem(output string) string {
	var answer struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(output), &answer); err != nil {
		return fmt.Sprintf("the SessionStart hook gave no JSON: %v", err)
	}
	context := answer.HookSpecificOutput.AdditionalContext
	for _, want := range []string{"Gortex daemon ready", "is tracked** as repo `orders`", "Enforcement is active"} {
		if !strings.Contains(context, want) {
			// The line after the heading states what the hook found.
			_, found, _ := strings.Cut(context, "\n\n")
			found, _, _ = strings.Cut(found, "\n")
			if runes := []rune(found); len(runes) > 120 {
				found = string(runes[:120]) + "…"
			}
			return fmt.Sprintf("the SessionStart hook does not report %q; it says %q", want, found)
		}
	}
	return ""
}

// runErrors returns why runs ended abnormally.
func runErrors(runs []evalRun) []string {
	var reasons []string
	for _, run := range runs {
		switch {
		case run.Error != nil && *run.Error != "":
			reasons = append(reasons, *run.Error)
		case run.Aborted != nil:
			reasons = append(reasons, "aborted: "+run.Aborted.Reason)
		}
	}
	return reasons
}

// summarize prints one line per case. `claude plugin eval` scores a run that
// ended on an error as 0, and grades one without a working graph like any
// other. Both read like a plugin that did not work, so a case with such a run
// is "not scored" here, never a pass or a failure. It returns an error unless
// every case passed.
func summarize(w io.Writer, res result, threshold float64) error {
	var passed, failed, notScored int
	fmt.Fprintf(w, "\n%-24s %6s %6s %6s  %s\n", "CASE", "WITH", "W/OUT", "DELTA", "RESULT")
	for _, c := range res.Cases {
		with, without, delta, verdict := "-", "-", "-", ""
		reasons := runErrors(c.Arms.With)
		var setup []string
		if len(reasons) == 0 {
			setup = setupProblems(c.Arms.With)
		}
		switch {
		case len(reasons) > 0:
			notScored++
			verdict = fmt.Sprintf("not scored: %d of %d runs ended on an error, first: %s", len(reasons), len(c.Arms.With), reasons[0])
		case c.Aggregates.Score == nil || len(c.Arms.With) == 0:
			notScored++
			verdict = "not scored: no completed run"
		case len(setup) > 0:
			notScored++
			verdict = fmt.Sprintf("not scored: setup: %d of %d runs did not show a working graph, first: %s", len(setup), len(c.Arms.With), setup[0])
		default:
			score := *c.Aggregates.Score
			with = fmt.Sprintf("%.2f", score)
			if c.Aggregates.Delta != nil && len(runErrors(c.Arms.Without)) == 0 {
				without, delta = fmt.Sprintf("%.2f", score-*c.Aggregates.Delta), fmt.Sprintf("%+.2f", *c.Aggregates.Delta)
			}
			if score >= threshold {
				passed++
				verdict = "pass"
			} else {
				failed++
				verdict = "FAIL"
			}
		}
		fmt.Fprintf(w, "%-24s %6s %6s %6s  %s\n", c.Name, with, without, delta, verdict)
	}
	fmt.Fprintf(w, "\n%d passed, %d failed, %d not scored at threshold %.2f · about $%.2f at list price · Claude Code %s\n",
		passed, failed, notScored, threshold, res.CostUSD, res.ClaudeVersion)
	if res.Partial {
		return fmt.Errorf("partial result (%s): leave it out of comparisons", res.PartialReason)
	}
	if failed > 0 || notScored > 0 || passed == 0 {
		return fmt.Errorf("%d failed, %d not scored", failed, notScored)
	}
	return nil
}

// removeRuns deletes the run directories that --keep-temp left in parent. Claude
// Code names them e-XXXXXX and seals the part the plugin wrote (mode 000).
// Anything that does not look like one stays.
func removeRuns(traces []string, parent string) error {
	var errs []error
	for _, trace := range traces {
		dir, ok := strings.CutSuffix(trace, filepath.Join(string(filepath.Separator), "out", "trace.jsonl"))
		info, err := os.Lstat(dir)
		if !ok || err != nil || !info.IsDir() || filepath.Dir(dir) != parent || !strings.HasPrefix(filepath.Base(dir), "e-") {
			errs = append(errs, fmt.Errorf("left in place, not a run directory: %s", trace))
			continue
		}
		// RemoveAll reports what these could not open up.
		_ = os.Chmod(dir, 0o700)
		_ = os.Chmod(filepath.Join(dir, "sealed"), 0o700)
		errs = append(errs, os.RemoveAll(dir))
	}
	return errors.Join(errs...)
}

// stopDaemons stops daemons that are still up and waits for them to exit, so
// that none writes into a directory being deleted. Each run has its own home
// and so its own daemon. They all run the binary in bin, a path nothing else
// uses.
func stopDaemons(bin string) error {
	pattern := filepath.Join(bin, "gortex")
	for range 50 {
		out, err := exec.Command("pkill", "-f", pattern).CombinedOutput()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil // nothing matched
		}
		if err != nil {
			return fmt.Errorf("stop daemons: %w: %s", err, bytes.TrimSpace(out))
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("stop daemons: still running after 5 s")
}
