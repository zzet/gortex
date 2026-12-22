package lsp

import (
	"encoding/json"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// scriptImportDirs returns the directories (slash-separated, relative to the
// repo root, sorted) that a Python script puts on its own import path by
// being run as a script: a file in gen/draw doing `from shapes import svg`
// with gen/draw/shapes.py beside it. Python adds the script's directory to
// sys.path, and pyright resolves such an import next to the importing file,
// but ty searches only its configured roots, so without these directories
// every call through such an import stays unconfirmed under ty.
//
// The evidence is the graph's own: a per-name import edge (`from m import f`,
// absolute) that the resolver landed on a definition beside the importing
// file, in m.py, m.pyi or the package directory m/, where m is the first
// segment of a module one of the file's import nodes names. Relative imports
// never qualify: they emit no per-name edge to a definition, and their
// import nodes alone cannot be told from absolute ones. The repo root never
// qualifies (every server already searches it).
//
// Extra search paths are workspace-wide and searched before the standard
// library, first-party roots and site-packages, so a qualifying directory
// is dropped when adding it could rebind an import anywhere else in the
// repo: when one of its modules is named like a standard-library module,
// like a top-level module of the repo root or of src/, or like a module of
// another qualifying directory, and some file in the repo imports that
// name; or when a file outside the directory imports one of its module
// names and the resolver bound that import to a third-party module
// (external:: or module::pypi:). A file in the directory itself does not
// count: run as a script it already imports its sibling, and the resolver
// files such a statement-level import under pypi. Dropping leaves those
// imports as unresolved as they were; keeping them could bind them to the
// wrong file.
//
// nodes are the repo's Python nodes (file and import nodes are read);
// importEdges are the out-edges of its Python file nodes.
func scriptImportDirs(nodes []*graph.Node, importEdges []*graph.Edge) []string {
	slash := func(p string) string { return path.Clean(strings.ReplaceAll(p, "\\", "/")) }
	modules := map[string]map[string]bool{} // dir -> module / package names in it
	addModule := func(dir, name string) {
		if modules[dir] == nil {
			modules[dir] = map[string]bool{}
		}
		modules[dir][name] = true
	}
	fileByID := map[string]string{}          // file node ID -> repo-relative path
	importsOf := map[string][]pyImportStmt{} // file path -> its absolute imports
	imported := map[string]bool{}            // top module names any file imports
	prefix := ""
	for _, n := range nodes {
		if n == nil {
			continue
		}
		rel := slash(nodeRelPath(n))
		switch n.Kind {
		case graph.KindFile:
			ext := path.Ext(rel)
			if ext != ".py" && ext != ".pyi" {
				continue
			}
			fileByID[n.ID] = rel
			if n.RepoPrefix != "" {
				prefix = n.RepoPrefix + "/"
			}
			dir, base := path.Split(rel)
			dir = strings.TrimSuffix(dir, "/")
			if stem := strings.TrimSuffix(base, ext); stem != "__init__" {
				addModule(dir, stem)
			}
			// Every ancestor directory holds this file's top package.
			for dir != "" {
				parent, pkg := path.Split(dir)
				parent = strings.TrimSuffix(parent, "/")
				addModule(parent, pkg)
				dir = parent
			}
		case graph.KindImport:
			mod := importModulePath(n)
			if mod == "" || strings.HasPrefix(mod, ".") {
				continue
			}
			top, _, _ := strings.Cut(mod, ".")
			importsOf[rel] = append(importsOf[rel], pyImportStmt{line: n.StartLine, top: top})
			imported[top] = true
		}
	}

	candidates := map[string]bool{}
	thirdParty := map[string]map[string]bool{} // top module name -> dirs of files importing it as third-party
	for _, e := range importEdges {
		if e == nil || e.Kind != graph.EdgeImports {
			continue
		}
		from, ok := fileByID[e.From]
		if !ok {
			continue
		}
		dir := path.Dir(from)
		if top := thirdPartyImportTop(e.To); top != "" {
			if thirdParty[top] == nil {
				thirdParty[top] = map[string]bool{}
			}
			thirdParty[top][dir] = true
			continue
		}
		if dir == "." || candidates[dir] {
			continue
		}
		// A per-name edge lands on `<prefix><path>::<name>`; module stubs
		// (external::, module::, unresolved::) carry no prefix and no path.
		target, _, ok := strings.Cut(strings.TrimPrefix(e.To, prefix), "::")
		if !ok || !strings.HasPrefix(e.To, prefix) || strings.Contains(target, ":") {
			continue
		}
		target = slash(target)
		if target == from || !strings.HasPrefix(target, dir+"/") {
			continue
		}
		seg, _, _ := strings.Cut(strings.TrimPrefix(target, dir+"/"), "/")
		seg = strings.TrimSuffix(strings.TrimSuffix(seg, ".pyi"), ".py")
		if modules[dir][seg] && statementImports(importsOf[from], e.Line, seg) {
			candidates[dir] = true
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	owners := map[string]int{} // module name -> number of candidate dirs defining it
	for dir := range candidates {
		for name := range modules[dir] {
			owners[name]++
		}
	}
	firstParty := func(name string) bool {
		return modules[""][name] || modules["src"][name]
	}
	importedElsewhereAsThirdParty := func(name, dir string) bool {
		for d := range thirdParty[name] {
			if d != dir {
				return true
			}
		}
		return false
	}
	var dirs []string
	for dir := range candidates {
		clash := false
		for name := range modules[dir] {
			if imported[name] && (pythonStdlibModule[name] || owners[name] > 1 || firstParty(name)) ||
				importedElsewhereAsThirdParty(name, dir) {
				clash = true
				break
			}
		}
		if !clash {
			dirs = append(dirs, dir)
		}
	}
	sort.Strings(dirs)
	return dirs
}

// thirdPartyImportTop returns the top module name of an import edge target
// the resolver bound to a third-party module: `module::pypi:<top>` after
// module attribution, or `external::<dotted.module>` when attribution left
// it alone. Relative and file-path stems (a leading dot, a slash) are not
// module names and give "".
func thirdPartyImportTop(to string) string {
	var mod string
	switch {
	case strings.HasPrefix(to, "module::pypi:"):
		mod = strings.TrimPrefix(to, "module::pypi:")
	case strings.HasPrefix(to, "external::"):
		mod = strings.TrimPrefix(to, "external::")
	default:
		return ""
	}
	if mod == "" || strings.HasPrefix(mod, ".") || strings.ContainsAny(mod, "/:") {
		return ""
	}
	top, _, _ := strings.Cut(mod, ".")
	return top
}

// pyImportStmt is one absolute import statement of a file: the line its
// import node starts on and the top segment of the module it names.
type pyImportStmt struct {
	line int
	top  string
}

// statementImports reports whether the import statement holding a per-name
// edge at line names top as its module. The statement is the import node
// that starts last at or before the edge (a name in a parenthesised
// `from m import (...)` sits below its module). Tying the edge to its own
// statement matters in a package file that has both `from pkg.b import f`
// and a relative `from . import b`, whose import node reads `b`.
func statementImports(stmts []pyImportStmt, line int, top string) bool {
	start := -1
	for _, s := range stmts {
		if s.line <= line && s.line > start {
			start = s.line
		}
	}
	for _, s := range stmts {
		if s.line == start && s.top == top {
			return true
		}
	}
	return false
}

// importModulePath is the dotted module an import node names. The Python
// extractor keeps it in Meta["path"] and as the node ID suffix; the suffix
// is read when a light store scan left Meta undecoded.
func importModulePath(n *graph.Node) string {
	if p, ok := n.Meta["path"].(string); ok && p != "" {
		return p
	}
	if _, mod, ok := strings.Cut(n.ID, "::import::"); ok {
		return mod
	}
	return ""
}

// tyExtraPathsInitOptions merges dirs (absolute paths) into ty's
// initializationOptions as inline configuration,
// `{"configuration": {"environment": {"extra-paths": [...]}}}`. ty reads the
// inline configuration once at initialize and combines it with the
// project's own ty.toml / [tool.ty]: a list from the project keeps its
// entries and its precedence, and these directories are searched after
// them. base is the spec's (or an operator override's) options, kept as-is
// apart from the merged list.
func tyExtraPathsInitOptions(base json.RawMessage, dirs []string) json.RawMessage {
	if len(dirs) == 0 {
		return base
	}
	opts := map[string]any{}
	if len(base) > 0 && json.Unmarshal(base, &opts) != nil {
		return base // not an object: leave an operator's options alone
	}
	cfg, _ := opts["configuration"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	env, _ := cfg["environment"].(map[string]any)
	if env == nil {
		env = map[string]any{}
	}
	var paths []any
	seen := map[string]bool{}
	if existing, ok := env["extra-paths"].([]any); ok {
		for _, p := range existing {
			if s, ok := p.(string); ok {
				seen[s] = true
			}
			paths = append(paths, p)
		}
	}
	for _, d := range dirs {
		if !seen[d] {
			paths = append(paths, d)
		}
	}
	env["extra-paths"] = paths
	cfg["environment"] = env
	opts["configuration"] = cfg
	out, err := json.Marshal(opts)
	if err != nil {
		return base
	}
	return out
}

// pythonStdlibModule holds the public top-level standard-library module
// names (CPython 3.14 sys.stdlib_module_names without the private `_`
// modules, plus the modules 3.13 removed, which older interpreters and
// scripts still import). An extra search path holding a module of one of
// these names would shadow the standard library for the whole workspace.
var pythonStdlibModule = func() map[string]bool {
	names := []string{
		"abc", "annotationlib", "antigravity", "argparse", "array", "ast", "asyncio", "atexit", "base64",
		"bdb", "binascii", "bisect", "builtins", "bz2", "cProfile", "calendar", "cmath", "cmd", "code",
		"codecs", "codeop", "collections", "colorsys", "compileall", "compression", "concurrent",
		"configparser", "contextlib", "contextvars", "copy", "copyreg", "csv", "ctypes", "curses",
		"dataclasses", "datetime", "dbm", "decimal", "difflib", "dis", "doctest", "email", "encodings",
		"ensurepip", "enum", "errno", "faulthandler", "fcntl", "filecmp", "fileinput", "fnmatch",
		"fractions", "ftplib", "functools", "gc", "genericpath", "getopt", "getpass", "gettext", "glob",
		"graphlib", "grp", "gzip", "hashlib", "heapq", "hmac", "html", "http", "idlelib", "imaplib",
		"importlib", "inspect", "io", "ipaddress", "itertools", "json", "keyword", "linecache", "locale",
		"logging", "lzma", "mailbox", "marshal", "math", "mimetypes", "mmap", "modulefinder", "msvcrt",
		"multiprocessing", "netrc", "nt", "ntpath", "nturl2path", "numbers", "opcode", "operator",
		"optparse", "os", "pathlib", "pdb", "pickle", "pickletools", "pkgutil", "platform", "plistlib",
		"poplib", "posix", "posixpath", "pprint", "profile", "pstats", "pty", "pwd", "py_compile",
		"pyclbr", "pydoc", "pydoc_data", "pyexpat", "queue", "quopri", "random", "re", "readline",
		"reprlib", "resource", "rlcompleter", "runpy", "sched", "secrets", "select", "selectors",
		"shelve", "shlex", "shutil", "signal", "site", "smtplib", "socket", "socketserver", "sqlite3",
		"sre_compile", "sre_constants", "sre_parse", "ssl", "stat", "statistics", "string",
		"stringprep", "struct", "subprocess", "symtable", "sys", "sysconfig", "syslog", "tabnanny",
		"tarfile", "tempfile", "termios", "textwrap", "this", "threading", "time", "timeit", "tkinter",
		"token", "tokenize", "tomllib", "trace", "traceback", "tracemalloc", "tty", "turtle",
		"turtledemo", "types", "typing", "unicodedata", "unittest", "urllib", "uuid", "venv", "warnings",
		"wave", "weakref", "webbrowser", "winreg", "winsound", "wsgiref", "xml", "xmlrpc", "zipapp",
		"zipfile", "zipimport", "zlib", "zoneinfo",
		// Removed in 3.13 (PEP 594, distutils, imp, lib2to3).
		"aifc", "asynchat", "asyncore", "audioop", "cgi", "cgitb", "chunk", "crypt", "distutils",
		"imghdr", "imp", "lib2to3", "mailcap", "msilib", "nis", "nntplib", "ossaudiodev", "pipes",
		"smtpd", "sndhdr", "spwd", "sunau", "telnetlib", "uu", "xdrlib",
	}
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}()

// pendingSearchPaths returns the script-import directories the next
// initialize sends, or nil when the spec does not take them or the
// provider attaches to a server it did not start (passive connect).
func (p *Provider) pendingSearchPaths() []string {
	if p.spec == nil || p.spec.ScriptSearchPathOptions == nil || p.connect != nil {
		return nil
	}
	p.searchPathMu.Lock()
	defer p.searchPathMu.Unlock()
	return p.searchPaths
}

// applyScriptSearchPaths derives the repo's script-import directories from
// the graph and stages them for initialize. The server reads them only at
// initialize (ty has no didChangeConfiguration handler), and the router
// starts the server before the pass, so a live client that was initialized
// with a different set is restarted once here, before the pass sends any
// request. Unchanged sets cost one store read and no restart.
func (p *Provider) applyScriptSearchPaths(g graph.Store, repoPrefix, absRoot string) {
	if p.spec == nil || p.spec.ScriptSearchPathOptions == nil || p.connect != nil {
		return
	}
	nodes := g.GetRepoNodesByLanguage(repoPrefix, "python")
	var fileIDs []string
	for _, n := range nodes {
		if n != nil && n.Kind == graph.KindFile {
			fileIDs = append(fileIDs, n.ID)
		}
	}
	var importEdges []*graph.Edge
	for _, edges := range g.GetOutEdgesByNodeIDs(fileIDs) {
		for _, e := range edges {
			if e.Kind == graph.EdgeImports {
				importEdges = append(importEdges, e)
			}
		}
	}
	var dirs []string
	for _, d := range scriptImportDirs(nodes, importEdges) {
		dirs = append(dirs, filepath.Join(absRoot, filepath.FromSlash(d)))
	}
	p.searchPathMu.Lock()
	changed := !slices.Equal(dirs, p.clientSearchPaths)
	p.searchPaths = dirs
	remember := p.rememberSearchPaths
	p.searchPathMu.Unlock()
	if remember != nil {
		remember(dirs)
	}
	if !changed || p.Client() == nil {
		return
	}
	if p.logger != nil {
		p.logger.Info("LSP enrich: restarting server with script import search paths",
			zap.String("provider", p.Name()),
			zap.String("repo_prefix", repoPrefix),
			zap.Int("dirs", len(dirs)))
	}
	p.resetForReconnect()
}
