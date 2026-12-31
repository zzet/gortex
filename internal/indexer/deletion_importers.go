package indexer

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// The per-save deletion frontier.
//
// Deleting a file removes the declarations other files bound to. A whole index
// of the tree after the deletion resolves those files' references from their
// own source: a Go call into a package that no longer exists in the
// repository becomes an external terminal (`dep::<import path>::<name>`, its
// `module::` stub, the `external-call::` node), the import edge lands on
// `external::<import path>`, the dataflow rows follow. The per-save engine
// used to park such references under a bare `unresolved::<name>` and drop the
// import edge with the evicted file node: the qualifier the extractor emitted
// is gone, so no later pass could reach the whole index's rows.
//
// The frontier therefore re-derives, from source, every surviving file that
// records an edge into a deleted file's nodes: the same extraction and
// resolution a whole index runs for it. That includes the files the batch
// itself re-reads: one whose content proves inert keeps its stored rows,
// which no longer hold the links the eviction removed.

// deletionImporterFiles returns the absolute paths of the files that record an
// edge into a node of the deleted files (repository-relative paths), and of the
// Solidity files that import a deleted one through others, minus the
// deleted files and paths no longer on disk, along with the reuse keys those
// importers must not reuse and the line bindings an unchanged importer may
// keep when the plain key cannot tell two same-named calls apart. Recording
// those keys before eviction lets the surviving importer reuse its unrelated
// confirmed links without allowing a surviving target of the same shape to
// stand in for a deleted one. The files the batch re-reads are named too: the
// deletion has dropped their links to the gone nodes, and an inert file would
// otherwise keep its stored rows without those links.
//
// A file outside the batch that uses an annotation is not an importer of the file
// that happens to own the shared annotation node: carrySharedAnnotation keeps its
// links, and git often deletes that file before it writes the rest of a checkout.
func (idx *Indexer) deletionImporterFiles(deleted, batch []string) ([]string, map[string]map[reuseKey]struct{}, map[string]map[lineReuseKey]*reuseVal) {
	if idx == nil || len(deleted) == 0 {
		return nil, nil, nil
	}
	graphPaths := make([]string, 0, len(deleted))
	deletedGraph := make(map[string]struct{}, len(deleted))
	for _, rel := range deleted {
		gp := idx.prefixPath(filepath.ToSlash(rel))
		graphPaths = append(graphPaths, gp)
		deletedGraph[gp] = struct{}{}
	}
	nodesByID := make(map[string]*graph.Node)
	deletedTypes := map[string]struct{}{}
	var ids []string
	shared := map[string]struct{}{}
	for _, nodes := range idx.graph.GetFileNodesByPaths(graphPaths) {
		for _, node := range nodes {
			if node != nil && node.ID != "" {
				nodesByID[node.ID] = node
				ids = append(ids, node.ID)
				if node.Name != "" && (node.Kind == graph.KindType || node.Kind == graph.KindInterface) {
					deletedTypes[node.Name] = struct{}{}
				}
				if isSharedAnnotationNode(node) {
					shared[node.ID] = struct{}{}
				}
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	presentByAbs := map[string]bool{}
	poisoned := map[string]map[reuseKey]struct{}{}
	lines := map[string]map[lineReuseKey]*reuseVal{}
	incoming := map[string][]*graph.Edge{}
	ofTheBatch := make(map[string]struct{}, len(batch))
	for _, path := range batch {
		ofTheBatch[idx.prefixPath(idx.relKey(path))] = struct{}{}
	}
	var out []string
	prefix := ""
	if idx.repoPrefix != "" {
		prefix = idx.repoPrefix + "/"
	}
	importerGraph := map[string]string{}
	// addImporter reports whether the importer is still on disk.
	addImporter := func(abs, graphPath string) bool {
		present, checked := presentByAbs[abs]
		if checked {
			return present
		}
		info, err := os.Stat(abs)
		present = err == nil && !info.IsDir()
		// A build that proves its reads records the answer: an importer
		// skipped as gone is a payload that holds none of its rows.
		idx.contentProof.probe(abs, present, true)
		presentByAbs[abs] = present
		if present {
			out = append(out, abs)
			poisoned[abs] = make(map[reuseKey]struct{})
			importerGraph[abs] = graphPath
		}
		return present
	}
	for id, edges := range idx.graph.GetInEdgesByNodeIDs(ids) {
		keepsLinks := map[string]struct{}{}
		if _, ok := shared[id]; ok {
			for _, edge := range edges {
				if edge == nil || edge.Kind != graph.EdgeAnnotated {
					continue
				}
				if _, own := ofTheBatch[edge.FilePath]; !own {
					keepsLinks[edge.FilePath] = struct{}{}
				}
			}
		}
		for _, edge := range edges {
			if edge == nil || edge.FilePath == "" {
				continue
			}
			if _, kept := keepsLinks[edge.FilePath]; kept {
				continue
			}
			if _, gone := deletedGraph[edge.FilePath]; gone {
				continue
			}
			if prefix != "" && !strings.HasPrefix(edge.FilePath, prefix) {
				continue // recorded in another repository
			}
			rel := strings.TrimPrefix(edge.FilePath, prefix)
			abs := filepath.Clean(filepath.Join(idx.rootPath, filepath.FromSlash(rel)))
			if !addImporter(abs, edge.FilePath) {
				continue
			}
			incoming[abs] = append(incoming[abs], edge)
		}
	}
	solidity := slices.DeleteFunc(slices.Clone(graphPaths), func(file string) bool { return !strings.HasSuffix(file, ".sol") })
	for abs, file := range idx.solidityImporters(solidity) {
		addImporter(abs, file)
	}
	if len(out) == 0 {
		return nil, nil, nil
	}
	callerIDs := map[string]struct{}{}
	for _, edges := range incoming {
		for _, edge := range edges {
			if edge.Kind == graph.EdgeCalls && edge.From != "" {
				callerIDs[edge.From] = struct{}{}
			}
		}
	}
	var callerOut map[string][]*graph.Edge
	if len(callerIDs) > 0 {
		ids := make([]string, 0, len(callerIDs))
		for id := range callerIDs {
			ids = append(ids, id)
		}
		callerOut = graph.OutEdgesForNodes(idx.graph, ids)
	}
	unchangedSrc := idx.unchangedImporterSources(out, importerGraph)
	srcLinesByAbs := map[string]*sourceLines{}
	for _, abs := range out {
		src := unchangedSrc[abs]
		var srcLines *sourceLines
		for _, edge := range incoming[abs] {
			if srcLines == nil && len(src) > 0 && edge != nil && edge.Meta != nil && edge.Meta["dispatch"] == "override" {
				srcLines = indexSourceLines(src)
				srcLinesByAbs[abs] = srcLines
			}
			if deletionFanoutShadowed(edge, callerOut[edge.From], nodesByID, srcLines) {
				continue
			}
			recordDeletedReuseKeys(poisoned[abs], edge, nodesByID[edge.To])
		}
	}
	idx.poisonDeletionTypeReceivers(out, importerGraph, deletedTypes, nodesByID, poisoned, lines, unchangedSrc, srcLinesByAbs)
	sort.Strings(out)
	return out, poisoned, lines
}

// poisonDeletionTypeReceivers poisons reuse keys whose receiver type or
// qualifier names a type declared in the deleted files, including a call whose
// target survives but was resolved through that type. It also records the
// line bindings of surviving targets so an unchanged importer can keep a call
// the plain key cannot tell apart from a deleted one.
func (idx *Indexer) poisonDeletionTypeReceivers(importers []string, importerGraph map[string]string, deletedTypes map[string]struct{}, deletedNodes map[string]*graph.Node, poisoned map[string]map[reuseKey]struct{}, lines map[string]map[lineReuseKey]*reuseVal, unchangedSrc map[string][]byte, srcLinesByAbs map[string]*sourceLines) {
	graphPaths := make([]string, 0, len(importers))
	for _, abs := range importers {
		graphPaths = append(graphPaths, importerGraph[abs])
	}
	nodesByPath := idx.graph.GetFileNodesByPaths(graphPaths)
	var nodeIDs []string
	nodesByID := make(map[string]*graph.Node)
	for _, nodes := range nodesByPath {
		for _, node := range nodes {
			if node != nil && node.ID != "" {
				nodeIDs = append(nodeIDs, node.ID)
				nodesByID[node.ID] = node
			}
		}
	}
	outByNode := graph.OutEdgesForNodes(idx.graph, nodeIDs)
	targetIDs := map[string]struct{}{}
	for _, edges := range outByNode {
		for _, edge := range edges {
			if reuseKeyClaimant(edge) {
				if _, known := nodesByID[edge.To]; !known {
					targetIDs[edge.To] = struct{}{}
				}
			}
		}
	}
	if len(targetIDs) > 0 {
		ids := make([]string, 0, len(targetIDs))
		for id := range targetIDs {
			ids = append(ids, id)
		}
		for id, node := range idx.graph.GetNodesByIDs(ids) {
			if node != nil {
				nodesByID[id] = node
			}
		}
	}
	for _, abs := range importers {
		graphPath := importerGraph[abs]
		nodes := nodesByPath[graphPath]
		src := unchangedSrc[abs]
		srcLines := srcLinesByAbs[abs]
		if srcLines == nil {
			srcLines = fanoutSourceLines(nodes, outByNode, src)
		}
		// Confirmed-receiver recovery reads the call line even when the file
		// has no override fan-out. That index is still built once.
		if srcLines == nil && len(src) > 0 && phpConfirmedRecvNeedsSource(nodes, outByNode) {
			srcLines = indexSourceLines(src)
		}
		confirmed := confirmedCallSites(nodes, outByNode, nodesByID, srcLines)
		fieldTypes := phpFieldTypes(nodes, outByNode, nodesByID)
		if len(src) > 0 && languages.IsPHPSourcePath(graphPath) {
			for field, typ := range phpDocPropertyTypes(src) {
				if fieldTypes == nil {
					fieldTypes = map[string][]string{}
				}
				fieldTypes[field] = append(fieldTypes[field], typ)
			}
		}
		lineVals := map[lineReuseKey]*reuseVal{}
		for _, node := range nodes {
			if node == nil {
				continue
			}
			for _, edge := range outByNode[node.ID] {
				if edge == nil || !reuseKeyClaimant(edge) {
					continue
				}
				target := nodesByID[edge.To]
				namedDeleted := edgeNamesDeletedType(edge, target, deletedTypes, fieldTypes)
				if namedDeleted {
					recordDeletedReuseKeys(poisoned[abs], edge, target)
				}
				if edge.Kind != graph.EdgeCalls || edge.Line <= 0 || target == nil || target.Name == "" {
					continue
				}
				if _, gone := deletedNodes[edge.To]; gone || namedDeleted {
					continue
				}
				if isShadowedOverrideDispatchFanout(edge, confirmed, nodesByID) || overrideFanoutBesideBoundCallLines(edge, outByNode[node.ID], nodesByID, srcLines) || !reusableResolvedEdge(edge) {
					continue
				}
				// Plain reuse leaves a self-field call for the Rust scope pass.
				// Line reuse would put the old target back even when this batch
				// changed the file that declares the struct.
				if rustReceiverChain(edge) || idx.rustSelfFieldStructChanged(node, edge) {
					continue
				}
				recv := lineReuseRecv(edge)
				if recv == "" && isSemanticConfirmedCall(edge) {
					recv = recoverPHPConfirmedLineRecv(srcLines, edge.Line, target, fieldTypes)
				}
				key := lineReuseKey{from: edge.From, line: edge.Line, kind: edge.Kind, name: target.Name, recv: recv}
				if cur, seen := lineVals[key]; seen {
					if cur != nil && cur.to != edge.To {
						lineVals[key] = nil
					}
					continue
				}
				lineVals[key] = &reuseVal{
					to: edge.To, target: target, confidence: edge.Confidence, confLabel: edge.ConfidenceLabel,
					origin: edge.Origin, tier: edge.Tier, resolution: reuseResolutionTag(edge),
					semanticMeta: reuseSemanticMeta(edge),
				}
			}
		}
		if len(lineVals) > 0 {
			lines[abs] = lineVals
		}
	}
}

// deletionFanoutShadowed reports an unconfirmed override fan-out whose call
// site has one confirmed call of the same method. A line with more than one
// call of that name keeps the fan-out, so the second call still poisons reuse.
func deletionFanoutShadowed(edge *graph.Edge, outs []*graph.Edge, deletedNodes map[string]*graph.Node, lines *sourceLines) bool {
	if edge == nil || edge.Kind != graph.EdgeCalls || edge.Line <= 0 || edge.Meta == nil {
		return false
	}
	if edge.Meta["dispatch"] != "override" || isSemanticConfirmedCall(edge) {
		return false
	}
	name := ""
	if target := deletedNodes[edge.To]; target != nil {
		name = target.Name
	}
	if name == "" {
		name = lineReuseName(edge, nil)
	}
	if name == "" || lines == nil || lines.methodCallCount(edge.Line, name) != 1 {
		return false
	}
	for _, other := range outs {
		if other == nil || other.Line != edge.Line || !isSemanticConfirmedCall(other) {
			continue
		}
		if _, targetGone := deletedNodes[other.To]; targetGone {
			continue
		}
		if lineReuseName(other, nil) == name {
			return true
		}
	}
	return false
}

// unchangedImporterSources returns disk source for importers whose bytes still
// match the indexed content hash. A file edited in the same batch has new line
// numbers, so its source must not classify the prior edges.
func (idx *Indexer) unchangedImporterSources(importers []string, importerGraph map[string]string) map[string][]byte {
	out := make(map[string][]byte, len(importers))
	reader, ok := idx.graph.(graph.FileMetaPathReader)
	if !ok || len(importers) == 0 {
		return out
	}
	paths := make([]string, 0, len(importers))
	for _, abs := range importers {
		if languages.IsPHPSourcePath(importerGraph[abs]) {
			paths = append(paths, importerGraph[abs])
		}
	}
	if len(paths) == 0 {
		return out
	}
	rows, err := reader.FileMetasByPaths(idx.repoPrefix, paths)
	if err != nil {
		return out
	}
	for _, abs := range importers {
		if !languages.IsPHPSourcePath(importerGraph[abs]) {
			continue
		}
		src, err := os.ReadFile(abs)
		if err != nil {
			continue
		}
		row, found := rows[importerGraph[abs]]
		if !found || row.ContentHash == "" || row.ContentHash != contentHashForSource(src) {
			continue
		}
		out[abs] = src
	}
	return out
}

// phpConfirmedRecvNeedsSource reports a confirmed PHP call whose receiver path
// semantic confirmation cleared. Restoring that path reads the call line.
func phpConfirmedRecvNeedsSource(nodes []*graph.Node, outByNode map[string][]*graph.Edge) bool {
	for _, node := range nodes {
		if node == nil {
			continue
		}
		for _, edge := range outByNode[node.ID] {
			if edge != nil && edge.Kind == graph.EdgeCalls && edge.Line > 0 && isSemanticConfirmedCall(edge) && lineReuseRecv(edge) == "" {
				return true
			}
		}
	}
	return false
}

// phpDocPropertyTypes reads `/** @var T */` on an untyped property. The graph
// does not store that doc type as field_type or a TypedAs edge.
func phpDocPropertyTypes(src []byte) map[string]string {
	var types map[string]string
	lines := strings.Split(string(src), "\n")
	pending := ""
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.Contains(trim, "@var") {
			pending = phpDocVarType(trim)
			continue
		}
		if pending == "" || trim == "" || strings.HasPrefix(trim, "*") || strings.HasPrefix(trim, "//") || strings.HasPrefix(trim, "#") {
			continue
		}
		if name := phpUntypedPropertyName(trim); name != "" {
			if types == nil {
				types = map[string]string{}
			}
			types[name] = pending
		}
		pending = ""
	}
	return types
}

func phpDocVarType(line string) string {
	_, rest, ok := strings.Cut(line, "@var")
	if !ok {
		return ""
	}
	rest = strings.TrimSpace(rest)
	if rest == "" || strings.HasPrefix(rest, "$") {
		return ""
	}
	end := strings.IndexAny(rest, " \t$")
	if end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest)
}

func phpUntypedPropertyName(line string) string {
	for {
		trimmed := line
		for _, mod := range [...]string{"public ", "protected ", "private ", "readonly ", "static ", "var "} {
			if strings.HasPrefix(line, mod) {
				line = strings.TrimSpace(strings.TrimPrefix(line, mod))
			}
		}
		if line == trimmed {
			break
		}
	}
	if !strings.HasPrefix(line, "$") {
		return ""
	}
	name := line[1:]
	if i := strings.IndexAny(name, " \t=;:"); i >= 0 {
		name = name[:i]
	}
	return name
}

func phpFieldTypes(nodes []*graph.Node, outByNode map[string][]*graph.Edge, nodesByID map[string]*graph.Node) map[string][]string {
	var types map[string][]string
	add := func(field, typ string) {
		if field == "" || typ == "" {
			return
		}
		if types == nil {
			types = map[string][]string{}
		}
		types[field] = append(types[field], typ)
	}
	for _, node := range nodes {
		if node == nil || node.Kind != graph.KindField || node.Name == "" {
			continue
		}
		add(node.Name, stringMeta(node.Meta, "field_type"))
		for _, edge := range outByNode[node.ID] {
			if edge == nil || edge.Kind != graph.EdgeTypedAs {
				continue
			}
			if target := nodesByID[edge.To]; target != nil {
				add(node.Name, target.Name)
				continue
			}
			add(node.Name, graph.UnresolvedName(edge.To))
		}
	}
	return types
}

func edgeNamesDeletedType(edge *graph.Edge, _ *graph.Node, deletedTypes map[string]struct{}, fieldTypes map[string][]string) bool {
	if edge == nil || len(deletedTypes) == 0 {
		return false
	}
	if typeRefNamesDeleted(edgeReceiverType(edge), deletedTypes) || typeRefNamesDeleted(stringMeta(edge.Meta, "receiver_type"), deletedTypes) {
		return true
	}
	qual := edgeBindingQualifier(edge)
	for _, field := range [...]string{qual.factory, qual.rustPath, qual.rustReceiver, qual.rustReceiverExpr, qual.storeBinding} {
		if typeRefNamesDeleted(field, deletedTypes) {
			return true
		}
	}
	path := stringMeta(edge.Meta, "php_property_path")
	if path == "" {
		return false
	}
	name := path
	if i := strings.LastIndex(path, "."); i >= 0 {
		name = path[i+1:]
	}
	for _, typ := range fieldTypes[name] {
		if typeRefNamesDeleted(typ, deletedTypes) {
			return true
		}
	}
	return false
}

func typeRefNamesDeleted(ref string, deletedTypes map[string]struct{}) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false
	}
	for _, part := range strings.FieldsFunc(ref, func(r rune) bool {
		return r == '|' || r == '&' || r == ',' || r == '?' || r == '*' || r == '(' || r == ')' || r == '[' || r == ']'
	}) {
		part = strings.TrimSpace(strings.TrimPrefix(part, `\`))
		if i := strings.LastIndexAny(part, `\.`); i >= 0 {
			part = part[i+1:]
		}
		if _, ok := deletedTypes[part]; ok {
			return true
		}
	}
	return false
}

// recordDeletedReuseKeys records the reuse keys that e would claim or poison in
// captureIncrementalState / captureIncrementalStateFromView.
func recordDeletedReuseKeys(keys map[reuseKey]struct{}, e *graph.Edge, target *graph.Node) {
	if !reuseKeyClaimant(e) || target == nil || target.Name == "" {
		return
	}
	keys[plainReuseKey(e, target)] = struct{}{}
	if e.Kind != graph.EdgeCalls || e.Meta == nil {
		return
	}
	addJSScopes := func(name string) {
		if name == "" {
			return
		}
		keys[reuseKey{from: e.From, kind: e.Kind, name: name, jsScope: jsScopeExact}] = struct{}{}
		keys[reuseKey{from: e.From, kind: e.Kind, name: name, jsScope: jsScopeModuleShadow}] = struct{}{}
	}
	if jsOtherShadow(e) {
		addJSScopes(target.Name)
		addJSScopes(stringMeta(e.Meta, graph.JSLexicalRequireLocalMeta))
		return
	}
	if e.Meta["via"] != nil {
		return
	}
	if local, _ := e.Meta[graph.JSBindingNameMeta].(string); local != "" {
		keys[reuseKey{from: e.From, kind: e.Kind, name: local, jsScope: jsScopeExact}] = struct{}{}
		return
	}
	if e.Meta[graph.JSAmbientShadowMeta] == graph.JSShadowModule {
		keys[reuseKey{from: e.From, kind: e.Kind, name: target.Name, jsScope: jsScopeModuleShadow}] = struct{}{}
	}
}

// importerOnDisk reports whether an importer can be read again.
func (idx *Indexer) importerOnDisk(abs string) bool {
	info, err := os.Stat(abs)
	present := err == nil && !info.IsDir()
	// A build that proves its reads records the answer: an importer
	// skipped as gone is a payload that holds none of its rows.
	idx.contentProof.probe(abs, present, true)
	return present
}

// forceReparse reports that filePath must be re-derived from source in this
// batch even when its bytes and stored fingerprints say it is unchanged.
func (idx *Indexer) forceReparse(filePath string) bool {
	return idx.forceReparseDropsResolutions(filePath) ||
		idx.keepsReparseResolutions(filePath) ||
		idx.isDeletionImporter(filePath) ||
		idx.importsDeleted(filePath)
}

func (idx *Indexer) keepsReparseResolutions(filePath string) bool {
	if len(idx.reparseKeepingResolutions) == 0 {
		return false
	}
	_, forced := idx.reparseKeepingResolutions[filepath.Clean(filePath)]
	return forced
}

func (idx *Indexer) deletionBatchPathSet(stale, deleted []string) map[string]struct{} {
	if idx == nil {
		return nil
	}
	out := make(map[string]struct{}, len(stale)+len(deleted))
	for _, path := range append(append([]string(nil), stale...), deleted...) {
		if path == "" {
			continue
		}
		out[idx.graphFilePath(path)] = struct{}{}
	}
	return out
}

// rustSelfFieldStructChanged reports a self-field call whose struct is
// declared in a file this batch rewrites. The field type may have changed,
// so the old line bind must not be restored.
func (idx *Indexer) rustSelfFieldStructChanged(caller *graph.Node, edge *graph.Edge) bool {
	if idx == nil || caller == nil || edge == nil || len(idx.deletionBatchGraphPaths) == 0 || idx.graph == nil {
		return false
	}
	if !strings.HasPrefix(stringMeta(edge.Meta, "rust_recv_expr"), "self.") {
		return false
	}
	owner := stringMeta(caller.Meta, "receiver")
	if owner == "" {
		return false
	}
	callerCrate := rustGraphCrate(caller.FilePath)
	for _, found := range idx.graph.FindNodesByName(owner) {
		if found == nil || found.Language != "rust" || found.Kind != graph.KindType || found.Name != owner {
			continue
		}
		if callerCrate != "" && rustGraphCrate(found.FilePath) != callerCrate {
			continue
		}
		if _, changed := idx.deletionBatchGraphPaths[found.FilePath]; changed {
			return true
		}
	}
	return false
}

// rustReceiverChain reports a call on more than a field of self, such as cell.fg
// or self.cell.fg. A field on the way can go with a deleted file while the method
// stays, so the resolver has to walk the chain again (dropDeletionImporterChains).
func rustReceiverChain(edge *graph.Edge) bool {
	expr := stringMeta(edge.Meta, "rust_recv_expr")
	field, ofSelf := strings.CutPrefix(expr, "self.")
	return expr != "" && (!ofSelf || strings.ContainsAny(field, ".:(#"))
}

func rustGraphCrate(path string) string {
	path = filepath.ToSlash(path)
	if i := strings.Index(path, "/src/"); i >= 0 {
		return path[:i]
	}
	return ""
}

func (idx *Indexer) isDeletionImporter(filePath string) bool {
	if len(idx.deletionImporterKeys) == 0 {
		return false
	}
	_, ok := idx.deletionImporterKeys[filepath.Clean(filePath)]
	return ok
}

func (idx *Indexer) deletedImporterReuseKeys(filePath string) map[reuseKey]struct{} {
	if len(idx.deletionImporterKeys) == 0 {
		return nil
	}
	return idx.deletionImporterKeys[filepath.Clean(filePath)]
}

func (idx *Indexer) deletionLineReuse(stage *incrementalBatchStage) map[lineReuseKey]*reuseVal {
	if idx == nil || stage == nil || len(idx.deletionImporterLines) == 0 || len(stage.reuse) == 0 {
		return nil
	}
	if !stagePriorLinesStable(stage) {
		return nil
	}
	return idx.deletionImporterLines[filepath.Clean(stage.absPath)]
}

func stripLineReuseSemanticMeta(lines map[lineReuseKey]*reuseVal) {
	for _, val := range lines {
		if val == nil {
			continue
		}
		for _, key := range reuseSemanticMetaKeys {
			delete(val.semanticMeta, key)
		}
	}
}

// recoverPHPConfirmedLineRecv restores the property path of a confirmed PHP
// call when semantic confirmation cleared it. The reparsed edge still carries
// that path, so the line bind has to be keyed by the same receiver evidence.
// The property is the one called with this method on the line whose declared
// type is the confirmed target's receiver. An ambiguous line recovers nothing.
func recoverPHPConfirmedLineRecv(lines *sourceLines, line int, target *graph.Node, fieldTypes map[string][]string) string {
	if lines == nil || line <= 0 || target == nil || target.Name == "" || len(fieldTypes) == 0 {
		return ""
	}
	want := ""
	if target.Meta != nil {
		want, _ = target.Meta["receiver"].(string)
	}
	if want == "" {
		return ""
	}
	text := lines.text(line)
	match := ""
	for _, prop := range phpThisPropertyCalls(text, target.Name) {
		if !fieldTypeIs(fieldTypes[prop], want) {
			continue
		}
		if match != "" && match != prop {
			return ""
		}
		match = prop
	}
	if match == "" {
		return ""
	}
	return "php:" + match
}

func fieldTypeIs(types []string, want string) bool {
	for _, typ := range types {
		typ = strings.TrimSpace(strings.TrimPrefix(typ, `\`))
		if i := strings.LastIndexAny(typ, `\.`); i >= 0 {
			typ = typ[i+1:]
		}
		if typ == want {
			return true
		}
	}
	return false
}

// phpThisPropertyCalls returns `$this->prop` names that call method on line.
func phpThisPropertyCalls(line, method string) []string {
	if line == "" || method == "" {
		return nil
	}
	var props []string
	const prefix = "$this->"
	for i := 0; i < len(line); {
		j := strings.Index(line[i:], prefix)
		if j < 0 {
			break
		}
		j += i + len(prefix)
		k := j
		for k < len(line) && identByte(line[k]) {
			k++
		}
		prop := line[j:k]
		rest := strings.TrimLeft(line[k:], " \t")
		if prop != "" && strings.HasPrefix(rest, "->") {
			rest = strings.TrimLeft(rest[2:], " \t")
			if strings.HasPrefix(rest, method) {
				after := rest[len(method):]
				if after == "" || !identByte(after[0]) {
					after = strings.TrimLeft(after, " \t")
					if strings.HasPrefix(after, "(") {
						props = append(props, prop)
					}
				}
			}
		}
		i = k
		if i == j {
			i++
		}
	}
	return props
}

// dispatchDeletionImporterPHP re-runs PHP override dispatch for deletion
// importers. Incremental resolve skips that whole-graph tail, so an untyped
// call the reparse left unresolved would otherwise stay unresolved while a
// fresh index fans it out.
func (idx *Indexer) dispatchDeletionImporterPHP(stages []*incrementalBatchStage) {
	if idx == nil || idx.resolver == nil || len(idx.deletionImporterKeys) == 0 {
		return
	}
	var files []string
	for _, stage := range stages {
		if stage == nil || !languages.IsPHPSourcePath(stage.graphPath) || !idx.isDeletionImporter(stage.absPath) {
			continue
		}
		files = append(files, stage.graphPath)
	}
	idx.dispatchDeletionImporterPHPFiles(files)
}

func (idx *Indexer) dispatchDeletionImporterPHPFiles(files []string) {
	if idx == nil || len(files) == 0 {
		return
	}
	if idx.phpDeletionDispatchOnce {
		for _, file := range files {
			idx.phpDeletionDispatchFiles = appendUniqueSorted(idx.phpDeletionDispatchFiles, file)
		}
		return
	}
	if idx.resolver == nil {
		return
	}
	idx.resolver.ResolvePHPOverrideDispatchInFiles(files)
}

// finishPHPDeletionDispatch runs the held PHP override dispatch once, then
// refreshes the dataflow rows and reference facts that the chunk wrote before
// those fan-out edges existed.
func (idx *Indexer) finishPHPDeletionDispatch() {
	if idx == nil || len(idx.phpDeletionDispatchFiles) == 0 {
		return
	}
	files := idx.phpDeletionDispatchFiles
	idx.phpDeletionDispatchFiles = nil
	if idx.resolver != nil {
		idx.resolver.ResolvePHPOverrideDispatchInFiles(files)
	}
	idx.materializeDataflowParamsForFiles(files)
	idx.persistRefFactsForFiles(files)
}

// noteDeletionImporterPHP remembers PHP deletion importers until the deferred
// resolver catch-up. The batch clears deletionImporters before that catch-up,
// and the catch-up is what actually resolves the reparsed calls.
func (idx *Indexer) noteDeletionImporterPHP(batch *reparsePendingEnrichmentBatch, importers []string) {
	if idx == nil || batch == nil || len(importers) == 0 {
		return
	}
	for _, abs := range importers {
		graphPath := idx.prefixPath(idx.relKey(abs))
		if languages.IsPHPSourcePath(graphPath) {
			batch.phpDeletionDispatchFiles = appendUniqueSorted(batch.phpDeletionDispatchFiles, graphPath)
		}
	}
}

func (idx *Indexer) poisonDeletionImporterReuse(filePath string, reuse map[reuseKey]*reuseVal) {
	if len(reuse) == 0 {
		return
	}
	for k := range idx.deletedImporterReuseKeys(filePath) {
		poisonReuse(reuse, k)
	}
	if !strings.HasSuffix(filePath, ".sol") {
		return
	}
	// A Solidity call is a bare name, and the nearest import that declares it
	// decides. Without the deleted file, another one can be the nearest or the
	// only one left, also for a call that the deleted file was not the target of.
	for key, val := range reuse {
		if val != nil && namedOnly(val.origin) {
			poisonReuse(reuse, key)
		}
	}
	maps.DeleteFunc(idx.deletionImporterLines[filepath.Clean(filePath)], func(_ lineReuseKey, val *reuseVal) bool {
		return val != nil && namedOnly(val.origin)
	})
}

// namedOnly reports a link that rests on a rule for names and not on proof.
func namedOnly(origin string) bool {
	return graph.OriginRank(origin) < graph.OriginRank(graph.OriginASTResolved)
}

// importsDeleted reports that filePath must be re-derived because a file it uses
// is deleted in this batch.
func (idx *Indexer) importsDeleted(filePath string) bool {
	_, saved := idx.savedImporters[filepath.Clean(filePath)]
	return saved || idx.forceReparseDropsResolutions(filePath)
}

// forceReparseDropsResolutions reports a forced re-parse whose prior
// resolutions must not be reused (forcedReparse): stale extractor inputs,
// retried failed JS/TS files, and the unchanged files a per-file delta
// re-derives because the change can move their rows.
func (idx *Indexer) forceReparseDropsResolutions(filePath string) bool {
	if idx.storedLinksOutdated(filePath) {
		return true
	}
	if len(idx.forcedReparse) == 0 {
		return false
	}
	_, forced := idx.forcedReparse[filepath.Clean(filePath)]
	return forced
}

// storedLinksOutdated reports a file whose stored links must not be reused,
// whatever it is read again for.
func (idx *Indexer) storedLinksOutdated(filePath string) bool {
	// An alias pass may stamp its policy while a failed file still holds rows
	// bound under the previous one. Its retry must not reuse them.
	return idx.inputsStaleForFile(idx.relKey(filePath)) || closureJSTSPath(filePath) && idx.hasFileIndexFailure(filePath)
}

// importerKeepsLinks reports a file that is read again only because it imports
// a deleted or an added file: the links that have nothing to do with that file
// stay. A saved importer can be forced too, for example when its extractor has
// changed, and keeps none then. Rust has rules of its own (linksOfDeletionImporter).
func (idx *Indexer) importerKeepsLinks(filePath string) bool {
	if _, saved := idx.savedImporters[filepath.Clean(filePath)]; saved || strings.HasSuffix(filePath, ".rs") || idx.storedLinksOutdated(filePath) {
		return false
	}
	return idx.isDeletionImporter(filePath) || idx.isAddedImporter(filePath)
}

// linksOfDeletionImporter returns what the importer of a deleted file keeps of its reuse.
// For a Rust file whose content is as it was, those are the proven links to Rust files that
// the batch neither deletes nor changes. While a type moves, two files declare it for a moment.
// If its callers are read again just then, because yet another file goes, the rules cannot
// tell the two apart, and the only other type with a method of the name would get the call.
func (idx *Indexer) linksOfDeletionImporter(stage *incrementalBatchStage) map[reuseKey]*reuseVal {
	if _, importer := idx.deletionImporters[stage.graphPath]; !importer || !strings.HasSuffix(stage.graphPath, ".rs") ||
		stage.resolutionStale || !idx.IndexedContentMatches(stage.relPath, stage.src) {
		return nil
	}
	maps.DeleteFunc(stage.reuse, func(_ reuseKey, val *reuseVal) bool {
		if val == nil {
			return false
		}
		file, _, _ := strings.Cut(val.to, "::")
		_, importer := idx.deletionImporters[file]
		_, read := idx.deletionReparsePaths[file]
		return !strings.HasSuffix(file, ".rs") || read && !importer || graph.OriginRank(val.origin) < graph.OriginRank(graph.OriginASTResolved)
	})
	keepOpenLines(stage.reuse, stage.priorPending, nil)
	return stage.reuse
}

// keepOpenLines keeps the open calls of a file whose content is as it was from
// taking the link of another call of their name: the line tells the two apart. A
// line that prior, the links by source node, has the link on too is not open: the
// type check adds the link of a call beside its open reference.
func keepOpenLines(reuse map[reuseKey]*reuseVal, pending []*graph.Edge, prior map[string][]*graph.Edge) {
	for _, open := range pending {
		name := reuseIdentifier(graph.UnresolvedName(open.To))
		val := reuse[reuseKey{from: open.From, kind: open.Kind, recv: edgeReceiverType(open), qualifier: edgeBindingQualifier(open).reuseKey(), name: name}]
		if val != nil && !slices.ContainsFunc(prior[open.From], func(e *graph.Edge) bool {
			return e != nil && e.Kind == open.Kind && e.Line == open.Line && e.To == val.to
		}) {
			val.openAt = append(val.openAt, open.Line)
		}
	}
}

// A field or a factory along a Rust receiver chain can disappear even
// when the method file survives. Recheck just these chains in a deletion
// importer, including one the batch was already going to read. Direct
// links still have the move-window protection of linksOfDeletionImporter.
func (idx *Indexer) dropDeletionImporterChains(stage *incrementalBatchStage) bool {
	if len(stage.reuse) == 0 || !strings.HasSuffix(stage.graphPath, ".rs") {
		return false
	}
	if _, imported := idx.deletionImporters[stage.graphPath]; !imported {
		if _, saved := idx.savedImporters[filepath.Clean(stage.absPath)]; !saved {
			return false
		}
	}
	before := len(stage.reuse)
	for _, e := range extractionEdges(stage.result) {
		if e.Kind != graph.EdgeCalls || e.Meta["rust_recv_expr"] == nil {
			continue
		}
		delete(stage.reuse, reuseKey{
			from: e.From, kind: e.Kind, recv: edgeReceiverType(e),
			qualifier: edgeBindingQualifier(e).reuseKey(), name: reuseIdentifier(graph.UnresolvedName(e.To)),
		})
	}
	return len(stage.reuse) != before
}

// withoutEdgesRecordedAt drops, from an in-edge index, the edges recorded at
// the given graph paths.
func withoutEdgesRecordedAt(in map[string][]*graph.Edge, paths map[string]struct{}) map[string][]*graph.Edge {
	if len(paths) == 0 || len(in) == 0 {
		return in
	}
	out := make(map[string][]*graph.Edge, len(in))
	for id, edges := range in {
		kept := edges[:0:0]
		for _, e := range edges {
			if e != nil {
				if _, reparsed := paths[e.FilePath]; reparsed {
					continue
				}
			}
			kept = append(kept, e)
		}
		out[id] = kept
	}
	return out
}
