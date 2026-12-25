package hooks

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/modfile"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/goarity"
)

const (
	// postEditBudget bounds everything postEdit does. Past it the hook says
	// nothing: a partial list would read as a complete one.
	postEditBudget = 300 * time.Millisecond
	// postEditMaxFileBytes skips sources too large to parse in that budget.
	postEditMaxFileBytes = 1 << 20
	postEditMaxSites     = 10
)

// symbolCallersFn is the seam tests stub.
var symbolCallersFn = symbolCallersViaDaemon

// postEdit names the calls an edit broke by changing how many arguments a Go
// function takes.
//
// The two versions of the file are compared here rather than against the
// graph, whose stored signature may be from before or after the edit depending
// on when the watcher ran. The graph supplies which files call the function,
// and those are re-read so a call the agent already updated is not reported.
func postEdit(input postHookInput) string {
	deadline := time.Now().Add(postEditBudget)
	file := mapString(input.ToolInput, "file_path")
	if filepath.Ext(file) != ".go" {
		return ""
	}
	if !filepath.IsAbs(file) {
		if !filepath.IsAbs(input.CWD) {
			return ""
		}
		file = filepath.Join(input.CWD, file)
	}
	after, ok := readGoSource(file)
	if !ok {
		return ""
	}
	before, ok := sourceBeforeEdit(input, string(after))
	if !ok || len(before) > postEditMaxFileBytes {
		return ""
	}
	changes, err := goarity.Changes([]byte(before), after)
	if err != nil || len(changes) == 0 {
		return ""
	}

	symbols := make([]daemon.CalledSymbol, len(changes))
	for i, c := range changes {
		symbols[i] = daemon.CalledSymbol{Receiver: c.Receiver, Name: c.Name}
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return ""
	}
	callers, ok := symbolCallersFn(file, symbols, remaining)
	if !ok || !callers.Answered {
		return ""
	}

	importPath := goImportPath(filepath.Dir(file))
	var b strings.Builder
	for i, c := range changes {
		callee := goarity.Callee{Func: c.Func, Package: c.Package, ImportPath: importPath}
		var sites []string
		for _, caller := range callers.Files {
			if caller.Symbol != symbols[i] {
				continue
			}
			if time.Now().After(deadline) {
				return ""
			}
			for _, call := range callsIn(caller, callee, file) {
				if call.Unclear || c.New.Accepts(call) {
					continue
				}
				sites = append(sites, fmt.Sprintf("%s:%d (passes %d)",
					hookLabel(displayPath(input.CWD, caller.Path)), call.Line, call.Args))
			}
		}
		if len(sites) == 0 {
			continue
		}
		subject := "1 call doesn't match"
		if len(sites) > 1 {
			subject = fmt.Sprintf("%d calls don't match", len(sites))
		}
		more := ""
		if extra := len(sites) - postEditMaxSites; extra > 0 {
			sites, more = sites[:postEditMaxSites], fmt.Sprintf(", and %d more", extra)
		}
		fmt.Fprintf(&b, "[Gortex] %s now takes %s; %s: %s%s\n",
			hookLabel(c.String()), c.New, subject, strings.Join(sites, ", "), more)
	}
	return b.String()
}

// callsIn returns the calls to callee in one calling file as it is on disk.
//
// A function call is identified by its package. A method call is not, so it is
// tied to the lines the graph resolved: either the file still has as many
// calls of that name as the graph recorded, or, in a file this edit did not
// shift, the call sits on a recorded line.
func callsIn(caller daemon.CallingFile, callee goarity.Callee, edited string) []goarity.Call {
	src, ok := readGoSource(caller.Path)
	if !ok {
		return nil
	}
	calls, err := goarity.Calls(src, callee, sameDir(caller.Path, edited))
	if err != nil || callee.Receiver == "" {
		return calls
	}
	lines := make(map[int]bool)
	for _, call := range calls {
		lines[call.Line] = true
	}
	if len(lines) == len(caller.Lines) {
		return calls
	}
	if filepath.Base(caller.Path) == filepath.Base(edited) && sameDir(caller.Path, edited) {
		return nil
	}
	return slices.DeleteFunc(calls, func(call goarity.Call) bool {
		return !slices.Contains(caller.Lines, call.Line)
	})
}

// sameDir compares directories by identity: the daemon may spell a path with
// its symlinks resolved where the host did not.
func sameDir(a, b string) bool {
	dirA, dirB := filepath.Dir(a), filepath.Dir(b)
	if dirA == dirB {
		return true
	}
	infoA, errA := os.Stat(dirA)
	infoB, errB := os.Stat(dirB)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}

func readGoSource(file string) ([]byte, bool) {
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() > postEditMaxFileBytes {
		return nil, false
	}
	src, err := os.ReadFile(file)
	return src, err == nil
}

// sourceBeforeEdit recovers the file as it was before the tool ran.
//
// Claude Code sends it as originalFile, though not always. Without it an edit
// is undone from its own arguments, which is only safe when each replacement
// text occurs exactly once. A Write names no earlier text, so it has no such
// fallback.
func sourceBeforeEdit(input postHookInput, after string) (string, bool) {
	if response, ok := input.ToolResponse.(map[string]any); ok {
		if original, ok := response["originalFile"].(string); ok {
			return original, true
		}
	}
	var edits []any
	switch input.ToolName {
	case "Edit":
		edits = []any{input.ToolInput}
	case "MultiEdit":
		edits, _ = input.ToolInput["edits"].([]any)
	}
	if len(edits) == 0 {
		return "", false
	}
	before := after
	for _, raw := range slices.Backward(edits) {
		edit, _ := raw.(map[string]any)
		oldText, hasOld := edit["old_string"].(string)
		newText, _ := edit["new_string"].(string)
		if !hasOld || newText == "" || strings.Count(before, newText) != 1 {
			return "", false
		}
		before = strings.Replace(before, newText, oldText, 1)
	}
	return before, true
}

// goImportPath returns the import path of the package in dir, or "" when no
// go.mod above it names a module.
func goImportPath(dir string) string {
	for root := dir; ; {
		if data, err := os.ReadFile(filepath.Join(root, "go.mod")); err == nil {
			module := modfile.ModulePath(data)
			rel, relErr := filepath.Rel(root, dir)
			if module == "" || relErr != nil {
				return ""
			}
			return path.Join(module, filepath.ToSlash(rel))
		}
		parent := filepath.Dir(root)
		if parent == root {
			return ""
		}
		root = parent
	}
}

// displayPath shortens file to be relative to cwd when it lies under it.
func displayPath(cwd, file string) string {
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil && !hasPathPrefix(file, cwd) {
		cwd = resolved
	}
	if rel, err := filepath.Rel(cwd, file); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return file
}
