package indexer

import (
	"context"
	"errors"
	"go/version"
	"maps"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/modules"
)

const (
	goModPath  = "go.mod"
	goWorkPath = "go.work"

	// goExternalSymbolPrefix starts the identity the type checker gives a
	// symbol of another module: ext::go:<import path>::<symbol>.
	goExternalSymbolPrefix = "ext::go:"
)

// goModDelta is what a build knows about the edit of the root go.mod in its
// change set.
//
// go.mod has no extractor, so nothing below can compare its declarations the
// way a source file's are compared, and every node at its path would be a
// reverse seed: a bump of one module would re-derive the importers of all of
// them. The two contents are compared here instead.
type goModDelta struct {
	before, after goModSide
	// requirementsOnly reports that the two contents differ in requirements
	// alone, so whatever hangs on a requirement they agree on is not moved.
	requirementsOnly bool
}

// goModSide is one content of go.mod, read as the graph is built from it: the
// module path, and the requirements an import can be linked to by their paths.
type goModSide struct {
	module   string
	required map[string]modules.Spec
	// entries counts the requirements, duplicates included.
	entries int
}

func newGoModSide(data []byte) goModSide {
	specs := modules.ParseGoMod(data)
	side := goModSide{module: readGoModModulePath(data), required: modules.SpecsByPath(specs), entries: len(specs)}
	for path, spec := range side.required {
		spec.Line = 0 // where an entry stands says nothing about it
		side.required[path] = spec
	}
	return side
}

// provider is the requirement an import path is linked to, zero for none.
func (s goModSide) provider(importPath string) modules.Spec {
	return modules.ImportProvider(importPath, s.required, s.module)
}

// readGoModDelta compares the go.mod of the state req's base describes with
// the target's. It is nil when the change set does not hold the root go.mod,
// and when the base's content is not available: the caller then treats every
// node at go.mod as changed.
func readGoModDelta(ctx context.Context, req BuildRequest) (*goModDelta, error) {
	at := slices.IndexFunc(req.Changes, func(c LayerPathChange) bool { return c.Path == goModPath })
	if at < 0 || req.readBaseFile == nil || req.Target == nil {
		return nil, nil
	}
	kind := req.Changes[at].Kind
	var before, after []byte
	if kind != LayerPathAdded {
		data, err := req.readBaseFile(ctx, goModPath)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			return nil, nil //nolint:nilerr // the delta is unknown then, not failed
		}
		before = data
	}
	if kind != LayerPathDeleted {
		data, _, err := readSourceFile(req.Target, goModPath)
		if errors.Is(err, source.ErrNotInSource) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		after = data
	}
	delta := &goModDelta{before: newGoModSide(before), after: newGoModSide(after)}
	delta.requirementsOnly = kind == LayerPathModified && !workspacePicksGoModules(req) &&
		delta.onlyRequirementsDiffer(before, after)
	return delta, nil
}

// workspacePicksGoModules reports a go.work at the root on either side: the
// versions in use are then the workspace's, not the ones this go.mod names.
func workspacePicksGoModules(req BuildRequest) bool {
	if slices.ContainsFunc(req.Changes, func(c LayerPathChange) bool { return c.Path == goWorkPath }) {
		return true
	}
	_, err := req.Target.Stat(goWorkPath)
	return !errors.Is(err, source.ErrNotInSource)
}

// onlyRequirementsDiffer reports whether the requirements are all that tells
// the two contents apart, and whether comparing them entry by entry says
// everything about the difference.
func (d *goModDelta) onlyRequirementsDiffer(before, after []byte) bool {
	old, oldRest, oldOK := comparableGoMod(before, d.before)
	_, newRest, newOK := comparableGoMod(after, d.after)
	if !oldOK || !newOK || !slices.Equal(oldRest, newRest) {
		return false
	}
	// A replacement can be limited to one version of the module it names, so
	// a new version of a replaced module may be another module's content.
	return !slices.ContainsFunc(old.Replace, func(r *modfile.Replace) bool {
		return d.before.required[r.Old.Path] != d.after.required[r.Old.Path]
	})
}

// comparableGoMod parses go.mod strictly and returns its directives other than
// requirements. ok is false when it does not parse, when the requirements the
// graph is built from are not the ones the go command reads, and when the file
// need not list every module that provides a package (before go 1.17), so a
// changed entry can move the version of a module it does not name.
func comparableGoMod(data []byte, side goModSide) (file *modfile.File, rest []string, ok bool) {
	file, err := modfile.Parse(goModPath, data, nil)
	if err != nil || file.Module == nil || file.Go == nil ||
		version.Compare("go"+file.Go.Version, "go1.17") < 0 {
		return nil, nil, false
	}
	if len(file.Require) != side.entries || len(side.required) != side.entries {
		return nil, nil, false
	}
	for _, r := range file.Require {
		spec, known := side.required[r.Mod.Path]
		if !known || spec.Version != r.Mod.Version || spec.Indirect != r.Indirect {
			return nil, nil, false
		}
	}
	for _, stmt := range file.Syntax.Stmt {
		switch stmt := stmt.(type) {
		case *modfile.Line:
			rest = append(rest, strings.Join(stmt.Token, " "))
		case *modfile.LineBlock:
			for _, line := range stmt.Line {
				rest = append(rest, strings.Join(slices.Concat(stmt.Token, line.Token), " "))
			}
		}
	}
	rest = slices.DeleteFunc(rest, func(directive string) bool { return strings.HasPrefix(directive, "require ") })
	slices.Sort(rest)
	return file, rest, true
}

// unmoved reports a node at go.mod that the edit leaves as it was, so nothing
// bound to it is re-derived for the edit: the file itself, which a reference
// reaches by its path, and what a requirement both sides hold produces. A node
// this does not recognize counts as moved.
func (d *goModDelta) unmoved(repoPrefix string, node *graph.Node) bool {
	if d == nil || !d.requirementsOnly || node.FilePath != builderGraphPath(repoPrefix, goModPath) {
		return false
	}
	var path string
	switch node.Kind {
	case graph.KindFile:
		return true
	case graph.KindModule:
		path, _ = node.Meta["path"].(string)
	case graph.KindContract:
		contract, _ := node.Meta["contract_meta"].(map[string]any)
		path, _ = contract["module"].(string)
	}
	spec, required := d.before.required[path]
	return required && spec == d.after.required[path]
}

// moves reports whether the edit changes the requirement importPath is linked
// to: its version, its module, whether it is marked indirect, or whether there
// is one at all.
func (d *goModDelta) moves(importPath string) bool {
	return d.before.provider(importPath) != d.after.provider(importPath)
}

// movedModuleIDs are the shared nodes of the module versions that provided the
// packages the edit moves: those of every requirement it changed or removed,
// and the one that provided a path a new requirement now covers.
func (d *goModDelta) movedModuleIDs() []string {
	var ids []string
	add := func(spec modules.Spec) {
		if spec.Path != "" {
			ids = append(ids, modules.ModuleNodeID(spec.Ecosystem, spec.Path, spec.Version))
		}
	}
	for path, spec := range d.before.required {
		if spec != d.after.required[path] {
			add(spec)
		}
	}
	for path := range d.after.required {
		if _, had := d.before.required[path]; !had {
			add(d.before.provider(path))
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// collectGoModDependents adds the files whose rows name a module the edit of
// go.mod moves.
//
// The nodes at go.mod do not lead to all of them. An import is linked to its
// module by path, onto a shared node that is not go.mod's own, and it is the
// only link of a file whose module is marked indirect (no dependency contract)
// or whose import another rule bound first. A file can also use a module it
// does not import, through a value of one of its types; there the type
// checker's external symbol is what is linked to the module.
//
// Modules and external symbols are nodes every repository of the corpus
// shares, so each read here names the repository whose rows it wants.
func (b *SparseGenerationBuilder) collectGoModDependents(
	ctx context.Context,
	req BuildRequest,
	delta *goModDelta,
	out map[string]struct{},
) error {
	if delta == nil || delta.before.module == delta.after.module && maps.Equal(delta.before.required, delta.after.required) {
		return nil
	}
	// A delta nothing is written to serves the scoped read through the layers
	// of a composed base.
	scoped := graph.NewDeltaWriter(req.Base, nil)
	for node := range scoped.NodesInScopeSeq([]string{req.RepoPrefix}, nil, graph.KindImport) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if node.FilePath == "" {
			continue
		}
		if importPath, _ := node.Meta["path"].(string); importPath != "" && delta.moves(importPath) {
			out[node.FilePath] = struct{}{}
		}
	}
	var symbols []string
	// No repository owns an external symbol.
	for _, edges := range graph.InEdgesFromRepos(req.Base, delta.movedModuleIDs(), []string{""}) {
		for _, edge := range edges {
			if edge == nil || edge.Kind != graph.EdgeDependsOnModule {
				continue
			}
			symbol, external := strings.CutPrefix(edge.From, goExternalSymbolPrefix)
			if !external {
				continue
			}
			if importPath, _, _ := strings.Cut(symbol, "::"); delta.moves(importPath) {
				symbols = append(symbols, edge.From)
			}
		}
	}
	if len(symbols) == 0 {
		return ctx.Err()
	}
	slices.Sort(symbols)
	symbols = slices.Compact(symbols)
	users := graph.InEdgesFromRepos(req.Base, symbols, []string{req.RepoPrefix})
	return b.collectReferencingFiles(ctx, req, symbols, users, out)
}

// gitTreeFileReader reads files of one committed tree, from the repository's
// own objects only. It is nil without a tree to read: git takes an empty name
// for its index.
func gitTreeFileReader(repoDir, treeOID string) func(context.Context, string) ([]byte, error) {
	if !validGitOID(treeOID) {
		return nil
	}
	return func(ctx context.Context, rel string) ([]byte, error) {
		return gitcmd.RunNoLazy(ctx, repoDir, "cat-file", "blob", treeOID+":"+rel)
	}
}
