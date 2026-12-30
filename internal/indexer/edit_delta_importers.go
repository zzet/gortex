package indexer

import (
	"bytes"
	"context"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

// Which importers of a saved file a new name can move.
//
// An unchanged file binds what a save introduces in two ways: it spells a name
// the save added, or it spells a declaration of the saved file that leads
// there (`Old()`, which now returns the new type). So the importers to derive
// again are the ones whose text has one of these names (editDeltaReachedNames).
// Reading a file is enough to tell; nothing is parsed.
//
// A file that passes names on is followed: an importer of `export * from './a'`
// never names a.ts, and one of `export { fresh as nice } from './a'` never
// spells fresh.
//
// Where a name can be reached without being spelled, every importer is taken,
// as before: a language whose rules are not known here (importerNameLanguage),
// a default or CommonJS export, whose importers choose the name themselves, and
// a name that is not a plain ASCII identifier.

// importerNameLanguage is the group of languages p belongs to among those whose
// files name what they bind to. "" is any other language.
func importerNameLanguage(p string) string {
	switch strings.ToLower(path.Ext(p)) {
	case ".go":
		return "go"
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		return "js"
	case ".py", ".pyi":
		return "python"
	}
	return ""
}

// editDeltaImporters plans the importers one delta derives again (collect).
type editDeltaImporters struct {
	b       *SparseGenerationBuilder
	req     BuildRequest
	current graph.Store
	// goPackage lists the Go files of a directory. An import binds to one file
	// of the package, whichever the resolver saw first, so the importers of a
	// package are those of all its files.
	goPackage func(dir string) []string

	text map[string][]byte // by graph path; nil is a file that does not read
	read int               // how many files were read to decide
}

// collect adds to out the importers that importable, the saved files that
// introduce an importable name (graph paths), can move.
func (c *editDeltaImporters) collect(ctx context.Context, importable []string, out map[string]struct{}) error {
	if len(importable) == 0 {
		return nil
	}
	c.text = make(map[string][]byte)
	below := c.req.Base.GetFileNodesByPaths(importable)
	for _, saved := range importable {
		if err := ctx.Err(); err != nil {
			return err
		}
		language := importerNameLanguage(saved)
		names, spelled := map[string]struct{}(nil), false
		if language != "" {
			var err error
			if names, spelled, err = c.reachedNames(ctx, saved, language, below[saved]); err != nil {
				return err
			}
		}
		if !spelled {
			if err := c.b.collectDependents(ctx, c.req, []string{saved}, out); err != nil {
				return err
			}
			continue
		}
		if err := c.collectSpelling(ctx, saved, language, names, out); err != nil {
			return err
		}
	}
	return nil
}

// collectSpelling adds the importers of saved that spell one of names, and
// those of the files that pass one on.
func (c *editDeltaImporters) collectSpelling(ctx context.Context, saved, language string, names map[string]struct{}, out map[string]struct{}) error {
	type step struct {
		file  string
		names map[string]struct{} // nil: every importer
	}
	seen := map[string]struct{}{saved: {}}
	for queue := []step{{saved, names}}; len(queue) > 0; queue = queue[1:] {
		at := queue[0]
		sources := []string{at.file}
		if language == "go" {
			sources = append(sources, c.goPackage(path.Dir(at.file))...)
		}
		importers := make(map[string]struct{})
		if err := c.b.collectDependents(ctx, c.req, sources, importers); err != nil {
			return err
		}
		ordered := make([]string, 0, len(importers))
		for file := range importers {
			ordered = append(ordered, file)
		}
		sort.Strings(ordered)
		ordered = slices.DeleteFunc(ordered, func(file string) bool {
			_, done := seen[file]
			// Only the files beside a Go test file can import its names: the
			// package's external tests.
			return done || strings.HasSuffix(at.file, "_test.go") && path.Dir(file) != path.Dir(at.file)
		})
		if at.names != nil {
			c.readAhead(ctx, language, ordered)
		}
		for _, file := range ordered {
			if err := ctx.Err(); err != nil {
				return err
			}
			if importerNameLanguage(file) != language || at.names == nil {
				seen[file] = struct{}{}
				out[file] = struct{}{}
				continue
			}
			src := c.source(file)
			wildcard := passesEverythingOn(src, language)
			if src != nil && !wildcard && !spellsAny(src, at.names) {
				// Not seen: another file on the way may pass the name on
				// under a name this one spells.
				continue
			}
			seen[file] = struct{}{}
			out[file] = struct{}{}
			if language == "go" {
				continue // an import does not reach through another package
			}
			passed, chosen := renamedNames(src, at.names)
			if chosen {
				passed = nil
			}
			queue = append(queue, step{file, passed})
		}
	}
	return nil
}

// importerReaders is how many importers are read at a time. A popular package
// has a thousand, and one save waits for all of them.
const importerReaders = 8

// readAhead reads the files of language among files that are not read yet.
func (c *editDeltaImporters) readAhead(ctx context.Context, language string, files []string) {
	var missing []string
	for _, file := range files {
		if _, known := c.text[file]; !known && importerNameLanguage(file) == language {
			missing = append(missing, file)
		}
	}
	texts := make([][]byte, len(missing))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(importerReaders, len(missing)) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(missing) && ctx.Err() == nil; i = int(next.Add(1)) - 1 {
				texts[i] = c.readText(missing[i])
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return // the caller stops too; what was not read must not look unreadable
	}
	for i, file := range missing {
		c.text[file] = texts[i]
	}
	c.read += len(missing)
}

// source returns the text of the file at graphPath, nil when it does not read.
func (c *editDeltaImporters) source(graphPath string) []byte {
	src, known := c.text[graphPath]
	if !known {
		src = c.readText(graphPath)
		c.text[graphPath] = src
		c.read++
	}
	return src
}

// readText reads the file at graphPath. Its bytes decide the plan, so the
// build's proof has them.
func (c *editDeltaImporters) readText(graphPath string) []byte {
	rel, owned := builderRelPath(c.req.RepoPrefix, graphPath)
	if !owned {
		return nil
	}
	var src []byte
	reader, _, err := c.req.Target.Open(rel)
	if err == nil {
		src, err = io.ReadAll(reader)
		_ = reader.Close()
	}
	if proof := c.req.contentProof; proof.active() {
		proof.recordRead(proof.abs(rel), src, err)
	}
	if err != nil {
		return nil
	}
	return src // io.ReadAll never returns nil
}

var (
	plainIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// renamedAs matches the `fresh as nice` of an import or export list.
	renamedAs = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\s+as\s+([A-Za-z_][A-Za-z0-9_]*)`)
	// defaultExport matches the start of an export its importers name freely.
	defaultExport = regexp.MustCompile(`\bexport\s+default\b|\bexport\s*=|\bexports\b`)
)

// reachedNames returns the names through which another file can reach what the
// save of the file at saved introduced: the names it adds, removes or declares
// differently, and those of its declarations that mention one. spelled is
// false when an importer need not spell any of them.
func (c *editDeltaImporters) reachedNames(ctx context.Context, saved, language string, below []*graph.Node) (names map[string]struct{}, spelled bool, err error) {
	src := c.source(saved)
	if src == nil {
		return nil, false, nil
	}
	now := c.current.GetFileNodes(saved)
	before, after := semanticShapeNodes(below), semanticShapeNodes(now)
	beforeAdj, err := builderLoadSymbolShapeAdjacency(ctx, c.req.Base, before, below)
	if err != nil {
		return nil, false, err
	}
	names = movedDeclarations(before, after, beforeAdj, loadSymbolShapeAdjacency(c.current, after, now))
	if len(names) == 0 {
		return nil, false, nil // the file was planned for something else
	}
	addMentioning(names, after, src, language)
	names, chosen := renamedNames(src, names)
	if chosen {
		return nil, false, nil
	}
	for name := range names {
		if !plainIdentifier.MatchString(name) {
			return nil, false, nil
		}
	}
	return names, true, nil
}

// movedDeclarations returns the bare names of the declarations that only one
// side has, or that the two sides declare differently.
func movedDeclarations(before, after []*graph.Node, beforeAdj, afterAdj symbolShapeAdjacency) map[string]struct{} {
	describe := func(nodes []*graph.Node, adj symbolShapeAdjacency) map[string]string {
		out := make(map[string]string, len(nodes))
		for _, n := range nodes {
			key := string(n.Kind) + "\x00" + stringMeta(n.Meta, "receiver") + "\x00" + n.Name
			out[key] += symbolShapeFromAdjacency(n, adj) + "\x00" + stringMeta(n.Meta, "field_type") + "\x00"
			if !hasHeaderSignature(n) {
				// The declaration of a type or a variable. It can run into the
				// next one, which at worst names a declaration too many.
				out[key] += stringMeta(n.Meta, "search_signature") + "\n"
			}
		}
		return out
	}
	old, now := describe(before, beforeAdj), describe(after, afterAdj)
	names := make(map[string]struct{})
	add := func(key string) {
		names[bareDeclarationName(key[strings.LastIndexByte(key, 0)+1:])] = struct{}{}
	}
	for key, shape := range now {
		if was, kept := old[key]; !kept || was != shape {
			add(key)
		}
	}
	for key := range old {
		if _, kept := now[key]; !kept {
			add(key)
		}
	}
	return names
}

func bareDeclarationName(name string) string {
	return name[strings.LastIndexByte(name, '.')+1:]
}

// addMentioning adds the declarations of the file that mention one of names,
// until none is left: a caller elsewhere can reach the name through them
// without spelling it.
func addMentioning(names map[string]struct{}, declarations []*graph.Node, src []byte, language string) {
	lines := strings.SplitAfter(string(src), "\n")
	type declaration struct {
		name string
		text []byte
	}
	var rest []declaration
	for _, n := range declarations {
		rest = append(rest, declaration{bareDeclarationName(n.Name), []byte(outwardText(n, declarations, lines, language))})
	}
	for grown := true; grown; {
		grown = false
		rest = slices.DeleteFunc(rest, func(d declaration) bool {
			if _, known := names[d.name]; known {
				return true
			}
			if !spellsAny(d.text, names) {
				return false
			}
			names[d.name], grown = struct{}{}, true
			return true
		})
	}
}

// outwardText is the part of a declaration its users can depend on. A Go
// function states its types in its signature; elsewhere they can come from the
// body. A type's methods and fields are reached under their own names, so
// their lines are left out of it, except an embedded field, whose members
// become the type's.
func outwardText(n *graph.Node, declarations []*graph.Node, lines []string, language string) string {
	if language == "go" && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
		return stringMeta(n.Meta, "signature")
	}
	first, last := max(n.StartLine, 1), min(max(n.EndLine, n.StartLine), len(lines))
	if first > last {
		return ""
	}
	own := slices.Clone(lines[first-1 : last])
	if n.Kind == graph.KindType || n.Kind == graph.KindInterface {
		for _, member := range declarations {
			if stringMeta(member.Meta, "receiver") != n.Name || member.StartLine <= first {
				continue
			}
			if member.Kind == graph.KindField && bareTypeName(strings.TrimLeft(stringMeta(member.Meta, "field_type"), "*")) == member.Name {
				continue
			}
			for line := member.StartLine; line <= max(member.EndLine, member.StartLine) && line <= last; line++ {
				own[line-first] = ""
			}
		}
	}
	return strings.Join(own, "")
}

// renamedNames returns names with those src gives one of them in an import or
// export list. chosen reports that src exports one so that the importers choose
// its name: as the default, or through CommonJS.
func renamedNames(src []byte, names map[string]struct{}) (out map[string]struct{}, chosen bool) {
	out = make(map[string]struct{}, len(names))
	for name := range names {
		out[name] = struct{}{}
	}
	for _, m := range renamedAs.FindAllSubmatch(src, -1) {
		if _, moved := names[string(m[1])]; !moved {
			continue
		}
		if string(m[2]) == "default" {
			return out, true
		}
		out[string(m[2])] = struct{}{}
	}
	for _, at := range defaultExport.FindAllIndex(src, -1) {
		// Up to the next blank line: `export default connect(\n  Fresh)`.
		statement := src[at[0]:]
		if end := blankLine.FindIndex(statement); end != nil {
			statement = statement[:end[0]]
		}
		if spellsAny(statement, out) {
			return out, true
		}
	}
	return out, false
}

var blankLine = regexp.MustCompile(`\n[ \t\r]*\n`)

// passesEverythingOn reports whether src hands on what it imports without
// spelling it: `export * from` in JavaScript and TypeScript, `import *` in
// Python. A JavaScript `import * as ns` does not, its users spell the name
// behind ns.
func passesEverythingOn(src []byte, language string) bool {
	keyword := map[string]string{"js": "export", "python": "import"}[language]
	for i := 0; keyword != ""; i++ {
		at := bytes.IndexByte(src[i:], '*')
		if at < 0 {
			return false
		}
		i += at
		if bytes.HasSuffix(bytes.TrimRight(src[:i], " \t\r\n"), []byte(keyword)) {
			return true
		}
	}
	return false
}

// spellsAny reports whether src has one of names as a whole word.
func spellsAny(src []byte, names map[string]struct{}) bool {
	word := func(at int) bool {
		if at < 0 || at >= len(src) {
			return false
		}
		c := src[at]
		return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	for name := range names {
		for from := 0; name != ""; {
			at := bytes.Index(src[from:], []byte(name))
			if at < 0 {
				break
			}
			at += from
			if !word(at-1) && !word(at+len(name)) {
				return true
			}
			from = at + 1
		}
	}
	return false
}
