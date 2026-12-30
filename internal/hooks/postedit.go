package hooks

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/modfile"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/goarity"
)

// postEditBudget bounds everything postEdit does. Past it the hook says
// nothing: a partial list would read as a complete one. Tests widen it.
var postEditBudget = 300 * time.Millisecond

const (
	// postEditMaxFileBytes skips sources too large to parse in that budget.
	postEditMaxFileBytes = 1 << 20
	postEditMaxSites     = 10
)

// nativeEditOutsideGo reports a native edit postEdit has nothing to say about.
func nativeEditOutsideGo(input postHookInput) bool {
	switch input.ToolName {
	case "Edit", "Write", "MultiEdit":
		return filepath.Ext(mapString(input.ToolInput, "file_path")) != ".go"
	}
	return false
}

// symbolCallersFn and readCallerFn are seams tests stub.
var (
	symbolCallersFn = symbolCallersViaDaemon
	readCallerFn    = readGoSource
)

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
		callee := goarity.Callee{Func: c.Func, Package: c.Package, ImportPath: importPath, Constructors: c.Constructors}
		var sites []string
		for _, caller := range callers.Files {
			if caller.Symbol != symbols[i] {
				continue
			}
			if time.Now().After(deadline) {
				return ""
			}
			for _, call := range callsIn(caller, callee, goarity.Source{Name: file, Text: after}) {
				if call.Unclear || c.New.Accepts(call) {
					continue
				}
				passes := strconv.Itoa(call.Args)
				if call.Spread {
					passes = "a spread"
				}
				sites = append(sites, fmt.Sprintf("%s:%d (passes %s)",
					hookLabel(displayPath(input.CWD, caller.Path)), call.Line, passes))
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
	// The last file may have been the slow one.
	if time.Now().After(deadline) {
		return ""
	}
	return b.String()
}

// callsIn returns the calls to callee in one calling file as it is on disk.
//
// A function call is identified by its package. A method call names no type,
// and the graph knows its receiver only by a bare type name, which another
// package may share. So it counts when the file itself shows the receiver's
// type, or when a language server resolved it: then its line must hold no
// other call of that name, and the file must not be the one this edit shifted.
//
// Either kind counts only when some build includes both files. A platform's
// own variant of a function leaves the other platforms' callers alone.
func callsIn(caller daemon.CallingFile, callee goarity.Callee, edited goarity.Source) []goarity.Call {
	src, ok := readCallerFn(caller.Path)
	if !ok {
		return nil
	}
	beside := sameDir(caller.Path, edited.Name)
	calls, err := goarity.Calls(src, callee, beside)
	if err != nil || len(calls) == 0 || !goarity.BuildTogether(edited, goarity.Source{Name: caller.Path, Text: src}) {
		return nil
	}
	if callee.Receiver == "" {
		return calls
	}
	onLine := make(map[int]int)
	for _, call := range calls {
		onLine[call.Line]++
	}
	shifted := beside && filepath.Base(caller.Path) == filepath.Base(edited.Name)
	return slices.DeleteFunc(calls, func(call goarity.Call) bool {
		verified := !shifted && call.OnValue && onLine[call.Line] == 1 &&
			slices.Contains(caller.Verified, call.Line)
		return !call.Typed && !verified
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
