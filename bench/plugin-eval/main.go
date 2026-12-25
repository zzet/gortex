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
)

const (
	evalsDir    = "bench/plugin-eval/evals"
	fixtureFile = "fixture.sh"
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
	defer func() {
		// A leftover must not turn a paid result into a failure.
		if err := errors.Join(stopDaemons(bin), os.RemoveAll(work)); err != nil {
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
	if err := checkFixture(ctx, bin, tmp); err != nil {
		return fmt.Errorf("fixture check, before any model call: %w", err)
	}
	fmt.Println("✓ plugin, cases and fixture are ready; no model was called")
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
	return errors.Join(runErr, summarize(os.Stdout, data, opts.threshold))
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

// checkFixture builds the fixture the way a run does and asks the real server
// who calls quote_total. A broken setup then stops here and not as a paid run
// that looks like a routing failure.
func checkFixture(ctx context.Context, bin, tmp string) error {
	home, workspace := filepath.Join(tmp, "check", "home"), filepath.Join(tmp, "check", "work")
	for _, dir := range []string{home, workspace} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	script, err := filepath.Abs(filepath.Join(evalsDir, fixtureFile))
	if err != nil {
		return err
	}
	run := func(name string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir, cmd.Stderr = workspace, os.Stderr
		cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + tmp, "TERM=dumb"}
		return cmd.Output()
	}
	if _, err := run("bash", script); err != nil {
		return err
	}
	out, err := run(filepath.Join(bin, "gortex"), "call", "relations", "--json",
		`{"operation":"callers","target":{"symbol":"`+quoteTotalID+`"}}`)
	if err != nil {
		return err
	}
	return checkCallers(out)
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
	return append(args, opts.extra...)
}

// result holds the documented fields of aggregate-result.json that the summary
// needs: https://code.claude.com/docs/en/plugin-evals#json-result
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
// ended on an error as 0, which reads like a plugin that did not work, so a
// case with such a run is "not scored" here, never a failure. It returns an
// error unless every case passed.
func summarize(w io.Writer, data []byte, threshold float64) error {
	var res result
	if err := json.Unmarshal(data, &res); err != nil {
		return fmt.Errorf("aggregate-result.json: %w", err)
	}
	var passed, failed, notScored int
	fmt.Fprintf(w, "\n%-24s %6s %6s %6s  %s\n", "CASE", "WITH", "W/OUT", "DELTA", "RESULT")
	for _, c := range res.Cases {
		with, without, delta, verdict := "-", "-", "-", ""
		reasons := runErrors(c.Arms.With)
		switch {
		case len(reasons) > 0:
			notScored++
			verdict = fmt.Sprintf("not scored: %d of %d runs ended on an error, first: %s", len(reasons), len(c.Arms.With), reasons[0])
		case c.Aggregates.Score == nil || len(c.Arms.With) == 0:
			notScored++
			verdict = "not scored: no completed run"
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

// stopDaemons stops daemons that are still up. Each run has its own home and
// so its own daemon. A daemon exits when that home is deleted, but an
// interrupted run can leave one behind. They all run the binary in bin, a path
// nothing else uses.
func stopDaemons(bin string) error {
	out, err := exec.Command("pkill", "-f", filepath.Join(bin, "gortex")).CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil // nothing matched
	}
	if err != nil {
		return fmt.Errorf("stop daemons: %w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}
