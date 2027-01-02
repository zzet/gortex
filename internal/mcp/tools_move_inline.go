package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"golang.org/x/tools/go/ast/astutil"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

// registerMoveInlineTools registers the move_symbol and inline_symbol
// MCP tools. They build on the same resolution and atomic-write
// primitives as edit_file / edit_symbol / rename_symbol; the Go-AST
// work lives in this file so the rename/edit pipeline stays focused on
// language-agnostic edits.
func (s *Server) registerMoveInlineTools() {
	s.addTool(
		mcp.NewTool("move_symbol",
			mcp.WithDescription("Relocate a Go function, type, method, variable, or const, or a TypeScript/JavaScript declaration, to another file. Go: same-package moves leave callers untouched; cross-package moves rewrite every qualified reference (`pkga.Foo` becomes `pkgb.Foo`), strip the import in the new home, and add the new import in the old home. TypeScript and JavaScript ES modules: moves a top-level function, class, interface, type alias, enum, or single-name variable with its comments, carries the imports it uses, and points every relative import and re-export of it at the new file; an importer whose only load of the source was that statement keeps a bare import of the source, so the source still runs, and the source likewise keeps a bare import of a module only the moved code imported; default exports, CommonJS, `export *`, namespace imports of the name, imports through a path alias, and moves that would change what runs or in which order (a new import cycle, a declaration the target needs early that itself needs the target, a declaration that runs code when its module loads, a file that would start loading a target that runs code, an existing target that would start loading a module that runs code or cannot be checked, a rewrite that would change the order in which a file loads its modules, or a TypeScript import only the moved code used whose runtime load depends on compiler settings) are refused. Returns the touched files plus a per-file before/after summary. Other languages are refused with an explicit unsupported-language error."),
			mcp.WithString("id", mcp.Required(), mcp.Description("Symbol ID to move (e.g. pkga/a.go::Foo or src/a.ts::Foo)")),
			mcp.WithString("target_file", mcp.Required(), mcp.Description("Destination file path (relative repo-prefixed or absolute). The tool detects same-package vs cross-package by comparing the parent directories of the source and target files.")),
			mcp.WithString("target_package", mcp.Description("Optional package-name override. When the target file does not yet exist and the target directory has no other Go files, this names the new package. Defaults to the existing target-dir package, then to the directory leaf name.")),
			mcp.WithBoolean("dry_run", mcp.Description("Preview the change set without writing anything (default: false)")),
		),
		s.handleMoveSymbol,
	)

	s.addTool(
		mcp.NewTool("inline_symbol",
			mcp.WithDescription("Replace every callsite of a trivial Go function with the callee's body. Supports single-statement / single-expression functions with at most one return value. Refuses (without partial inlines) when the callee contains a defer / go / closure, has multiple return values, or when any callsite passes a side-effecting argument (a call expression). With delete_after=true the callee definition is removed once every callsite has been rewritten. Non-Go callees are refused with an explicit unsupported-language error."),
			mcp.WithString("id", mcp.Required(), mcp.Description("Function symbol ID to inline (e.g. pkg/foo.go::Get)")),
			mcp.WithBoolean("delete_after", mcp.Description("Remove the callee from disk after every callsite has been rewritten (default: true). Set false to keep the original function.")),
			mcp.WithBoolean("dry_run", mcp.Description("Preview the change set without writing anything (default: false)")),
		),
		s.handleInlineSymbol,
	)
}

// ---------------------------------------------------------------------------
// move_symbol
// ---------------------------------------------------------------------------

// moveTouchedFile records what changed at a single file during a move.
type moveTouchedFile struct {
	Path         string `json:"path"`
	Role         string `json:"role"` // source, target, caller, target_caller
	BytesBefore  int    `json:"bytes_before"`
	BytesAfter   int    `json:"bytes_after"`
	LinesBefore  int    `json:"lines_before"`
	LinesAfter   int    `json:"lines_after"`
	References   int    `json:"references_rewritten,omitempty"`
	ImportAdded  bool   `json:"import_added,omitempty"`
	ImportRemove bool   `json:"import_removed,omitempty"`
	Created      bool   `json:"created,omitempty"`
}

func (s *Server) handleMoveSymbol(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := s.editedSymbolIDArg(ctx, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	targetFileArg, err := req.RequireString("target_file")
	if err != nil {
		return mcp.NewToolResultError("target_file is required"), nil
	}
	targetPackageOverride := strings.TrimSpace(req.GetString("target_package", ""))
	dryRun := req.GetBool("dry_run", false)

	node := s.engineFor(ctx).GetSymbol(id)
	if node == nil {
		var receipt string
		var waitErr error
		node, receipt, waitErr = s.pendingSymbolTarget(ctx, id)
		if waitErr != nil {
			return mcp.NewToolResultError(mutationLockError("move", waitErr)), nil
		}
		if receipt != "" {
			return symbolEditPendingResult(s.graphRelID(ctx, id), receipt), nil
		}
	}
	if node == nil {
		return mcp.NewToolResultError("symbol not found: " + id + s.ownFolderSymbolNote(ctx, id)), nil
	}
	id = node.ID
	if isJSTSModulePath(node.FilePath) {
		return s.moveJSTSSymbol(ctx, req, node, targetFileArg, dryRun)
	}
	if !isGoSourcePath(node.FilePath) {
		s.noteAcknowledgementParser(ctx, "unsupported_non_go_move")
		return mcp.NewToolResultError(fmt.Sprintf("unsupported language: move_symbol supports Go and TypeScript/JavaScript ES modules (got %q)", node.FilePath)), nil
	}
	if node.Name == "" {
		return mcp.NewToolResultError("symbol has no name: " + id), nil
	}
	if node.Kind != graph.KindFunction && node.Kind != graph.KindMethod &&
		node.Kind != graph.KindType && node.Kind != graph.KindInterface &&
		node.Kind != graph.KindVariable && node.Kind != graph.KindConstant {
		return mcp.NewToolResultError(fmt.Sprintf("unsupported symbol kind for move: %s", node.Kind)), nil
	}

	srcAbs, err := s.resolveNodePath(ctx, node)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	tgtAbs, tgtRel, err := s.resolveFilePath(ctx, targetFileArg)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	srcAbs = filepath.Clean(srcAbs)
	tgtAbs = filepath.Clean(tgtAbs)
	if srcAbs == tgtAbs {
		return mcp.NewToolResultError("target_file is the same as the source file"), nil
	}
	if !isGoSourcePath(tgtAbs) {
		s.noteAcknowledgementParser(ctx, "unsupported_non_go_move")
		return mcp.NewToolResultError(fmt.Sprintf("unsupported language: target_file must be a .go file (got %q)", targetFileArg)), nil
	}

	srcDir := filepath.Dir(srcAbs)
	tgtDir := filepath.Dir(tgtAbs)
	samePackage := srcDir == tgtDir

	srcContent, err := s.readFileWithinRepo(ctx, srcAbs)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("could not read source file: %v", err)), nil
	}

	// Parse source file with comments so we keep doc-comments intact.
	s.noteAcknowledgementParser(ctx, "explicit_go_parser_calls_formatting_unattributed")
	ack := editAcknowledgementFrom(ctx, s)
	fset := token.NewFileSet()
	srcFile, err := parseAcknowledgedGoFile(ack, fset, srcAbs, srcContent, parser.ParseComments)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("could not parse source file: %v", err)), nil
	}

	srcPackage := srcFile.Name.Name

	// Locate the declaration we're moving inside the source AST.
	moveDecl, _, moveSnippet, err := extractGoTopLevelDecl(fset, srcFile, srcContent, node.Name)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	// Determine target package name.
	tgtContent, tgtExists, err := s.readGoFileIfExists(ctx, tgtAbs)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	targetPackage := ""
	if tgtExists {
		tgtFileTmp, perr := parseAcknowledgedGoFile(ack, fset, tgtAbs, tgtContent, parser.ParseComments)
		if perr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("could not parse target file: %v", perr)), nil
		}
		targetPackage = tgtFileTmp.Name.Name
	} else {
		targetPackage = inferGoPackageForDirObserved(ack, tgtDir, targetPackageOverride)
		if targetPackage == "" {
			return mcp.NewToolResultError("could not determine target package; pass target_package"), nil
		}
	}

	// Resolve module-level import paths for both packages so we can rewrite
	// qualified references on cross-package moves.
	srcImportPath, err := resolveGoImportPathForFile(srcAbs)
	if err != nil && !samePackage {
		return mcp.NewToolResultError(fmt.Sprintf("could not resolve import path of source package: %v", err)), nil
	}
	tgtImportPath, err := resolveGoImportPathForFile(tgtAbs)
	if err != nil && !samePackage {
		return mcp.NewToolResultError(fmt.Sprintf("could not resolve import path of target package: %v", err)), nil
	}

	if samePackage {
		srcImportPath = ""
		tgtImportPath = ""
	}

	// Remove the declaration from the source file content (byte splice).
	newSrcContent, err := spliceOutGoDecl(srcContent, fset, moveDecl)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// On cross-package moves the source file may now need the target import
	// (if it still calls the moved symbol's siblings — handled separately
	// for callers below).
	if !samePackage {
		// Determine if the source package still references the moved symbol
		// elsewhere; if so, the source file needs to import the target
		// package and rewrite bare references.
		newSrcContent, _, err = rewriteCallerFileContent(newSrcContent, srcAbs, callerRewriteOpts{
			acknowledgement:   ack,
			Name:              node.Name,
			Mode:              callerSourcePkgRewrite,
			TargetImportPath:  tgtImportPath,
			TargetPackageName: targetPackage,
			SourcePackageName: srcPackage,
		})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}

	// Build new target content: append the moved snippet (with leading blank
	// line) to the existing target file, or synthesise a new file with a
	// package declaration.
	newTgtContent, targetCreated, err := buildTargetContent(tgtContent, tgtExists, targetPackage, moveSnippet)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	// Cross-package moves: strip the source import from the target file if
	// the moved symbol's body referenced it bare (the move turns the
	// reference into a same-package call after relocation).
	if !samePackage {
		newTgtContent, _, err = rewriteCallerFileContent(newTgtContent, tgtAbs, callerRewriteOpts{
			acknowledgement:   ack,
			Name:              node.Name,
			Mode:              callerTargetPkgRewrite,
			SourceImportPath:  srcImportPath,
			SourcePackageName: srcPackage,
		})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}

	// Locate caller files. Prefer graph edges (FindUsages) for prune
	// candidates; fall back to walking the module tree so we catch
	// callers in test fixtures where the graph hasn't yet resolved
	// cross-package edges.
	var (
		callerEdits    []moveCallerEdit
		totalRewritten int
	)
	callerFiles := map[string]struct{}{}
	linksPending := !samePackage && s.multiIndexer.StartupLinksPending()
	var quiet reindexSnapshot
	if !samePackage && !dryRun {
		snapshot, refusal, err := s.referenceReadGate(ctx, &req)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refusal, nil
		}
		quiet = snapshot
		if parked := s.parkedReferences([]*graph.Node{node}); len(parked) > 0 {
			return pendingRebindRefusal(parked), nil
		}
	}
	usages := s.engineFor(ctx).FindUsages(id)
	for _, edge := range usages.Edges {
		fromNode := nodeFromUsages(usages.Nodes, edge.From)
		if fromNode == nil {
			continue
		}
		if !isGoSourcePath(fromNode.FilePath) {
			continue
		}
		abs, rerr := s.resolveNodePath(ctx, fromNode)
		if rerr != nil {
			continue
		}
		if abs == srcAbs || abs == tgtAbs {
			continue
		}
		callerFiles[abs] = struct{}{}
	}
	// Fallback / completion: scan the module tree so callers without a
	// resolved graph edge are still rewritten.
	modRoot := findGoModRoot(srcAbs)
	if modRoot != "" {
		_ = filepath.Walk(modRoot, func(p string, info os.FileInfo, werr error) error {
			if werr != nil {
				return nil
			}
			if info.IsDir() {
				base := info.Name()
				if base == ".git" || base == "vendor" || base == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !isGoSourcePath(p) {
				return nil
			}
			abs := filepath.Clean(p)
			if abs == srcAbs || abs == tgtAbs {
				return nil
			}
			callerFiles[abs] = struct{}{}
			return nil
		})
	}

	for absPath := range callerFiles {
		content, rerr := s.readFileWithinRepo(ctx, absPath)
		if rerr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("could not read caller file %s: %v", absPath, rerr)), nil
		}
		// Decide rewrite mode based on whether this caller lives in the
		// source package, the target package, or a third package.
		callerDir := filepath.Dir(absPath)
		mode := callerThirdPartyRewrite
		switch callerDir {
		case srcDir:
			mode = callerSourcePkgRewrite
		case tgtDir:
			mode = callerTargetPkgRewrite
		}
		newContent, info, rerr := rewriteCallerFileContent(content, absPath, callerRewriteOpts{
			acknowledgement:   ack,
			Name:              node.Name,
			Mode:              mode,
			SourceImportPath:  srcImportPath,
			TargetImportPath:  tgtImportPath,
			SourcePackageName: srcPackage,
			TargetPackageName: targetPackage,
		})
		if rerr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("could not rewrite caller %s: %v", absPath, rerr)), nil
		}
		if info.references == 0 && !info.importChanged() {
			continue
		}
		callerEdits = append(callerEdits, moveCallerEdit{
			absPath:       absPath,
			origContent:   content,
			newContent:    newContent,
			rewriteResult: info,
			role:          roleForMode(mode),
		})
		totalRewritten += info.references
	}

	return s.commitMove(ctx, req, moveCommit{
		id:             id,
		node:           node,
		srcAbs:         srcAbs,
		tgtAbs:         tgtAbs,
		tgtRel:         tgtRel,
		srcContent:     srcContent,
		newSrcContent:  newSrcContent,
		tgtContent:     tgtContent,
		newTgtContent:  newTgtContent,
		tgtExists:      tgtExists,
		targetCreated:  targetCreated,
		callerEdits:    callerEdits,
		totalRewritten: totalRewritten,
		dryRun:         dryRun,
		linksPending:   linksPending,
		quiet:          quiet,
		simpleMove:     samePackage && len(callerEdits) == 0,
		fields: map[string]any{
			"target_package": targetPackage,
			"source_package": srcPackage,
			"same_package":   samePackage,
		},
	})
}

// moveCommit is a planned move_symbol: the new content of the source, the
// target and every rewritten caller. commitMove applies it the same way for
// every language.
type moveCommit struct {
	id                        string
	node                      *graph.Node
	srcAbs, tgtAbs, tgtRel    string
	srcContent, newSrcContent []byte
	tgtContent, newTgtContent []byte
	tgtExists, targetCreated  bool
	callerEdits               []moveCallerEdit
	totalRewritten            int
	dryRun, linksPending      bool
	quiet                     reindexSnapshot
	// simpleMove marks a move that touches only the source and the target.
	simpleMove bool
	// fields are language-specific response fields.
	fields map[string]any
}

// commitMove reports a dry run, or locks every planned file and writes the
// target, the source and the callers in that order.
func (s *Server) commitMove(ctx context.Context, req mcp.CallToolRequest, m moveCommit) (*mcp.CallToolResult, error) {
	id, node := m.id, m.node
	srcAbs, tgtAbs, tgtRel := m.srcAbs, m.tgtAbs, m.tgtRel
	srcContent, newSrcContent := m.srcContent, m.newSrcContent
	tgtContent, newTgtContent := m.tgtContent, m.newTgtContent
	tgtExists, targetCreated := m.tgtExists, m.targetCreated
	callerEdits, totalRewritten := m.callerEdits, m.totalRewritten
	dryRun, linksPending, quiet := m.dryRun, m.linksPending, m.quiet

	touched := []moveTouchedFile{}
	srcRel := s.repoRelative(srcAbs)
	tgtRelOut := tgtRel
	if filepath.IsAbs(tgtRelOut) {
		tgtRelOut = s.repoRelative(tgtAbs)
	}

	touched = append(touched, moveTouchedFile{
		Path:        srcRel,
		Role:        "source",
		BytesBefore: len(srcContent),
		BytesAfter:  len(newSrcContent),
		LinesBefore: countLines(srcContent),
		LinesAfter:  countLines(newSrcContent),
	})
	touched = append(touched, moveTouchedFile{
		Path:        tgtRelOut,
		Role:        "target",
		BytesBefore: len(tgtContent),
		BytesAfter:  len(newTgtContent),
		LinesBefore: countLines(tgtContent),
		LinesAfter:  countLines(newTgtContent),
		Created:     targetCreated,
	})
	for _, ce := range callerEdits {
		rel := s.repoRelative(ce.absPath)
		touched = append(touched, moveTouchedFile{
			Path:         rel,
			Role:         ce.role,
			BytesBefore:  len(ce.origContent),
			BytesAfter:   len(ce.newContent),
			LinesBefore:  countLines(ce.origContent),
			LinesAfter:   countLines(ce.newContent),
			References:   ce.rewriteResult.references,
			ImportAdded:  ce.rewriteResult.importAdded,
			ImportRemove: ce.rewriteResult.importRemoved,
		})
	}

	sort.SliceStable(touched, func(i, j int) bool {
		if touched[i].Role != touched[j].Role {
			return moveRoleRank(touched[i].Role) < moveRoleRank(touched[j].Role)
		}
		return touched[i].Path < touched[j].Path
	})

	resp := map[string]any{
		"source_id":            id,
		"target_id":            buildMovedSymbolID(s, tgtAbs, node.Name),
		"references_rewritten": totalRewritten,
		"touched":              touched,
		"files_touched":        len(touched),
		"dry_run":              dryRun,
	}
	for k, v := range m.fields {
		resp[k] = v
	}
	if dryRun {
		if linksPending {
			s.noteUnresolvedReferences(resp)
		}
		return s.respondJSONOrTOON(ctx, req, resp)
	}

	plans := []plannedSource{{path: srcAbs, before: srcContent, existed: true}, {path: tgtAbs, before: tgtContent, existed: tgtExists}}
	for _, edit := range callerEdits {
		plans = append(plans, plannedSource{path: edit.absPath, before: edit.origContent, existed: true})
	}
	ctx, release, lockErr := lockPlannedSources(ctx, plans)
	if lockErr != nil {
		return mcp.NewToolResultError(lockErr.Error()), nil
	}
	defer release()
	if !quiet.unchanged() {
		return reindexInFlightRefusal(), nil
	}
	// Preserve the move's existing terminal write sequence after the complete
	// CAS/cancellation boundary; do not strand its target half on cancellation.
	ctx = context.WithoutCancel(ctx)
	physical := make(map[string]*mutationCommitRecord, len(plans))
	measurement := s.beginMoveObservation(ctx, id, resp["target_id"].(string), srcAbs, tgtAbs, srcRel, tgtRelOut, m.simpleMove)
	defer measurement.finishWrites(false)
	var targets []sourceMutationTarget
	completed := false
	finish := func() {
		if completed {
			return
		}
		completed = true
		// Writes remain target-first. Preserve the embedded adapter's
		// historical source-before-target reconcile order after unlocking.
		if len(targets) >= 2 && targets[0].path == tgtAbs && targets[1].path == srcAbs {
			targets[0], targets[1] = targets[1], targets[0]
		}
		admissions := s.admitSourceMutationFrontier(ctx, targets)
		for i, target := range targets {
			measurement.observeAdmission(target.path, &admissions[i])
		}
		release()
		for i, outcome := range s.awaitSourceMutationFrontier(ctx, admissions) {
			physical[targets[i].path].recordGraph(outcome)
		}
	}
	defer finish() // Admit an already-committed subset even after a later I/O fault.
	write := func(path string, content []byte) error {
		record, err := measurement.write(ctx, s, path, content)
		if record != nil {
			physical[path] = record
			if err == nil {
				targets = append(targets, captureSourceMutationTarget(ctx, path))
			}
		}
		return err
	}
	// Apply writes atomically. Order: target first (so file exists for any
	// caller that triggers a follow-up open), then source, then callers.
	if err := write(tgtAbs, newTgtContent); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	observeEditSourceReplacement(ctx, tgtContent, newTgtContent, tgtExists, true)
	if err := write(srcAbs, newSrcContent); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	observeEditSourceReplacement(ctx, srcContent, newSrcContent, true, true)
	for _, ce := range callerEdits {
		if err := write(ce.absPath, ce.newContent); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		observeEditSourceReplacement(ctx, ce.origContent, ce.newContent, true, true)
	}
	measurement.finishWrites(true)
	observeEditSourceComplete(ctx)
	finish()

	sess := s.sessionFor(ctx)
	for _, t := range touched {
		sess.recordModified(t.Path)
	}

	if measurement != nil {
		resp["move_observation_id"] = measurement.id
		resp["file_observations"] = measurement.references()
	}
	return s.respondJSONOrTOON(ctx, req, resp)
}

type moveCallerEdit struct {
	absPath       string
	origContent   []byte
	newContent    []byte
	rewriteResult callerRewriteResult
	role          string
}

func roleForMode(m callerRewriteMode) string {
	switch m {
	case callerSourcePkgRewrite:
		return "caller_source_pkg"
	case callerTargetPkgRewrite:
		return "caller_target_pkg"
	default:
		return "caller"
	}
}

func moveRoleRank(role string) int {
	switch role {
	case "source":
		return 0
	case "target":
		return 1
	case "caller_source_pkg":
		return 2
	case "caller_target_pkg":
		return 3
	default:
		return 4
	}
}

func buildMovedSymbolID(s *Server, tgtAbs, name string) string {
	rel := s.repoRelative(tgtAbs)
	if rel == "" {
		rel = tgtAbs
	}
	return rel + "::" + name
}

func (s *Server) writeMoveFile(ctx context.Context, tool, absPath string, content []byte) (*mutationCommitRecord, error) {
	perm := os.FileMode(0o644)
	if info, err := os.Stat(absPath); err == nil {
		perm = info.Mode().Perm()
	}
	// Create the parent only for a path the caller already holds, so the
	// directory is subject to the same admission (and Git metadata refusal)
	// as the file written into it.
	if !mutationPathAdmitted(ctx, pathkey.MutationKey(absPath)) {
		return nil, fmt.Errorf("%w: source path is not held for mutation", errMutationNotApplied)
	}
	// Re-check before creating anything, and create the resolved parent, so
	// a parent swapped for a link since admission gets no directory either.
	target, err := agentWriteTarget(ctx, absPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errMutationNotApplied, err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, fmt.Errorf("could not create parent dir for %s: %w", absPath, err)
	}
	return s.commitFileMutation(ctx, tool, "", "", s.repoRelative(absPath), absPath, content, perm)
}

// extractGoTopLevelDecl finds the top-level declaration named `name` inside
// the parsed file and returns the decl plus its rendered byte snippet
// (including any leading doc-comment lines and the trailing newline).
// The second result is the index of the decl in file.Decls — retained
// for callers that want to relate the decl to its slice position.
func extractGoTopLevelDecl(fset *token.FileSet, file *ast.File, src []byte, name string) (ast.Decl, int, string, error) {
	for i, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			if d.Name.Name != name {
				continue
			}
			snippet, err := renderDeclSnippet(fset, src, d, d.Doc)
			if err != nil {
				return nil, -1, "", err
			}
			return d, i, snippet, nil
		case *ast.GenDecl:
			// Type / Var / Const blocks. We only support the case where the
			// matched spec is the sole spec in the block — multi-spec
			// declarations (var ( a int; b int )) get treated as a whole
			// block and we refuse the move (callers should split first).
			matchedSpecIdx := -1
			matchedName := ""
			for si, spec := range d.Specs {
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					if sp.Name != nil && sp.Name.Name == name {
						matchedSpecIdx = si
						matchedName = name
					}
				case *ast.ValueSpec:
					for _, ident := range sp.Names {
						if ident.Name == name {
							matchedSpecIdx = si
							matchedName = name
							break
						}
					}
				}
				if matchedSpecIdx >= 0 {
					break
				}
			}
			if matchedSpecIdx < 0 {
				continue
			}
			if len(d.Specs) > 1 {
				return nil, -1, "", fmt.Errorf("symbol %q is declared inside a multi-spec %s block; split it into its own declaration before moving", matchedName, d.Tok.String())
			}
			snippet, err := renderDeclSnippet(fset, src, d, d.Doc)
			if err != nil {
				return nil, -1, "", err
			}
			return d, i, snippet, nil
		}
	}
	return nil, -1, "", fmt.Errorf("top-level declaration %q not found in source file", name)
}

// renderDeclSnippet emits the byte range covering an optional doc-comment
// block and the declaration itself, normalised so it can be appended to
// another file as a self-contained block.
func renderDeclSnippet(fset *token.FileSet, src []byte, decl ast.Decl, doc *ast.CommentGroup) (string, error) {
	startPos := decl.Pos()
	if doc != nil {
		startPos = doc.Pos()
	}
	endPos := decl.End()
	start := fset.Position(startPos).Offset
	end := fset.Position(endPos).Offset
	if start < 0 || end > len(src) || start > end {
		return "", fmt.Errorf("invalid declaration byte range")
	}
	// Capture trailing newline if present so appended decls are visually
	// separated.
	if end < len(src) && src[end] == '\n' {
		end++
	}
	snippet := string(src[start:end])
	// Trim trailing whitespace, then add a single trailing newline.
	snippet = strings.TrimRight(snippet, " \t\r\n") + "\n"
	return snippet, nil
}

// spliceOutGoDecl removes the byte range corresponding to a top-level
// declaration (including its leading doc-comment block) from the source.
// Adjacent blank lines around the splice are collapsed so the file stays
// gofmt-friendly.
func spliceOutGoDecl(src []byte, fset *token.FileSet, decl ast.Decl) ([]byte, error) {
	var doc *ast.CommentGroup
	switch d := decl.(type) {
	case *ast.FuncDecl:
		doc = d.Doc
	case *ast.GenDecl:
		doc = d.Doc
	}
	startPos := decl.Pos()
	if doc != nil {
		startPos = doc.Pos()
	}
	endPos := decl.End()
	start := fset.Position(startPos).Offset
	end := fset.Position(endPos).Offset
	if start < 0 || end > len(src) || start > end {
		return nil, fmt.Errorf("invalid declaration byte range during splice")
	}
	// Expand start backwards over the blank line right before the decl
	// (newline + optional whitespace). At most one extra newline so we
	// don't eat unrelated content.
	for start > 0 && (src[start-1] == ' ' || src[start-1] == '\t') {
		start--
	}
	// Expand end forwards over the trailing newline + one optional blank
	// line, so the splice doesn't leave a double blank.
	if end < len(src) && src[end] == '\n' {
		end++
	}
	if end < len(src) && src[end] == '\n' {
		end++
	}
	// Pull start back one more newline if we now sit on a blank line so
	// the file doesn't grow blank lines on every move.
	if start > 1 && src[start-1] == '\n' && src[start-2] == '\n' && end < len(src) {
		start--
	}
	out := make([]byte, 0, len(src)-(end-start))
	out = append(out, src[:start]...)
	out = append(out, src[end:]...)
	// Run gofmt to tidy up any whitespace artefacts.
	formatted, err := format.Source(out)
	if err != nil {
		// Tolerate format errors — the splice may have left content that
		// the parser still accepts but format chokes on (rare). Return
		// the unformatted bytes so the caller can still write them.
		return out, nil //nolint:nilerr // explicit fallback
	}
	return formatted, nil
}

// readGoFileIfExists returns the file's content if it exists and an empty
// slice with exists=false otherwise. Errors other than os.IsNotExist are
// surfaced, including a path whose real location is outside the indexed
// repository roots.
func (s *Server) readGoFileIfExists(ctx context.Context, absPath string) ([]byte, bool, error) {
	content, err := s.readFileWithinRepo(ctx, absPath)
	if err == nil {
		return content, true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("could not read target file: %w", err)
}

// inferGoPackageForDirObserved picks a package name for a new Go file.
// Priority: explicit override, existing Go sibling, then directory leaf name.
// The optional owner observes only actual parser calls.
func inferGoPackageForDirObserved(ack *editAcknowledgement, dir, override string) string {
	if override != "" {
		return override
	}
	entries, err := os.ReadDir(dir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			content, rerr := readRegularFile(filepath.Join(dir, e.Name()))
			if rerr != nil {
				continue
			}
			fset := token.NewFileSet()
			f, perr := parseAcknowledgedGoFile(ack, fset, "", content, parser.PackageClauseOnly)
			if perr == nil && f.Name != nil {
				return f.Name.Name
			}
		}
	}
	leaf := filepath.Base(dir)
	leaf = strings.ReplaceAll(leaf, "-", "_")
	if leaf == "." || leaf == "/" || leaf == "" {
		return ""
	}
	return leaf
}

// resolveGoImportPathForFile walks up from the file's directory looking for a
// go.mod file. Returns "<module>/<rel-dir-to-mod>" — the standard Go import
// path for the file's package.
func resolveGoImportPathForFile(absPath string) (string, error) {
	dir := filepath.Dir(absPath)
	cur := dir
	for {
		modPath := filepath.Join(cur, "go.mod")
		if data, err := readRegularFile(modPath); err == nil {
			mod := parseGoModModule(data)
			if mod == "" {
				return "", fmt.Errorf("could not parse module path from %s", modPath)
			}
			rel, err := filepath.Rel(cur, dir)
			if err != nil {
				return "", err
			}
			if rel == "." {
				return mod, nil
			}
			return mod + "/" + filepath.ToSlash(rel), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no go.mod found above %s", absPath)
		}
		cur = parent
	}
}

// findGoModRoot walks upward from a file path looking for a go.mod and
// returns the directory containing it, or "" when none is found.
func findGoModRoot(start string) string {
	cur := filepath.Dir(start)
	for {
		if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

// parseGoModModule extracts the module path from go.mod content. The
// parser is intentionally minimal — modfile would pull in another
// dependency edge into the mcp package and we only need the first
// `module <path>` line.
func parseGoModModule(data []byte) string {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "module"))
			rest = strings.TrimSuffix(rest, "//")
			rest = strings.TrimSpace(rest)
			rest = strings.Trim(rest, "\"")
			return rest
		}
	}
	return ""
}

// buildTargetContent appends the moved snippet to the target file's content,
// or synthesises a new file (with `package <pkg>`) when the target doesn't
// yet exist.
func buildTargetContent(existing []byte, exists bool, packageName, snippet string) ([]byte, bool, error) {
	if !exists {
		var b strings.Builder
		b.WriteString("package ")
		b.WriteString(packageName)
		b.WriteString("\n\n")
		b.WriteString(snippet)
		out, err := format.Source([]byte(b.String()))
		if err != nil {
			return []byte(b.String()), true, nil //nolint:nilerr
		}
		return out, true, nil
	}
	// Append with a separating blank line.
	out := bytes.TrimRight(existing, "\n")
	var b bytes.Buffer
	b.Write(out)
	b.WriteString("\n\n")
	b.WriteString(snippet)
	formatted, err := format.Source(b.Bytes())
	if err != nil {
		return b.Bytes(), false, nil //nolint:nilerr
	}
	return formatted, false, nil
}

// callerRewriteMode tells rewriteCallerFileContent which sense to apply.
type callerRewriteMode int

const (
	// callerThirdPartyRewrite: caller lives outside both packages. It
	// imported the source package and called <srcpkg>.<Name>; after the
	// move it should import the target package and call <tgtpkg>.<Name>.
	callerThirdPartyRewrite callerRewriteMode = iota
	// callerSourcePkgRewrite: caller lives in the source package (a
	// sibling of the moved decl). After the move the call must qualify
	// with the target package, and the target import must be present.
	callerSourcePkgRewrite
	// callerTargetPkgRewrite: caller lives in the target package. After
	// the move the call is bare and the source import is dropped if it
	// has no other uses.
	callerTargetPkgRewrite
)

type callerRewriteOpts struct {
	acknowledgement   *editAcknowledgement
	Name              string
	Mode              callerRewriteMode
	SourceImportPath  string
	TargetImportPath  string
	SourcePackageName string
	TargetPackageName string
}

type callerRewriteResult struct {
	references    int
	importAdded   bool
	importRemoved bool
}

func (r callerRewriteResult) importChanged() bool { return r.importAdded || r.importRemoved }

// rewriteCallerFileContent rewrites a Go file in-place (content -> content)
// so qualified references to a symbol that just moved are updated. It also
// manages the file's import block.
func rewriteCallerFileContent(content []byte, absPath string, opts callerRewriteOpts) ([]byte, callerRewriteResult, error) {
	if len(content) == 0 {
		return content, callerRewriteResult{}, nil
	}
	fset := token.NewFileSet()
	file, err := parseAcknowledgedGoFile(opts.acknowledgement, fset, absPath, content, parser.ParseComments)
	if err != nil {
		return nil, callerRewriteResult{}, fmt.Errorf("could not parse %s: %w", absPath, err)
	}

	result := callerRewriteResult{}
	switch opts.Mode {
	case callerThirdPartyRewrite:
		// Rewrite `<srcAlias>.<Name>` -> `<tgtAlias>.<Name>` where srcAlias /
		// tgtAlias are the local names of those imports (PkgName.Name from
		// the resolved ast.Ident.Obj.Decl — we look it up via the file's
		// imports). Then drop the src import if it's now unreferenced, and
		// ensure the tgt import exists.
		srcAlias := findImportAlias(file, opts.SourceImportPath)
		if srcAlias == "" {
			return content, result, nil
		}
		tgtAlias := findImportAlias(file, opts.TargetImportPath)
		if tgtAlias == "" {
			tgtAlias = opts.TargetPackageName
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			x, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if x.Name != srcAlias || sel.Sel == nil || sel.Sel.Name != opts.Name {
				return true
			}
			x.Name = tgtAlias
			result.references++
			return true
		})
		if result.references == 0 {
			return content, result, nil
		}
		if !goFileStillUsesIdent(file, srcAlias) {
			if astutil.DeleteImport(fset, file, opts.SourceImportPath) {
				result.importRemoved = true
			}
		}
		if !goFileImportsPath(file, opts.TargetImportPath) {
			if astutil.AddImport(fset, file, opts.TargetImportPath) {
				result.importAdded = true
			}
		}
	case callerSourcePkgRewrite:
		// Caller is in the source package. Bare references to `<Name>`
		// must become `<tgtAlias>.<Name>`. We walk with astutil so we
		// can replace the ast.Ident node with a SelectorExpr in its
		// proper slot — mutating ident.Name to a dotted string would
		// produce a malformed printer output.
		tgtAlias := opts.TargetPackageName
		// Skip the rewrite at decl-name positions: those name the
		// declaration itself, not a usage.
		declPositions := collectDeclNamePositions(file)
		// Also skip when the ident is the right-hand side of a
		// SelectorExpr (struct field access / method call).
		count := 0
		rewrittenRoot := astutil.Apply(file, func(c *astutil.Cursor) bool {
			ident, ok := c.Node().(*ast.Ident)
			if !ok {
				return true
			}
			if ident.Name != opts.Name {
				return true
			}
			if _, isDecl := declPositions[ident.Pos()]; isDecl {
				return true
			}
			// Detect "x.Foo" — the parent is a SelectorExpr and we're
			// in the Sel slot. Cursor.Parent() returns the enclosing
			// node, Cursor.Name() tells us which field we are.
			if sel, ok := c.Parent().(*ast.SelectorExpr); ok && sel.Sel == ident {
				return true
			}
			// Skip when we're the Name field of an explicit declaration
			// (defensive — declPositions should already cover this).
			c.Replace(&ast.SelectorExpr{
				X:   &ast.Ident{Name: tgtAlias, NamePos: ident.Pos()},
				Sel: &ast.Ident{Name: opts.Name, NamePos: ident.Pos()},
			})
			count++
			return true
		}, nil)
		if newFile, ok := rewrittenRoot.(*ast.File); ok {
			file = newFile
		}
		result.references = count
		if count > 0 {
			if !goFileImportsPath(file, opts.TargetImportPath) {
				if astutil.AddImport(fset, file, opts.TargetImportPath) {
					result.importAdded = true
				}
			}
		}
	case callerTargetPkgRewrite:
		// Caller is in the target package. References look like
		// `<srcAlias>.<Name>` and should become bare `<Name>`. Then
		// drop the source import if unused.
		srcAlias := findImportAlias(file, opts.SourceImportPath)
		if srcAlias == "" {
			return content, result, nil
		}
		count := 0
		rewrittenRoot := astutil.Apply(file, func(c *astutil.Cursor) bool {
			sel, ok := c.Node().(*ast.SelectorExpr)
			if !ok {
				return true
			}
			x, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if x.Name != srcAlias || sel.Sel == nil || sel.Sel.Name != opts.Name {
				return true
			}
			c.Replace(&ast.Ident{Name: opts.Name, NamePos: sel.Pos()})
			count++
			return true
		}, nil)
		if newFile, ok := rewrittenRoot.(*ast.File); ok {
			file = newFile
		}
		result.references = count
		if count > 0 && !goFileStillUsesIdent(file, srcAlias) {
			if astutil.DeleteImport(fset, file, opts.SourceImportPath) {
				result.importRemoved = true
			}
		}
	}

	if result.references == 0 && !result.importChanged() {
		return content, result, nil
	}

	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return nil, callerRewriteResult{}, fmt.Errorf("could not format rewritten %s: %w", absPath, err)
	}
	out, err := format.Source(buf.Bytes())
	if err != nil {
		out = buf.Bytes()
	}
	return out, result, nil
}

// findImportAlias returns the local name an import is referenced under in
// the file (the explicit alias if set, otherwise the package's declared
// name — which we can't easily resolve from path; default to the path's
// last segment).
func findImportAlias(file *ast.File, importPath string) string {
	for _, imp := range file.Imports {
		if unquoteImport(imp.Path.Value) != importPath {
			continue
		}
		if imp.Name != nil && imp.Name.Name != "" {
			return imp.Name.Name
		}
		// Default: the last path segment.
		parts := strings.Split(importPath, "/")
		return parts[len(parts)-1]
	}
	return ""
}

func goFileImportsPath(file *ast.File, importPath string) bool {
	for _, imp := range file.Imports {
		if unquoteImport(imp.Path.Value) == importPath {
			return true
		}
	}
	return false
}

func unquoteImport(raw string) string {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return raw[1 : len(raw)-1]
	}
	return raw
}

// goFileStillUsesIdent returns true if any ast.Ident in the file (outside of
// import specs) bears the supplied name. Used to decide whether an import is
// safe to drop after a rename.
func goFileStillUsesIdent(file *ast.File, name string) bool {
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if found {
			return false
		}
		if _, ok := n.(*ast.ImportSpec); ok {
			return false // don't recurse into import specs
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if x, ok := sel.X.(*ast.Ident); ok && x.Name == name {
			found = true
			return false
		}
		return true
	})
	return found
}

// collectDeclNamePositions records the token positions of every
// top-level declaration name in the file. Used by the caller-rewrite
// to skip declarations themselves so `func Foo() {}` doesn't get its
// own name rewritten.
func collectDeclNamePositions(file *ast.File) map[token.Pos]struct{} {
	out := map[token.Pos]struct{}{}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name != nil {
				out[d.Name.Pos()] = struct{}{}
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					if sp.Name != nil {
						out[sp.Name.Pos()] = struct{}{}
					}
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						out[n.Pos()] = struct{}{}
					}
				}
			}
		}
	}
	return out
}

func nodeFromUsages(nodes []*graph.Node, id string) *graph.Node {
	for _, n := range nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

func countLines(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func isGoSourcePath(p string) bool {
	return strings.HasSuffix(p, ".go")
}

// ---------------------------------------------------------------------------
// inline_symbol
// ---------------------------------------------------------------------------

type inlineRefusal struct {
	Site   string `json:"site,omitempty"`
	Reason string `json:"reason"`
}

func (s *Server) handleInlineSymbol(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := s.editedSymbolIDArg(ctx, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	deleteAfter := req.GetBool("delete_after", true)
	dryRun := req.GetBool("dry_run", false)

	node := s.engineFor(ctx).GetSymbol(id)
	if node == nil {
		var refusal *mcp.CallToolResult
		if node, refusal = s.pendingReferenceTarget(ctx, id, "inline"); refusal != nil {
			return refusal, nil
		}
	}
	if node == nil {
		return mcp.NewToolResultError("symbol not found: " + id + s.ownFolderSymbolNote(ctx, id)), nil
	}
	id = node.ID
	if !isGoSourcePath(node.FilePath) {
		return mcp.NewToolResultError(fmt.Sprintf("unsupported language: inline_symbol only supports Go files (got %q)", node.FilePath)), nil
	}
	if node.Kind != graph.KindFunction && node.Kind != graph.KindMethod {
		return mcp.NewToolResultError(fmt.Sprintf("inline_symbol only supports functions and methods (got %s)", node.Kind)), nil
	}

	calleeAbs, err := s.resolveNodePath(ctx, node)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	calleeContent, err := s.readFileWithinRepo(ctx, calleeAbs)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("could not read callee file: %v", err)), nil
	}

	calleeFset := token.NewFileSet()
	calleeFile, err := parser.ParseFile(calleeFset, calleeAbs, calleeContent, parser.ParseComments)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("could not parse callee file: %v", err)), nil
	}

	calleeDecl, calleeDocless, err := findGoFunc(calleeFile, node.Name)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if err := checkGoInlinable(calleeDecl); err != nil {
		return mcp.NewToolResultError("cannot inline: " + err.Error()), nil
	}

	packageFiles := []*ast.File{calleeFile}
	siblings, err := filepath.Glob(filepath.Join(filepath.Dir(calleeAbs), "*.go"))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	for _, sibling := range siblings {
		if sibling == calleeAbs || strings.HasSuffix(sibling, "_test.go") {
			continue
		}
		content, rerr := s.readFileWithinRepo(ctx, sibling)
		if rerr != nil {
			continue
		}
		parsed, perr := parser.ParseFile(calleeFset, sibling, content, 0)
		if perr == nil && parsed.Name.Name == calleeFile.Name.Name {
			packageFiles = append(packageFiles, parsed)
		}
	}
	params, err := isolateParamReferences(calleeFset, packageFiles, calleeDecl)
	if err != nil {
		return mcp.NewToolResultError("cannot inline: " + err.Error()), nil
	}

	// Compute the substitution recipe: the body expression (return X)
	// or the single statement.
	recipe, err := buildInlineRecipe(calleeDecl)
	recipe.params = params
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	linksPending := s.multiIndexer.StartupLinksPending()
	var quiet reindexSnapshot
	if !dryRun {
		snapshot, refusal, err := s.referenceReadGate(ctx, &req)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refusal, nil
		}
		quiet = snapshot
		if parked := s.parkedReferences([]*graph.Node{node}); len(parked) > 0 {
			return pendingRebindRefusal(parked), nil
		}
	}
	// Collect callsites via FindUsages, filter to EdgeCalls, group by file.
	usages := s.engineFor(ctx).FindUsages(id)
	calleePkg := calleeFile.Name.Name
	calleeImportPath, _ := resolveGoImportPathForFile(calleeAbs)

	callerFiles := map[string]struct{}{}
	for _, edge := range usages.Edges {
		if edge.Kind != graph.EdgeCalls {
			continue
		}
		fromNode := nodeFromUsages(usages.Nodes, edge.From)
		if fromNode == nil {
			continue
		}
		if !isGoSourcePath(fromNode.FilePath) {
			continue
		}
		abs, rerr := s.resolveNodePath(ctx, fromNode)
		if rerr != nil {
			continue
		}
		callerFiles[abs] = struct{}{}
	}
	// Fallback: walk the module tree so callsites without resolved
	// graph edges are still considered.
	if modRoot := findGoModRoot(calleeAbs); modRoot != "" {
		_ = filepath.Walk(modRoot, func(p string, info os.FileInfo, werr error) error {
			if werr != nil {
				return nil
			}
			if info.IsDir() {
				base := info.Name()
				if base == ".git" || base == "vendor" || base == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !isGoSourcePath(p) {
				return nil
			}
			callerFiles[filepath.Clean(p)] = struct{}{}
			return nil
		})
	}

	// Iterate callers, rewrite each, collect refusals.
	type callerPatch struct {
		absPath    string
		orig       []byte
		patched    []byte
		count      int
		removedImp bool
	}

	var (
		patches  []callerPatch
		refusals []inlineRefusal
		total    int
	)
	for absPath := range callerFiles {
		raw, rerr := s.readFileWithinRepo(ctx, absPath)
		if rerr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("could not read caller %s: %v", absPath, rerr)), nil
		}
		patched, count, removedImp, callerRefusals, rerr := inlineCallsInFile(raw, absPath, inlineApplyOpts{
			calleeName:       node.Name,
			calleePackage:    calleePkg,
			calleeImportPath: calleeImportPath,
			calleeDir:        filepath.Dir(calleeAbs),
			callerIsCallee:   absPath == calleeAbs,
			recipe:           recipe,
		})
		if rerr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("could not rewrite %s: %v", absPath, rerr)), nil
		}
		refusals = append(refusals, callerRefusals...)
		if count == 0 {
			continue
		}
		if _, perr := parser.ParseFile(token.NewFileSet(), absPath, patched, parser.ParseComments); perr != nil {
			refusals = append(refusals, inlineRefusal{
				Site:   absPath,
				Reason: "rewritten file would not parse: " + perr.Error(),
			})
			continue
		}
		patches = append(patches, callerPatch{
			absPath:    absPath,
			orig:       raw,
			patched:    patched,
			count:      count,
			removedImp: removedImp,
		})
		total += count
	}

	if !quiet.unchanged() {
		return reindexInFlightRefusal(), nil
	}

	if len(refusals) > 0 {
		resp := map[string]any{
			"status":   "refused",
			"refusals": refusals,
			"note":     "inline_symbol refuses partial inlines; resolve every refusal and retry",
		}
		if linksPending && dryRun {
			s.noteUnresolvedReferences(resp)
		}
		return s.respondJSONOrTOON(ctx, req, resp)
	}

	if total == 0 {
		resp := map[string]any{
			"status":  "no_callsites",
			"callee":  id,
			"note":    "no inlineable callsites were found",
			"dry_run": dryRun,
		}
		if linksPending && dryRun {
			s.noteUnresolvedReferences(resp)
		}
		return s.respondJSONOrTOON(ctx, req, resp)
	}

	// A caller in the callee's own file is one physical source plan. Remove
	// the declaration from the rewritten candidate, never from its old bytes.
	var calleeNewContent []byte
	calleeDeleted, calleeInCaller := false, false
	if deleteAfter {
		for i := range patches {
			if patches[i].absPath != calleeAbs {
				continue
			}
			patchedFset := token.NewFileSet()
			patchedFile, parseErr := parser.ParseFile(patchedFset, calleeAbs, patches[i].patched, parser.ParseComments)
			if parseErr != nil {
				return mcp.NewToolResultError(parseErr.Error()), nil
			}
			_, declaration, locateErr := findGoFunc(patchedFile, node.Name)
			if locateErr != nil {
				return mcp.NewToolResultError(locateErr.Error()), nil
			}
			spliced, spliceErr := spliceOutGoDecl(patches[i].patched, patchedFset, declaration)
			if spliceErr != nil {
				return mcp.NewToolResultError(spliceErr.Error()), nil
			}
			patches[i].patched = spliced
			calleeInCaller = true
			break
		}
		if !calleeInCaller {
			spliced, spliceErr := spliceOutGoDecl(calleeContent, calleeFset, calleeDocless)
			if spliceErr != nil {
				return mcp.NewToolResultError(spliceErr.Error()), nil
			}
			calleeNewContent = spliced
		}
		calleeDeleted = true
	}
	type touched struct {
		Path        string `json:"path"`
		Role        string `json:"role"`
		BytesBefore int    `json:"bytes_before"`
		BytesAfter  int    `json:"bytes_after"`
		Inlined     int    `json:"inlined,omitempty"`
		ImportRem   bool   `json:"import_removed,omitempty"`
	}
	var touchedList []touched
	for _, p := range patches {
		touchedList = append(touchedList, touched{
			Path:        s.repoRelative(p.absPath),
			Role:        "caller",
			BytesBefore: len(p.orig),
			BytesAfter:  len(p.patched),
			Inlined:     p.count,
			ImportRem:   p.removedImp,
		})
	}
	if calleeDeleted && !calleeInCaller {
		touchedList = append(touchedList, touched{
			Path:        s.repoRelative(calleeAbs),
			Role:        "callee_deleted",
			BytesBefore: len(calleeContent),
			BytesAfter:  len(calleeNewContent),
		})
	}

	sort.SliceStable(touchedList, func(i, j int) bool {
		return touchedList[i].Path < touchedList[j].Path
	})

	resp := map[string]any{
		"callee":            id,
		"callsites_inlined": total,
		"callee_deleted":    calleeDeleted,
		"delete_after":      deleteAfter,
		"touched":           touchedList,
		"files_touched":     len(touchedList),
		"dry_run":           dryRun,
		"status":            "applied",
	}
	if dryRun {
		resp["status"] = "previewed"
		if linksPending {
			s.noteUnresolvedReferences(resp)
		}
		return s.respondJSONOrTOON(ctx, req, resp)
	}

	plans := make([]plannedSource, 0, len(patches)+1)
	for _, patch := range patches {
		plans = append(plans, plannedSource{path: patch.absPath, before: patch.orig, existed: true})
	}
	if calleeDeleted && !calleeInCaller {
		plans = append(plans, plannedSource{path: calleeAbs, before: calleeContent, existed: true})
	}
	ctx, release, lockErr := lockPlannedSources(ctx, plans)
	if lockErr != nil {
		return mcp.NewToolResultError(lockErr.Error()), nil
	}
	defer release()
	if !quiet.unchanged() {
		return reindexInFlightRefusal(), nil
	}
	ctx = context.WithoutCancel(ctx)
	physical := make(map[string]*mutationCommitRecord, len(plans))
	var targets []sourceMutationTarget
	completed := false
	finish := func() {
		if completed {
			return
		}
		completed = true
		admissions := s.admitSourceMutationFrontier(ctx, targets)
		release()
		for i, outcome := range s.awaitSourceMutationFrontier(ctx, admissions) {
			physical[targets[i].path].recordGraph(outcome)
		}
	}
	defer finish()

	for _, patch := range patches {
		record, err := s.writeMoveFile(ctx, "inline_symbol", patch.absPath, patch.patched)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		physical[patch.absPath] = record
		targets = append(targets, captureSourceMutationTarget(ctx, patch.absPath))
	}
	if calleeDeleted && !calleeInCaller {
		record, err := s.writeMoveFile(ctx, "inline_symbol", calleeAbs, calleeNewContent)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		physical[calleeAbs] = record
		targets = append(targets, captureSourceMutationTarget(ctx, calleeAbs))
	}
	finish()

	sess := s.sessionFor(ctx)
	for _, p := range patches {
		sess.recordModified(s.repoRelative(p.absPath))
	}
	if calleeDeleted && !calleeInCaller {
		sess.recordModified(s.repoRelative(calleeAbs))
	}

	return s.respondJSONOrTOON(ctx, req, resp)
}

// findGoFunc locates a top-level FuncDecl by name (or T.Method form).
func findGoFunc(file *ast.File, name string) (*ast.FuncDecl, *ast.FuncDecl, error) {
	want := name
	if dot := strings.LastIndex(name, "."); dot > 0 {
		want = name[dot+1:]
	}
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Name == nil {
			continue
		}
		if fd.Name.Name != want {
			continue
		}
		return fd, fd, nil
	}
	return nil, nil, fmt.Errorf("function %q not found in %s", name, file.Name.Name)
}

// checkGoInlinable enforces the conservative inlinability rules: single
// return or none, no closures / goroutines / defers, single body stmt.
func checkGoInlinable(fd *ast.FuncDecl) error {
	if fd.Body == nil {
		return errors.New("function has no body")
	}
	if fd.Recv != nil {
		return errors.New("methods are not yet supported")
	}
	if fd.Type != nil && fd.Type.Results != nil && len(fd.Type.Results.List) > 0 {
		// Count return values across all fields.
		count := 0
		for _, f := range fd.Type.Results.List {
			if len(f.Names) == 0 {
				count++
			} else {
				count += len(f.Names)
			}
		}
		if count > 1 {
			return errors.New("function has multiple return values")
		}
	}
	if len(fd.Body.List) != 1 {
		return errors.New("function body must be a single statement or expression-return")
	}
	// Forbid closures / defers / goroutines anywhere in the body.
	var refusal error
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if refusal != nil {
			return false
		}
		switch n.(type) {
		case *ast.DeferStmt:
			refusal = errors.New("function contains a defer statement")
			return false
		case *ast.GoStmt:
			refusal = errors.New("function contains a goroutine spawn")
			return false
		case *ast.FuncLit:
			refusal = errors.New("function contains a closure")
			return false
		case *ast.ReturnStmt:
			if n != fd.Body.List[0] {
				refusal = errors.New("function returns from inside its statement")
				return false
			}
		}
		return true
	})
	return refusal
}

// inlineRecipe captures everything we need to splice the callee body into a
// callsite: the formal parameter names and the body expression / statement
// to substitute.
type inlineRecipe struct {
	paramNames []string
	params     inlineParams
	// bodyExpr is the single expression returned by a `return <expr>`
	// body. Nil when the body is a non-return statement (in which case
	// bodyStmtSrc is set instead).
	bodyExpr ast.Expr
	// bodyStmtSrc is the literal Go source of the body's only statement
	// when bodyExpr is nil (e.g. `x.foo = 1`).
	bodyStmtSrc string
	// resultType is true when the function returns a value (we substitute
	// an expression). False for `func F(...)` with no results (we replace
	// the call expression statement with the substituted statement).
	hasResult bool
}

func buildInlineRecipe(fd *ast.FuncDecl) (inlineRecipe, error) {
	r := inlineRecipe{}
	if fd.Type != nil && fd.Type.Params != nil {
		for _, f := range fd.Type.Params.List {
			for _, n := range f.Names {
				r.paramNames = append(r.paramNames, n.Name)
			}
		}
	}
	r.hasResult = fd.Type != nil && fd.Type.Results != nil && len(fd.Type.Results.List) > 0
	stmt := fd.Body.List[0]
	switch s := stmt.(type) {
	case *ast.ReturnStmt:
		if len(s.Results) != 1 {
			return r, errors.New("function must return exactly one value")
		}
		r.bodyExpr = s.Results[0]
	default:
		var buf bytes.Buffer
		fset := token.NewFileSet()
		if err := format.Node(&buf, fset, stmt); err != nil {
			return r, fmt.Errorf("could not render body: %w", err)
		}
		r.bodyStmtSrc = buf.String()
	}
	return r, nil
}

type inlineParams struct {
	uses   []int
	locals map[string]bool
}

type noImports struct{}

func (noImports) Import(path string) (*types.Package, error) {
	return nil, fmt.Errorf("import %q is not resolved", path)
}

func isolateParamReferences(fset *token.FileSet, files []*ast.File, fd *ast.FuncDecl) (inlineParams, error) {
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: noImports{}, Error: func(error) {}}
	_, _ = conf.Check(files[0].Name.Name, fset, files, info)

	result := inlineParams{locals: map[string]bool{}}
	names := map[string]bool{}
	indexes := map[types.Object]int{}
	placeholder := func(index int) string { return fmt.Sprintf("__gortex_param_%d__", index) }
	for _, field := range fd.Type.Params.List {
		for _, ident := range field.Names {
			index := len(result.uses)
			if obj := info.Defs[ident]; obj != nil && ident.Name != "_" {
				names[ident.Name] = true
				indexes[obj] = index
			}
			ident.Name = placeholder(index)
			result.uses = append(result.uses, 0)
		}
	}

	paramOf := func(expr ast.Expr) (string, bool) {
		ident, ok := ast.Unparen(expr).(*ast.Ident)
		if !ok {
			return "", false
		}
		_, isParam := indexes[info.Uses[ident]]
		return ident.Name, isParam
	}
	var refusal error
	refuseWrite := func(expr ast.Expr) {
		if name, ok := paramOf(expr); ok && refusal == nil {
			refusal = fmt.Errorf("the body assigns to parameter %q or takes its address", name)
		}
	}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				refuseWrite(lhs)
			}
		case *ast.IncDecStmt:
			refuseWrite(node.X)
		case *ast.RangeStmt:
			refuseWrite(node.Key)
			refuseWrite(node.Value)
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				refuseWrite(node.X)
			}
		}
		return true
	})
	if refusal != nil {
		return result, refusal
	}

	selectors := map[*ast.Ident]bool{}
	var stack []ast.Node
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		if sel, ok := n.(*ast.SelectorExpr); ok {
			selectors[sel.Sel] = true
		}
		ident, ok := n.(*ast.Ident)
		if !ok || selectors[ident] {
			return true
		}
		if info.Defs[ident] != nil {
			result.locals[ident.Name] = true
			return true
		}
		obj, used := info.Uses[ident]
		index, isParam := indexes[obj]
		if !isParam {
			if _, defined := info.Defs[ident]; !used && !defined && names[ident.Name] && refusal == nil {
				refusal = fmt.Errorf("cannot tell whether %q in the body refers to the parameter", ident.Name)
			}
			return true
		}
		ident.Name = placeholder(index)
		result.uses[index]++
		for _, parent := range stack {
			switch parent.(type) {
			case *ast.ForStmt, *ast.RangeStmt:
				result.uses[index]++
			}
		}
		return true
	})
	return result, refusal
}

type inlineApplyOpts struct {
	calleeName       string
	calleePackage    string
	calleeImportPath string
	calleeDir        string
	callerIsCallee   bool
	recipe           inlineRecipe
}

// inlineCallsInFile applies the inline recipe to every callsite in a single
// caller file. Returns the patched bytes, the rewritten call count, whether
// the source-package import was removed, and any refusals (per-site).
func inlineCallsInFile(content []byte, absPath string, opts inlineApplyOpts) ([]byte, int, bool, []inlineRefusal, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, absPath, content, parser.ParseComments)
	if err != nil {
		return nil, 0, false, nil, err
	}
	// We need callsites of the callee. Two forms:
	// - bare:        `Name(args...)` inside the callee's own package
	// - qualified:   `pkgAlias.Name(args...)` outside the callee package
	pkgAlias := ""
	for _, imp := range file.Imports {
		if unquoteImport(imp.Path.Value) == opts.calleeImportPath {
			if imp.Name != nil {
				pkgAlias = imp.Name.Name
			} else {
				pkgAlias = opts.calleePackage
			}
		}
	}
	// Same-package detection: caller's directory must match the
	// callee's directory. Two packages with the same name in different
	// dirs do not count as the same package.
	callerDir := filepath.Dir(absPath)
	sameFilePkg := callerDir == opts.calleeDir

	var refusals []inlineRefusal
	rewritten := 0
	replacements := map[string]string{}
	splice := func(c *astutil.Cursor, call *ast.CallExpr, src string) {
		marker := fmt.Sprintf("__INLINE_MARK_%d__", rewritten)
		c.Replace(&ast.Ident{NamePos: call.Pos(), Name: marker})
		replacements[marker] = src
		rewritten++
	}

	apply := func(c *astutil.Cursor) bool {
		call, ok := c.Node().(*ast.CallExpr)
		if !ok {
			return true
		}
		match := false
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if sameFilePkg && fun.Name == opts.calleeName {
				match = true
			}
		case *ast.SelectorExpr:
			if pkgAlias == "" {
				return true
			}
			x, ok := fun.X.(*ast.Ident)
			if !ok {
				return true
			}
			if x.Name == pkgAlias && fun.Sel != nil && fun.Sel.Name == opts.calleeName {
				match = true
			}
		}
		if !match {
			return true
		}

		refuse := func(reason string) bool {
			refusals = append(refusals, inlineRefusal{
				Site:   fmt.Sprintf("%s:%d", absPath, fset.Position(call.Pos()).Line),
				Reason: reason,
			})
			return true
		}
		switch c.Parent().(type) {
		case *ast.GoStmt, *ast.DeferStmt:
			return refuse("call is started by a go or defer statement; inlining would change when the body runs")
		}

		// Refusal: any argument that's itself a call expression — its
		// side effects would be reordered by naive substitution.
		for i, arg := range call.Args {
			if i < len(opts.recipe.params.uses) && allocatesArg(arg) && opts.recipe.params.uses[i] > 1 {
				return refuse("argument may allocate a new value and the parameter is used more than once; inlining could create separate values")
			}
			if hasSideEffectArg(arg) {
				return refuse("argument has side effects (call or channel receive); inlining would change evaluation order")
			}
			if name := capturedName(arg, opts.recipe.params.locals); name != "" {
				return refuse(fmt.Sprintf("argument uses %q, which the body declares itself", name))
			}
		}

		// Arity must match.
		if len(call.Args) != len(opts.recipe.paramNames) {
			pos := fset.Position(call.Pos())
			refusals = append(refusals, inlineRefusal{
				Site:   fmt.Sprintf("%s:%d", absPath, pos.Line),
				Reason: fmt.Sprintf("call has %d args, callee declares %d params (variadic / spread not yet supported)", len(call.Args), len(opts.recipe.paramNames)),
			})
			return true
		}

		// Substitute param -> arg in a clone of the body expression.
		if opts.recipe.hasResult && opts.recipe.bodyExpr != nil {
			substituted, serr := substituteExprForParams(opts.recipe.bodyExpr, opts.recipe.paramNames, call.Args)
			if serr != nil {
				pos := fset.Position(call.Pos())
				refusals = append(refusals, inlineRefusal{
					Site:   fmt.Sprintf("%s:%d", absPath, pos.Line),
					Reason: serr.Error(),
				})
				return true
			}
			if _, deref := substituted.(*ast.StarExpr); deref || needsParens(substituted) {
				substituted = &ast.ParenExpr{X: substituted}
			}
			var rendered bytes.Buffer
			if err := format.Node(&rendered, token.NewFileSet(), substituted); err != nil {
				return refuse(err.Error())
			}
			splice(c, call, rendered.String())
			return true
		}
		// No-result body: only inlineable when the call appears as an
		// ExprStmt by itself; otherwise refuse.
		// We can't easily check the parent here without a parent map, so
		// we render the body-statement source with param substitution and
		// rely on the printer to merge it cleanly.
		stmtSrc, serr := substituteStmtForParams(opts.recipe.bodyStmtSrc, opts.recipe.paramNames, call.Args, fset)
		if serr != nil {
			pos := fset.Position(call.Pos())
			refusals = append(refusals, inlineRefusal{
				Site:   fmt.Sprintf("%s:%d", absPath, pos.Line),
				Reason: serr.Error(),
			})
			return true
		}
		splice(c, call, stmtSrc)
		return true
	}

	rewrittenRoot := astutil.Apply(file, apply, nil)
	if newFile, ok := rewrittenRoot.(*ast.File); ok {
		file = newFile
	}

	if len(refusals) > 0 {
		return nil, 0, false, refusals, nil
	}
	if rewritten == 0 {
		return content, 0, false, nil, nil
	}

	// Render and apply marker substitutions.
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return nil, 0, false, nil, err
	}
	out := buf.Bytes()
	for marker, src := range replacements {
		out = bytes.ReplaceAll(out, []byte(marker), []byte(src))
	}

	// Drop unused imports for the callee package if we converted a
	// qualified call into a bare expression that no longer references
	// the alias.
	formatted, err := format.Source(out)
	if err != nil {
		// Fall back to unformatted bytes.
		formatted = out
	}

	// After inlining, the import may be orphaned.
	removedImp := false
	if pkgAlias != "" && !bytes.Contains(formatted, []byte(pkgAlias+".")) {
		// Reparse and drop the import.
		fset2 := token.NewFileSet()
		file2, perr := parser.ParseFile(fset2, absPath, formatted, parser.ParseComments)
		if perr == nil {
			if astutil.DeleteImport(fset2, file2, opts.calleeImportPath) {
				removedImp = true
				var b2 bytes.Buffer
				if err := format.Node(&b2, fset2, file2); err == nil {
					if f3, err := format.Source(b2.Bytes()); err == nil {
						formatted = f3
					} else {
						formatted = b2.Bytes()
					}
				}
			}
		}
	}

	return formatted, rewritten, removedImp, nil, nil
}

func hasSideEffectArg(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			found = true
			return false
		case *ast.UnaryExpr:
			if node.Op == token.ARROW {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func allocatesArg(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.UnaryExpr:
			if _, ok := node.X.(*ast.CompositeLit); ok && node.Op == token.AND {
				found = true
			}
		case *ast.CompositeLit:
			array, ok := node.Type.(*ast.ArrayType)
			found = found || !ok || array.Len == nil
		}
		return !found
	})
	return found
}

func capturedName(e ast.Expr, locals map[string]bool) string {
	name := ""
	ast.Inspect(e, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if inner := capturedName(sel.X, locals); inner != "" {
				name = inner
			}
			return false
		}
		if ident, ok := n.(*ast.Ident); ok && locals[ident.Name] {
			name = ident.Name
		}
		return name == ""
	})
	return name
}

func substituteExprForParams(body ast.Expr, params []string, args []ast.Expr) (ast.Expr, error) {
	if len(params) != len(args) {
		return nil, fmt.Errorf("arity mismatch: %d params, %d args", len(params), len(args))
	}
	mapping := map[string]ast.Expr{}
	for i, p := range params {
		mapping[p] = args[i]
	}
	cloned := cloneExpr(body)
	cloned = substituteIdentsInExpr(cloned, mapping)
	// Wrap in parens to preserve precedence when spliced into the caller
	// expression.
	if needsParens(body) {
		cloned = &ast.ParenExpr{X: cloned}
	}
	return cloned, nil
}

func substituteStmtForParams(stmtSrc string, params []string, args []ast.Expr, fset *token.FileSet) (string, error) {
	if len(params) != len(args) {
		return "", fmt.Errorf("arity mismatch: %d params, %d args", len(params), len(args))
	}
	// Render each arg to source.
	rendered := make([]string, len(args))
	for i, a := range args {
		var buf bytes.Buffer
		if err := format.Node(&buf, fset, a); err != nil {
			return "", err
		}
		rendered[i] = buf.String()
		if _, deref := a.(*ast.StarExpr); deref || needsParens(a) {
			rendered[i] = "(" + rendered[i] + ")"
		}
	}
	// Do a token-aware identifier replacement by re-parsing the stmt with
	// a placeholder package, walking idents, and rewriting.
	wrapped := "package _p\nfunc _f() {\n" + stmtSrc + "\n}\n"
	fset2 := token.NewFileSet()
	f, err := parser.ParseFile(fset2, "", wrapped, 0)
	if err != nil {
		// Fall back to naive replacement.
		out := stmtSrc
		for i, p := range params {
			out = strings.ReplaceAll(out, p, rendered[i])
		}
		return out, nil
	}
	mapping := map[string]string{}
	for i, p := range params {
		mapping[p] = rendered[i]
	}
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fd.Body == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			if r, has := mapping[ident.Name]; has {
				ident.Name = r
			}
			return true
		})
	}
	// Pretty-print the body back out.
	if len(f.Decls) > 0 {
		fd, ok := f.Decls[0].(*ast.FuncDecl)
		if ok && fd.Body != nil && len(fd.Body.List) > 0 {
			var buf bytes.Buffer
			if err := format.Node(&buf, fset2, fd.Body.List[0]); err == nil {
				return buf.String(), nil
			}
		}
	}
	return stmtSrc, nil
}

func substituteIdentsInExpr(e ast.Expr, mapping map[string]ast.Expr) ast.Expr {
	if e == nil {
		return nil
	}
	rewritten := astutil.Apply(e, func(c *astutil.Cursor) bool {
		ident, ok := c.Node().(*ast.Ident)
		if !ok {
			return true
		}
		if rep, has := mapping[ident.Name]; has {
			c.Replace(cloneExpr(rep))
			return false
		}
		return true
	}, nil)
	if expr, ok := rewritten.(ast.Expr); ok {
		return expr
	}
	return e
}

func cloneExpr(e ast.Expr) ast.Expr {
	if e == nil {
		return nil
	}
	// Re-render and re-parse for a structural clone. ast doesn't ship
	// a deep clone, so a print+parse round-trip is the simplest robust
	// option for the small expressions we handle here.
	fset := token.NewFileSet()
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, e); err != nil {
		return e
	}
	parsed, err := parser.ParseExpr(buf.String())
	if err != nil {
		return e
	}
	return parsed
}

func needsParens(e ast.Expr) bool {
	switch e.(type) {
	case *ast.BinaryExpr, *ast.UnaryExpr:
		return true
	}
	return false
}
