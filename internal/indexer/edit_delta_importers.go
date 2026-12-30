package indexer

import (
	"bytes"
	"context"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
)

// Which importers of a saved file a new name can move.
//
// An unchanged file binds what a save introduces in two ways: it spells a name
// the save added, or it spells something else the save made mean another
// declaration (`Old()`, which now returns the new type; `run`, which the file
// now re-exports from another module). So the importers to derive again are the
// ones whose text has one of these names (moved). Reading a file is enough to
// tell; nothing is parsed.
//
// A file that passes names on is followed: an importer of `export * from './a'`
// never names a.ts, and one of `export { fresh as nice } from './a'` never
// spells fresh.
//
// Where a name can be reached without being spelled, every importer is taken,
// as before: a language whose rules are not known here (importerNameLanguage),
// a default or CommonJS export, whose importers choose the name themselves, a
// wildcard whose module changed, and a name that is not a plain identifier.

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

// importReach is what of a file its importers can find moved.
type importReach struct {
	// every is set when they can use it under names that cannot be listed.
	every bool
	names map[string]struct{}
}

func (r importReach) empty() bool { return !r.every && len(r.names) == 0 }

// without returns the part of r that known does not have.
func (r importReach) without(known importReach) importReach {
	if known.every {
		return importReach{}
	}
	left := importReach{every: r.every, names: make(map[string]struct{})}
	for name := range r.names {
		if _, has := known.names[name]; !has {
			left.names[name] = struct{}{}
		}
	}
	return left
}

// with returns r and more together.
func (r importReach) with(more importReach) importReach {
	both := importReach{every: r.every || more.every, names: maps.Clone(more.names)}
	if both.names == nil {
		both.names = make(map[string]struct{}, len(r.names))
	}
	maps.Copy(both.names, r.names)
	return both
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

	// direct are the importers of the saved files, through those that get a
	// name from another importer.
	direct, through map[string]struct{}
	read            int // how many times a file was read to decide
	// everyone reports that a saved file's importers were all taken, because
	// the names they use it under cannot be listed.
	everyone bool
}

// collect finds the importers that importable, the saved files that introduce
// an importable name (graph paths), can move.
func (c *editDeltaImporters) collect(ctx context.Context, importable []string) error {
	c.direct, c.through = make(map[string]struct{}), make(map[string]struct{})
	if len(importable) == 0 {
		return nil
	}
	below := c.req.Base.GetFileNodesByPaths(importable)
	for _, saved := range importable {
		if err := ctx.Err(); err != nil {
			return err
		}
		language := importerNameLanguage(saved)
		importers, err := c.importersOf(ctx, saved, language)
		if err != nil {
			return err
		}
		if len(importers) == 0 && language != "js" {
			continue
		}
		moved := importReach{every: true}
		if language != "" {
			if moved, err = c.moved(ctx, saved, language, below[saved]); err != nil {
				return err
			}
		}
		if moved.empty() {
			continue
		}
		c.everyone = c.everyone || moved.every
		if err := c.follow(ctx, saved, language, importers, moved); err != nil {
			return err
		}
	}
	return nil
}

// importersOf lists the files that import file, for Go any file of its
// package, sorted.
func (c *editDeltaImporters) importersOf(ctx context.Context, file, language string) ([]string, error) {
	sources := []string{file}
	if language == "go" {
		sources = append(sources, c.goPackage(path.Dir(file))...)
	}
	importers := make(map[string]struct{})
	if err := c.b.collectDependents(ctx, c.req, sources, importers); err != nil {
		return nil, err
	}
	delete(importers, file)
	if strings.HasSuffix(file, "_test.go") {
		// Only the files beside a Go test file can import its names: the
		// package's external tests.
		maps.DeleteFunc(importers, func(importer string, _ struct{}) bool { return path.Dir(importer) != path.Dir(file) })
	}
	return slices.Sorted(maps.Keys(importers)), nil
}

// follow takes the importers of saved that spell what moved, and those of the
// files that pass it on. A file can get names on several ways, so it is
// followed again for the ones it did not have yet.
func (c *editDeltaImporters) follow(ctx context.Context, saved, language string, importers []string, moved importReach) error {
	type step struct {
		file      string
		importers []string // nil is not known yet
		reach     importReach
	}
	followed := map[string]importReach{saved: {every: true}}
	out := c.direct
	for queue := []step{{saved, importers, moved}}; len(queue) > 0; queue = queue[1:] {
		at := queue[0]
		if at.importers == nil {
			var err error
			if at.importers, err = c.importersOf(ctx, at.file, language); err != nil {
				return err
			}
		}
		if language == "js" {
			at.importers = c.withReExportersOf(at.file, at.importers, at.reach)
		}
		spelling, forwarding, err := c.sift(ctx, language, at.importers, at.reach)
		if err != nil {
			return err
		}
		for _, file := range spelling {
			out[file] = struct{}{}
		}
		for file, passed := range c.passedOn(language, at.file, forwarding, at.reach) {
			out[file] = struct{}{}
			fresh := passed.without(followed[file])
			if fresh.empty() {
				continue
			}
			followed[file] = followed[file].with(fresh)
			queue = append(queue, step{file: file, reach: fresh})
		}
		out = c.through
	}
	return nil
}

// sift returns the files that use what reach has, and those that may pass it
// on. A file that does not read, or of another language, counts as using it.
func (c *editDeltaImporters) sift(ctx context.Context, language string, files []string, reach importReach) (spelling, forwarding []string, err error) {
	var ask []string
	for _, file := range files {
		switch {
		case importerNameLanguage(file) != language:
			spelling = append(spelling, file)
		case reach.every:
			spelling, forwarding = append(spelling, file), append(forwarding, file)
		default:
			ask = append(ask, file)
		}
	}
	type answer struct{ spells, forwards bool }
	answers := make([]answer, len(ask))
	err = c.readEach(ctx, ask, func(i int, src []byte) {
		spells := src == nil || spellsAny(src, reach.names)
		answers[i] = answer{spells, spells || forwardsUnnamed(src, language)}
	})
	for i, file := range ask {
		if answers[i].spells {
			spelling = append(spelling, file)
		}
		if answers[i].forwards {
			forwarding = append(forwarding, file)
		}
	}
	return spelling, forwarding, err
}

// importerReaders is how many files are read at a time. A popular package has
// a thousand importers, and one save waits for all of them. No more than this
// many are in memory together.
const importerReaders = 8

// readEach calls visit with the index and the text of each file, nil for one
// that does not read, from several goroutines.
func (c *editDeltaImporters) readEach(ctx context.Context, files []string, visit func(i int, src []byte)) error {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(importerReaders, len(files)) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(files) && ctx.Err() == nil; i = int(next.Add(1)) - 1 {
				visit(i, c.readText(files[i]))
			}
		})
	}
	wg.Wait()
	c.read += len(files)
	return ctx.Err()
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
	goIdentifier    = regexp.MustCompile(`^[\pL_][\pL\p{Nd}_]*$`)
	// renamedAs matches the `fresh as nice` of an import or export list.
	renamedAs = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\s+as\s+([A-Za-z_][A-Za-z0-9_]*)`)
	// defaultExport matches the start of an export its importers name freely.
	defaultExport = regexp.MustCompile(`\bexport\s+default\b|\bexport\s*=|\bexports\b`)
	blankLine     = regexp.MustCompile(`\n[ \t\r]*\n`)
)

// moved returns what the importers of the saved file can find moved: the names
// it adds, removes or declares differently, those it takes from another module
// than before, and those of its declarations that mention one.
func (c *editDeltaImporters) moved(ctx context.Context, saved, language string, below []*graph.Node) (importReach, error) {
	every := importReach{every: true}
	src := c.readText(saved)
	c.read++
	if src == nil {
		return every, nil
	}
	now := c.current.GetFileNodes(saved)
	before, after := semanticShapeNodes(below), semanticShapeNodes(now)
	beforeAdj, err := builderLoadSymbolShapeAdjacency(ctx, c.req.Base, before, below)
	if err != nil {
		return every, err
	}
	names := movedDeclarations(before, after, beforeAdj, loadSymbolShapeAdjacency(c.current, after, now))
	was := bindingsOf(language, saved, below, c.req.Base.GetOutEdges(saved))
	is := bindingsOf(language, saved, now, c.current.GetOutEdges(saved))
	locals, exports, unlisted := was.movedTo(is)
	if unlisted {
		return every, nil
	}
	inFile := names.clone()
	for name := range locals {
		inFile.add(name, false)
	}
	rest := outwardDeclarations(after, src, language)
	inFile.addMentioning(rest)
	for name := range inFile.all {
		if _, imported := locals[name]; imported && language != "python" {
			continue // what the file imports is its own, unless it exports it
		}
		names.add(name, inFile.members(name))
	}
	if language == "go" {
		if err := c.reachPackage(ctx, saved, names); err != nil {
			return every, err
		}
		maps.DeleteFunc(names.all, func(name string, _ struct{}) bool {
			first, _ := utf8.DecodeRuneInString(name)
			return !unicode.IsUpper(first)
		})
	}
	for name := range exports {
		names.add(name, false)
	}
	for name, from := range is.exports {
		if local, own := strings.CutPrefix(from, ownBinding); own {
			if _, moves := inFile.all[local]; moves {
				names.add(name, false)
			}
		}
	}
	if language == "js" {
		if exportsFreely(src, inFile.all) {
			return every, nil
		}
		names.addRenamed(src)
	}
	identifier := plainIdentifier
	if language == "go" {
		identifier = goIdentifier
	}
	for name := range names.all {
		if unlistedExport(name) || !identifier.MatchString(name) {
			return every, nil
		}
	}
	if len(names.all) == 0 && language != "go" {
		return every, nil // the file was planned for something else
	}
	return importReach{names: names.all}, nil
}

// reachPackage adds the declarations of the other files of saved's Go package
// that mention one of names: `func Current() Chosen` in one file moves with
// `type Chosen = Fresh` in another.
func (c *editDeltaImporters) reachPackage(ctx context.Context, saved string, names *movedNames) error {
	var left []string
	for _, file := range c.goPackage(path.Dir(saved)) {
		// What a test file declares, only the other test files can use.
		if file != saved && (strings.HasSuffix(file, "_test.go") || !strings.HasSuffix(saved, "_test.go")) {
			left = append(left, file)
		}
	}
	var rest []outwardDeclaration
	for grown := true; grown && len(left) > 0; {
		texts := make([][]byte, len(left))
		if err := c.readEach(ctx, left, func(i int, src []byte) {
			if spellsAny(src, names.all) {
				texts[i] = src
			}
		}); err != nil {
			return err
		}
		var silent, spelling []string
		for i, file := range left {
			if texts[i] == nil {
				silent = append(silent, file)
			} else {
				spelling = append(spelling, file)
			}
		}
		declared := c.current.GetFileNodesByPaths(spelling)
		for i, file := range left {
			if texts[i] != nil {
				rest = append(rest, outwardDeclarations(semanticShapeNodes(declared[file]), texts[i], "go")...)
			}
		}
		left = silent
		rest, grown = names.addMentioning(rest)
	}
	return nil
}

// movedNames are names of declarations a save moved.
type movedNames struct {
	all map[string]struct{}
	// free are the ones that a type or a signature can mention: those of Go
	// methods and fields need a value in front of them.
	free map[string]struct{}
}

func (n *movedNames) add(name string, member bool) {
	n.all[name] = struct{}{}
	if !member {
		n.free[name] = struct{}{}
	}
}

// members reports whether name is only known as a member.
func (n *movedNames) members(name string) bool {
	_, free := n.free[name]
	return !free
}

func (n *movedNames) clone() *movedNames {
	return &movedNames{all: maps.Clone(n.all), free: maps.Clone(n.free)}
}

// addRenamed adds the names that src gives one of n in an import or export list.
func (n *movedNames) addRenamed(src []byte) {
	for _, m := range renamedAs.FindAllSubmatch(src, -1) {
		if _, moved := n.all[string(m[1])]; moved {
			n.add(string(m[2]), false)
		}
	}
}

// addMentioning adds the declarations that mention one of n, until none is
// left: a caller elsewhere can reach the name through them without spelling
// it. It returns the ones that do not.
func (n *movedNames) addMentioning(rest []outwardDeclaration) (left []outwardDeclaration, grown bool) {
	for again := true; again; {
		again = false
		rest = slices.DeleteFunc(rest, func(d outwardDeclaration) bool {
			mentioned := n.all
			if d.typesOnly {
				mentioned = n.free
			}
			if !spellsAny(d.text, mentioned) {
				return false
			}
			before := len(n.all) + len(n.free)
			n.add(d.name, d.member)
			again = again || len(n.all)+len(n.free) > before
			return true
		})
		grown = grown || again
	}
	return rest, grown
}

// movedDeclarations returns the bare names of the declarations that only one
// side has, or that the two sides declare differently.
func movedDeclarations(before, after []*graph.Node, beforeAdj, afterAdj symbolShapeAdjacency) *movedNames {
	type declaration struct {
		kind, receiver, name string
		member               bool
	}
	describe := func(nodes []*graph.Node, adj symbolShapeAdjacency) map[declaration]string {
		out := make(map[declaration]string, len(nodes))
		for _, n := range nodes {
			key := declaration{string(n.Kind), stringMeta(n.Meta, "receiver"), n.Name, isMember(n)}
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
	names := &movedNames{all: make(map[string]struct{}), free: make(map[string]struct{})}
	for key, shape := range now {
		if was, kept := old[key]; !kept || was != shape {
			names.add(bareDeclarationName(key.name), key.member)
		}
	}
	for key := range old {
		if _, kept := now[key]; !kept {
			names.add(bareDeclarationName(key.name), key.member)
		}
	}
	return names
}

// isMember reports whether n is reached through a value of its type alone. An
// embedded field is not: it has the name of a type, and gives its owner that
// type's members.
func isMember(n *graph.Node) bool {
	embedded := n.Kind == graph.KindField && bareTypeName(strings.TrimLeft(stringMeta(n.Meta, "field_type"), "*")) == n.Name
	return stringMeta(n.Meta, "receiver") != "" && !embedded
}

func bareDeclarationName(name string) string {
	return name[strings.LastIndexByte(name, '.')+1:]
}

// outwardDeclaration is a declaration and the part of it its users depend on.
type outwardDeclaration struct {
	name   string
	member bool // of a type, so it is reached through a value
	text   []byte
	// typesOnly reports that text holds no expression, in Go everything but
	// variables and constants.
	typesOnly bool
}

func outwardDeclarations(nodes []*graph.Node, src []byte, language string) []outwardDeclaration {
	lines := strings.SplitAfter(string(src), "\n")
	out := make([]outwardDeclaration, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, outwardDeclaration{
			name:      bareDeclarationName(n.Name),
			member:    isMember(n),
			text:      []byte(outwardText(n, nodes, lines, language)),
			typesOnly: language == "go" && n.Kind != graph.KindVariable && n.Kind != graph.KindConstant,
		})
	}
	return out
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
			if !isMember(member) {
				continue
			}
			for line := member.StartLine; line <= max(member.EndLine, member.StartLine) && line <= last; line++ {
				own[line-first] = ""
			}
		}
	}
	return strings.Join(own, "")
}

// exportsFreely reports whether src exports one of names so that the importers
// choose its name: as the default, or through CommonJS.
func exportsFreely(src []byte, names map[string]struct{}) bool {
	for _, at := range defaultExport.FindAllIndex(src, -1) {
		// Up to the next blank line: `export default connect(\n  Fresh)`.
		statement := src[at[0]:]
		if end := blankLine.FindIndex(statement); end != nil {
			statement = statement[:end[0]]
		}
		if spellsAny(statement, names) {
			return true
		}
	}
	return false
}

// forwardsUnnamed reports whether src may pass on what it imports without
// spelling it: `export * from` or a CommonJS export in JavaScript and
// TypeScript, `import *` in Python. A JavaScript `import * as ns` does not, its
// users spell the name behind ns.
func forwardsUnnamed(src []byte, language string) bool {
	keyword := map[string]string{"js": "export", "python": "import"}[language]
	if keyword == "" {
		return false
	}
	if language == "js" && bytes.Contains(src, []byte("export")) && bytes.Contains(src, []byte("require")) {
		return true // module.exports = require('./a')
	}
	for i := 0; ; i++ {
		at := bytes.IndexByte(src[i:], '*')
		if at < 0 {
			return false
		}
		i += at
		if bytes.HasSuffix(bytes.TrimRight(src[:i], " \t\r\n"), []byte(keyword)) {
			return true
		}
	}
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
