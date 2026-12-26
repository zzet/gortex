package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

var (
	evalSwebenchScript string
	evalSwebenchPython string
)

var evalSwebenchCmd = &cobra.Command{
	Use:                "swebench [args...]",
	Short:              "Run the SWE-bench harness (eval/run_eval.py)",
	Long:               `Thin passthrough to the Python SWE-bench harness in eval/. All positional arguments and flags after -- are forwarded to run_eval.py unchanged.`,
	DisableFlagParsing: true,
	RunE:               runEvalSwebench,
}

func init() {
	evalSwebenchCmd.Flags().StringVar(&evalSwebenchScript, "script", "eval/run_eval.py", "path to the Python harness (repo-relative or absolute)")
	evalSwebenchCmd.Flags().StringVar(&evalSwebenchPython, "python", "", "python interpreter (default: $PYTHON or python3)")
	evalCmd.AddCommand(evalSwebenchCmd)
}

func parseEvalSwebenchArgs(args []string, defaultScript, defaultPython string) (script, python string, passthrough []string) {
	script = defaultScript
	python = defaultPython
	// Consume gortex's own options here and keep everything else for the
	// harness. Each option is dropped from the forwarded argv as it is
	// consumed: re-deriving the passthrough from the original args on every
	// match put an earlier `--script X` back on the forwarded argv whenever
	// `--python Y` matched later.
	passthrough = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, inline, hasInline := strings.Cut(a, "=")
		switch name {
		case "--script", "--python":
			value := ""
			switch {
			case hasInline:
				value = inline
			case i+1 < len(args):
				value = args[i+1]
				i++
			default:
				// Trailing option with no value: leave it for the harness
				// rather than swallowing it.
				passthrough = append(passthrough, a)
				continue
			}
			if name == "--script" {
				script = value
			} else {
				python = value
			}
		default:
			passthrough = append(passthrough, a)
		}
	}
	return script, python, passthrough
}

func runEvalSwebench(_ *cobra.Command, args []string) error {
	script, python, passthrough := parseEvalSwebenchArgs(args, evalSwebenchScript, evalSwebenchPython)

	if _, err := os.Stat(script); err != nil {
		abs, _ := filepath.Abs(script)
		return fmt.Errorf("SWE-bench harness not found at %s: %w", abs, err)
	}

	py := python
	if py == "" {
		py = os.Getenv("PYTHON")
	}
	if py == "" {
		py = "python3"
	}

	cmd := exec.Command(py, append([]string{script}, passthrough...)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
