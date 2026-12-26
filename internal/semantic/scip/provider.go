package scip

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/semantic"
)

// Provider runs a SCIP indexer and imports the results into the graph.
type Provider struct {
	command   string
	args      []string
	languages []string
	logger    *zap.Logger
	// definitionsOnly runs the fast path: ingest only definition
	// occurrences (the symbol map + coverage) and skip the expensive
	// reference-edge pass. Used for the C# / .NET coverage helper,
	// where compiler-grade symbol coverage is wanted without paying
	// for full reference resolution.
	definitionsOnly bool
}

// scipIndexerWaitDelay bounds how long a stopped indexer run waits for its
// output to close after the indexer's processes have been killed.
const scipIndexerWaitDelay = 5 * time.Second

var _ semantic.ContextEnricher = (*Provider)(nil)
var _ semantic.PreselectionDeadlineEnricher = (*Provider)(nil)

// NewProvider creates a SCIP provider for the given command and languages.
func NewProvider(command string, args []string, languages []string, _ int, logger *zap.Logger) *Provider {
	return &Provider{
		command:   command,
		args:      args,
		languages: languages,
		logger:    logger,
	}
}

// WithDefinitionsOnly enables the definitions-only fast path: the
// provider ingests only definition occurrences (symbol map + coverage)
// and skips the reference-edge pass. Builder-style.
func (p *Provider) WithDefinitionsOnly() *Provider {
	p.definitionsOnly = true
	return p
}

func (p *Provider) Name() string        { return "scip-" + p.languages[0] }
func (p *Provider) Languages() []string { return p.languages }
func (p *Provider) Close() error        { return nil }

func (p *Provider) UsePreselectionDeadline() {}

func (p *Provider) Available() bool {
	_, err := exec.LookPath(p.command)
	return err == nil
}

func (p *Provider) Enrich(g graph.Store, repoRoot string) (*semantic.EnrichResult, error) {
	return p.EnrichRepoContext(context.Background(), g, "", repoRoot, nil)
}

func (p *Provider) EnrichRepo(g graph.Store, repoPrefix, repoRoot string) (*semantic.EnrichResult, error) {
	return p.EnrichRepoContext(context.Background(), g, repoPrefix, repoRoot, nil)
}

// EnrichRepoContext makes both the external indexer and the in-process import
// part of the Manager-owned lifecycle. CommandContext terminates the child on
// cancellation; the graph import checks ctx before it begins mutating.
func (p *Provider) EnrichRepoContext(ctx context.Context, g graph.Store, repoPrefix, repoRoot string, _ semantic.EnrichDeadlinePolicy) (*semantic.EnrichResult, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}

	// Run the SCIP indexer.
	indexFile, err := p.runIndexerContext(ctx, repoRoot)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return scipPartialResult(p, start, ctxErr), nil
		}
		return nil, fmt.Errorf("scip indexer failed: %w", err)
	}
	defer func() { _ = os.RemoveAll(filepath.Dir(indexFile)) }()

	// Parse the SCIP index.
	index, err := ParseSCIPFile(indexFile)
	if err != nil {
		return nil, fmt.Errorf("scip parse failed: %w", err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return scipPartialResult(p, start, ctxErr), nil
	}

	// Build symbol map and enrich the graph. The graph phase runs inside the
	// pass's apply fence: a repository withdrawn for removal is not written.
	var result *semantic.EnrichResult
	if !semantic.AdmitApply(ctx, func() { result = p.enrichFromIndexScoped(g, index, repoPrefix, repoRoot) }) {
		return scipPartialResult(p, start, semantic.ErrApplyWithdrawn), nil
	}
	result.Provider = p.Name()
	result.Language = p.languages[0]
	result.DurationMs = time.Since(start).Milliseconds()

	return result, nil
}

func scipPartialResult(p *Provider, start time.Time, err error) *semantic.EnrichResult {
	result := &semantic.EnrichResult{
		Provider:    p.Name(),
		Language:    p.languages[0],
		DurationMs:  time.Since(start).Milliseconds(),
		Partial:     true,
		AbortReason: err.Error(),
		BoundReason: semantic.EnrichBoundBudget,
	}
	return result
}

func (p *Provider) EnrichFile(g graph.Store, repoRoot, filePath string) (*semantic.EnrichResult, error) {
	// SCIP doesn't support incremental indexing well — re-run full enrichment.
	// For large repos, this should be gated by the watch debounce.
	return nil, nil
}

func (p *Provider) runIndexerContext(ctx context.Context, repoRoot string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "gortex-scip-*")
	if err != nil {
		return "", err
	}

	outputPath := filepath.Join(tmpDir, "index.scip")

	// Some indexers ignore --output and drop index.scip/dump.scip in the
	// repository root instead. Only a fallback this run produced may be
	// taken as its output: one that predates the run is the user's file, so
	// record its FileInfo now to tell an untouched file from one the
	// indexer rewrote in place.
	alternatives := []string{
		filepath.Join(repoRoot, "index.scip"),
		filepath.Join(repoRoot, "dump.scip"),
	}
	before := make(map[string]os.FileInfo, len(alternatives))
	for _, alt := range alternatives {
		if info, err := os.Stat(alt); err == nil {
			before[alt] = info
		}
	}

	args := indexerArgs(p.args, outputPath)

	// The indexer is often a launcher (a .cmd file, npm's wrapper for a Node
	// program) with the real tool as its child. Stopping the run must stop
	// the tool too, and must not wait for it: ProcessTree kills every process
	// the indexer started, and WaitDelay bounds the wait on output a stray
	// descendant may still hold open. Close then ends anything still running,
	// such as a tool whose launcher exited first, before the run's temporary
	// directory is removed.
	cmd := exec.CommandContext(ctx, p.command, args...)
	platform.ConfigureBackgroundCommand(cmd)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "SCIP_OUTPUT="+outputPath)
	cmd.WaitDelay = scipIndexerWaitDelay
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	tree := platform.NewProcessTree(cmd)
	err = tree.Start()
	if err == nil {
		err = cmd.Wait()
		tree.Close()
	}
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", fmt.Errorf("%s failed: %w\noutput: %s", p.command, err, output.String())
	}

	if _, err := os.Stat(outputPath); err == nil {
		return outputPath, nil
	}

	// The indexer used a different output convention: copy a fallback this
	// run produced into the temp dir. A fallback is this run's output when
	// it appeared now, or when it predates the run but the indexer rewrote
	// it in place — such a tool may keep the same file, so identity alone
	// cannot tell, and size or mtime must differ too. An untouched
	// pre-existing file is the user's and stays ignored.
	for _, alt := range alternatives {
		after, err := os.Stat(alt)
		if err != nil {
			continue
		}
		beforeInfo, existed := before[alt]
		if existed && os.SameFile(beforeInfo, after) &&
			after.Size() == beforeInfo.Size() && after.ModTime().Equal(beforeInfo.ModTime()) {
			continue
		}
		data, err := os.ReadFile(alt)
		if err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", fmt.Errorf("read scip fallback output %s: %w", alt, err)
		}
		if err := os.WriteFile(outputPath, data, 0644); err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", fmt.Errorf("copy scip fallback output %s to %s: %w", alt, outputPath, err)
		}
		if existed {
			// The file was the user's before the run and the indexer
			// rewrote it: the copy is taken, the file itself is left
			// in place.
			return outputPath, nil
		}
		// The original is removed only after the copy succeeds, so a
		// failed copy never loses the index. A failed removal leaves a
		// valid index in hand, so it warns instead of failing the run.
		if err := os.Remove(alt); err != nil {
			if p.logger != nil {
				p.logger.Warn("scip: copied fallback output but could not remove the original; continuing with the copy",
					zap.String("path", alt),
					zap.String("output", outputPath),
					zap.Error(err),
				)
			}
			return outputPath, nil
		}
		return outputPath, nil
	}
	_ = os.RemoveAll(tmpDir)
	return "", fmt.Errorf("scip output not found at %s", outputPath)
}

// outputPlaceholder in a provider's args stands for the path the index must
// be written to. Most SCIP indexers take that path as "--output <file>", which
// is appended when no argument names it; one that spells the flag differently,
// such as scip-clang's "--index-output-path", writes it as
// "--index-output-path={output}".
const outputPlaceholder = "{output}"

// indexerArgs returns the indexer's command-line arguments for one run.
func indexerArgs(configured []string, outputPath string) []string {
	args := make([]string, 0, len(configured)+2)
	placed := false
	for _, arg := range configured {
		if strings.Contains(arg, outputPlaceholder) {
			arg = strings.ReplaceAll(arg, outputPlaceholder, outputPath)
			placed = true
		}
		args = append(args, arg)
	}
	if !placed {
		args = append(args, "--output", outputPath)
	}
	return args
}

// enrichFromIndex maps SCIP data to the Gortex graph.
func (p *Provider) enrichFromIndex(g graph.Store, index *SCIPIndex, repoRoot string) *semantic.EnrichResult {
	return p.enrichFromIndexScoped(g, index, "", repoRoot)
}

func (p *Provider) enrichFromIndexScoped(g graph.Store, index *SCIPIndex, repoPrefix, repoRoot string) *semantic.EnrichResult {
	result := &semantic.EnrichResult{}
	symMap := semantic.NewSymbolMap()
	nodesByFile, nodesByID := scipNodesForDocuments(g, index, repoPrefix, p.languages)

	// Phase 1: Build symbol mapping from definitions.
	//
	// Coverage counts graph nodes, not definitions: an index names a method
	// and each of its parameters, and lists a file once per project that
	// compiles it, so several definitions land on one node.
	covered := make(map[string]struct{})
	// containerSymbols lists, per type or namespace node, the symbols mapped
	// to it, so a C++ class body's declarations of its own members are not
	// read as the class referring to them.
	containerSymbols := make(map[string][]string)
	// defined holds every symbol the index defines somewhere; a C or C++
	// symbol it only references is resolved against the whole graph below.
	defined := make(map[string]struct{})
	hasCxx := false
	for _, doc := range index.Documents {
		relPath := scipGraphPath(repoPrefix, doc.RelativePath)
		for _, occ := range doc.Occurrences {
			if !occ.IsDefinition() || isDocumentLocalSymbol(occ.Symbol) {
				continue
			}
			defined[occ.Symbol] = struct{}{}
			var cxxSym cxxSymbol
			cxx := isCxxSymbol(occ.Symbol)
			if cxx {
				hasCxx = true
				var ok bool
				if cxxSym, ok = parseCxxSymbol(occ.Symbol); !ok {
					// A file, a local, a member of a function: no graph node.
					continue
				}
			}
			line := occ.StartLine()
			var node *graph.Node
			if paramKind, paramName, ok := scipParameterSymbol(occ.Symbol); ok && !cxx {
				// A parameter is mapped to its own node or to none: the
				// declaration it belongs to must not stand in for it.
				node = matchSCIPParameterNode(nodesByFile[relPath], line, paramKind, paramName)
			} else {
				container := scipSymbolNamesContainer(occ.Symbol)
				node = matchSCIPNodeByLine(nodesByFile[relPath], line, true)
				if node != nil && !container && isContainerNodeKind(node.Kind) {
					// The symbol is a member and the only node on its line is the
					// type or namespace around it: the graph has no node for this
					// member. The container must not stand in for it, and neither
					// may a same-named member elsewhere in the file — with a single
					// implementing class, the name lookup below would hand the
					// interface's member to that class's method.
					continue
				}
				if cxx && node != nil && node.Name != cxxSym.name && !misnamedCxxType(node, cxxSym, line) {
					// The smallest node on a C++ definition line is often
					// something else: the class around a typedef that
					// GENERATED_BODY() declares on the same line, or the
					// function around a local type. Only a node of the
					// symbol's own name stands for it.
					node = nil
				}
				if node == nil {
					// Try by name.
					symName := extractSymbolName(occ.Symbol)
					if cxx {
						symName = cxxSym.name
					}
					if symName != "" {
						node = matchSCIPNodeByName(nodesByFile[relPath], symName, container)
					}
				}
			}
			if node != nil {
				symMap.Add(occ.Symbol, node.ID)
				covered[node.ID] = struct{}{}
				if cxx && isContainerNodeKind(node.Kind) {
					containerSymbols[node.ID] = append(containerSymbols[node.ID], occ.Symbol)
				}
			}
		}
	}
	result.SymbolsCovered = len(covered)
	if hasCxx {
		resolveCxxReferencedSymbols(g, index, defined, symMap, nodesByID)
	}

	// Count total symbols through language predicates. A provider language list
	// is tiny, and each store evaluates it without materializing unrelated nodes.
	seenLanguages := make(map[string]struct{}, len(p.languages))
	for _, language := range p.languages {
		if language == "" {
			continue
		}
		if _, duplicate := seenLanguages[language]; duplicate {
			continue
		}
		seenLanguages[language] = struct{}{}
		for _, n := range g.GetRepoNodesByLanguage(repoPrefix, language) {
			if n != nil && n.Kind != graph.KindFile && n.Kind != graph.KindImport {
				result.SymbolsTotal++
			}
		}
	}

	if result.SymbolsTotal > 0 {
		result.CoveragePercent = float64(result.SymbolsCovered) / float64(result.SymbolsTotal) * 100
	}

	// Definitions-only fast path: the symbol map + coverage are done;
	// skip the per-reference node lookup and edge resolution.
	if p.definitionsOnly {
		if p.logger != nil {
			p.logger.Debug("scip: definitions-only fast path; skipping reference pass",
				zap.Int("symbols_covered", result.SymbolsCovered))
		}
		return result
	}

	type referenceCandidate struct {
		refNode   *graph.Node
		defNodeID string
		filePath  string
		line      int
		cxx       bool
	}
	var references []referenceCandidate
	type implementationCandidate struct {
		implID  string
		ifaceID string
		kind    graph.EdgeKind
	}
	var implementations []implementationCandidate
	var endpoints []graph.EdgeEndpoint

	// Collect exact reference and implementation endpoint frontiers first. One
	// predicate-shaped lookup below replaces point adjacency reads per SCIP
	// occurrence and per relationship.
	for _, doc := range index.Documents {
		relPath := scipGraphPath(repoPrefix, doc.RelativePath)
		for _, occ := range doc.Occurrences {
			if occ.IsDefinition() || isDocumentLocalSymbol(occ.Symbol) {
				continue
			}

			// Find the Gortex node at the reference site.
			refLine := occ.StartLine()
			refNode := matchSCIPNodeByLine(nodesByFile[relPath], refLine, false)
			if refNode == nil {
				continue
			}

			// Find the Gortex node for the definition being referenced.
			defNodeID, ok := symMap.GortexID(occ.Symbol)
			if !ok {
				continue
			}
			if declaresOwnMember(containerSymbols[refNode.ID], occ.Symbol) {
				// A class body declaring one of its own members, which C++
				// indexes record as a reference to the member's definition.
				continue
			}
			references = append(references, referenceCandidate{refNode: refNode, defNodeID: defNodeID, filePath: relPath, line: refLine, cxx: isCxxSymbol(occ.Symbol)})
			endpoints = append(endpoints, graph.EdgeEndpoint{From: refNode.ID, To: defNodeID})
		}
	}

	var ancestry map[string]map[string]struct{}
	if hasCxx {
		ancestry = cxxAncestry(index)
	}
	seenImplementation := make(map[implementationCandidate]struct{})
	for _, doc := range index.Documents {
		for _, sym := range doc.Symbols {
			implID, ok := symMap.GortexID(sym.Symbol)
			if !ok {
				continue
			}
			for _, rel := range implementationRelationships(sym, ancestry) {
				ifaceID, ok := symMap.GortexID(rel.symbol)
				if !ok || ifaceID == implID {
					continue
				}
				candidate := implementationCandidate{implID: implID, ifaceID: ifaceID, kind: rel.kind}
				if _, duplicate := seenImplementation[candidate]; duplicate {
					continue
				}
				seenImplementation[candidate] = struct{}{}
				implementations = append(implementations, candidate)
				endpoints = append(endpoints, graph.EdgeEndpoint{From: implID, To: ifaceID})
			}
		}
	}

	candidates := graph.LookupEdgeCandidates(g, endpoints, nil)
	var confirmedEdges []*graph.Edge
	var addedEdges []*graph.Edge

	// Phase 2: Process reference occurrences — confirm/add edges.
	for _, ref := range references {
		// Determine edge kind from context.
		kind := inferEdgeKind(ref.refNode, nodesByID[ref.defNodeID])
		if ref.cxx && kind == graph.EdgeCalls && isContainerNodeKind(ref.refNode.Kind) {
			// A class or namespace body names a function without calling it
			// from any function of its own: a friend declaration, a member
			// pointer, a default member initializer.
			kind = graph.EdgeReferences
		}
		existing := candidates.Endpoint(ref.refNode.ID, ref.defNodeID)
		if existing != nil && existing.Confidence < 1.0 {
			semantic.ConfirmEdge(existing, p.Name())
			confirmedEdges = append(confirmedEdges, existing)
			result.EdgesConfirmed++
		}
		// A "spawns" companion at this same site does not stand in for the
		// call. An awaited call carries one beside its "calls" edge, and when
		// the extractor could not type the receiver the companion can be bound
		// while the call is still a placeholder. Callers are read from "calls"
		// edges, so settling for the companion left the compiler-proven call
		// out of every who-calls answer. Any other existing edge stands: a
		// "references" edge to a function passed as a callback is what the
		// index's reference means there, and SCIP proves a reference, not an
		// invocation.
		spawnsCompanion := existing != nil && kind == graph.EdgeCalls && existing.Kind == graph.EdgeSpawns && existing.Line == ref.line
		if existing != nil && !spawnsCompanion {
			continue
		}
		if kind == graph.EdgeCalls {
			if call := candidates.EndpointKind(ref.refNode.ID, ref.defNodeID, graph.EdgeCalls); call != nil {
				if call.Confidence < 1.0 {
					semantic.ConfirmEdge(call, p.Name())
					confirmedEdges = append(confirmedEdges, call)
					result.EdgesConfirmed++
				}
				continue
			}
		}
		if kind != "" {
			edge := semantic.NewSemanticEdge(ref.refNode.ID, ref.defNodeID, kind, ref.filePath, ref.line, p.Name())
			addedEdges = append(addedEdges, edge)
			candidates.Add(edge)
			result.EdgesAdded++
		}
	}

	// Phase 3: Process implementation relationships.
	for _, implementation := range implementations {
		existing := candidates.EndpointKind(implementation.implID, implementation.ifaceID, implementation.kind)
		if existing != nil {
			semantic.ConfirmEdge(existing, p.Name())
			confirmedEdges = append(confirmedEdges, existing)
			result.EdgesConfirmed++
		} else if implNode := nodesByID[implementation.implID]; implNode != nil {
			edge := semantic.NewSemanticEdge(implementation.implID, implementation.ifaceID, implementation.kind,
				implNode.FilePath, implNode.StartLine, p.Name())
			addedEdges = append(addedEdges, edge)
			candidates.Add(edge)
			result.EdgesAdded++
		}
	}

	// Phase 4: Enrich node metadata from symbol documentation.
	// Collect stamped nodes and round-trip them through the store at the
	// end — EnrichNodeMeta mutates Node.Meta in place, which does not
	// persist on disk backends (GetNode returns a per-call copy). See
	// semantic.EnrichNodeMeta.
	stampedNodes := make(map[string]*graph.Node)
	for _, doc := range index.Documents {
		for _, sym := range doc.Symbols {
			nodeID, ok := symMap.GortexID(sym.Symbol)
			if !ok {
				continue
			}
			node := nodesByID[nodeID]
			if node == nil {
				continue
			}

			if len(sym.Documentation) > 0 {
				// Parse type info from hover documentation.
				typeInfo := extractTypeFromDocs(sym.Documentation)
				if typeInfo != "" {
					semantic.EnrichNodeMeta(node, "semantic_type", typeInfo, p.Name())
					result.NodesEnriched++
					stampedNodes[node.ID] = node
				}
			}
		}
	}
	nodeBatch := make([]*graph.Node, 0, len(stampedNodes))
	for _, node := range stampedNodes {
		nodeBatch = append(nodeBatch, node)
	}
	if len(nodeBatch) > 0 || len(addedEdges) > 0 {
		g.AddBatch(nodeBatch, addedEdges)
	}
	if len(confirmedEdges) > 0 {
		if persister, ok := g.(graph.EdgeMetaBatchPersister); ok {
			persister.PersistEdgeAttributesBatch(confirmedEdges)
		} else {
			// Core in-memory edges are live pointers. Adapter stores without the
			// optional attribute capability retain compatibility through one
			// batched upsert, never a persistence call per occurrence.
			g.AddBatch(nil, confirmedEdges)
		}
	}

	return result
}

var scipMatchNodeKinds = []graph.NodeKind{
	graph.KindPackage, graph.KindFunction, graph.KindMethod, graph.KindType,
	graph.KindInterface, graph.KindVariable, graph.KindContract, graph.KindField,
	graph.KindParam, graph.KindClosure, graph.KindLocal, graph.KindBuiltin,
	graph.KindConstant, graph.KindEnumMember, graph.KindGenericParam, graph.KindModule,
	graph.KindTable, graph.KindColumn, graph.KindConfigKey, graph.KindFlag,
	graph.KindEvent, graph.KindMigration, graph.KindFixture, graph.KindTodo,
	graph.KindTeam, graph.KindRelease, graph.KindLicense, graph.KindString,
	graph.KindResource, graph.KindKustomization, graph.KindImage, graph.KindArtifact,
	graph.KindDoc, graph.KindRationale, graph.KindTopic, graph.KindMacro,
	graph.KindContractBridge,
}

func scipNodesForDocuments(g graph.Store, index *SCIPIndex, repoPrefix string, languages []string) (map[string][]*graph.Node, map[string]*graph.Node) {
	fileSet := make(map[string]struct{}, len(index.Documents))
	files := make([]string, 0, len(index.Documents))
	for _, doc := range index.Documents {
		graphPath := scipGraphPath(repoPrefix, doc.RelativePath)
		if graphPath == "" {
			continue
		}
		if _, duplicate := fileSet[graphPath]; duplicate {
			continue
		}
		fileSet[graphPath] = struct{}{}
		files = append(files, graphPath)
	}
	var nodes []*graph.Node
	if finder, ok := g.(graph.NodesInFilesByKindFinder); ok {
		nodes = finder.NodesInFilesByKind(files, scipMatchNodeKinds)
	} else {
		seenLanguages := make(map[string]struct{}, len(languages))
		for _, language := range languages {
			if language == "" {
				continue
			}
			if _, duplicate := seenLanguages[language]; duplicate {
				continue
			}
			seenLanguages[language] = struct{}{}
			for _, node := range g.GetNodesByLanguage(language) {
				if node != nil {
					if _, wanted := fileSet[node.FilePath]; wanted {
						nodes = append(nodes, node)
					}
				}
			}
		}
	}
	byFile := make(map[string][]*graph.Node, len(files))
	byID := make(map[string]*graph.Node, len(nodes))
	for _, node := range nodes {
		if node == nil {
			continue
		}
		byFile[node.FilePath] = append(byFile[node.FilePath], node)
		byID[node.ID] = node
	}
	return byFile, byID
}

// scipGraphPath turns a document's relative_path into the graph's file path.
//
// relative_path is relative to the root the indexer ran in, and the provider
// runs every indexer with the repository root as its working directory, so the
// graph path is the repo prefix joined to it — always. A path that happens to
// begin with the prefix is not one that already carries it: a repository with a
// top-level folder named after itself (a solution folder named for the product)
// has files at <prefix>/<prefix>/…, and returning such a path unchanged filed
// them one level too high, where nothing matched.
//
// The separator is normalised by hand rather than through filepath: an index
// written on Windows uses backslashes, and it may be read on any host.
func scipGraphPath(repoPrefix, relativePath string) string {
	path := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(relativePath, `\`, "/")))
	if path == "." || path == "" {
		return ""
	}
	if repoPrefix == "" {
		return path
	}
	return repoPrefix + "/" + strings.TrimPrefix(path, "/")
}

// matchSCIPNodeByLine finds the smallest node containing a line.
//
// With declaration set the line is where a symbol other than a parameter is
// defined. Parameter nodes are then passed over: a parameter spans the one line
// it is written on, usually the line of the method or generic type it belongs
// to, so it is the smallest node there and would take that declaration's
// symbol — and with it every call and "implements" the index records for the
// declaration. A declaration may also sit up to two lines from its node (an
// attribute or a doc comment in between), so the nearest node is accepted.
func matchSCIPNodeByLine(nodes []*graph.Node, line int, declaration bool) *graph.Node {
	var best *graph.Node
	bestSize := int(^uint(0) >> 1)
	for _, n := range nodes {
		if n.Kind == graph.KindFile || n.Kind == graph.KindImport {
			continue
		}
		if declaration && isParameterNodeKind(n.Kind) {
			continue
		}
		if n.StartLine <= line && line <= n.EndLine {
			size := n.EndLine - n.StartLine
			if size < bestSize {
				best = n
				bestSize = size
			}
		}
	}
	if best != nil || !declaration {
		return best
	}
	bestDistance := int(^uint(0) >> 1)
	for _, node := range nodes {
		if node == nil || node.Kind == graph.KindFile || node.Kind == graph.KindImport || isParameterNodeKind(node.Kind) {
			continue
		}
		distance := node.StartLine - line
		if distance < 0 {
			distance = -distance
		}
		if distance < bestDistance {
			best = node
			bestDistance = distance
		}
	}
	if bestDistance > 2 {
		return nil
	}
	return best
}

// matchSCIPNodeByName finds the one node of a file that a symbol can only mean
// by its name: the same kind of thing (container or member) and the only node
// of that kind so named. Several classes of one file routinely declare the same
// method name, and taking the first would hand one class's method the facts the
// index recorded for another's — or for an interface member the graph has no
// node for at all. An ambiguous name therefore matches nothing. Parameter nodes
// are not candidates: a parameter symbol is matched by matchSCIPParameterNode.
func matchSCIPNodeByName(nodes []*graph.Node, name string, container bool) *graph.Node {
	var found *graph.Node
	for _, node := range nodes {
		if node == nil || node.Name != name || isContainerNodeKind(node.Kind) != container || isParameterNodeKind(node.Kind) {
			continue
		}
		if found != nil {
			return nil
		}
		found = node
	}
	return found
}

// matchSCIPParameterNode finds the node a parameter symbol names: a node of
// that kind, on that line, with that name. The parameters of one declaration
// usually share a line, so the line alone cannot tell them apart.
func matchSCIPParameterNode(nodes []*graph.Node, line int, kind graph.NodeKind, name string) *graph.Node {
	for _, node := range nodes {
		if node != nil && node.Kind == kind && node.Name == name && node.StartLine <= line && line <= node.EndLine {
			return node
		}
	}
	return nil
}

// scipParameterSymbol reports whether a SCIP symbol names a parameter or a type
// parameter and, if so, the kind of node it can only mean and its name. The
// schema writes a parameter descriptor "(name)" and a type parameter "[name]",
// with the name in backticks when it is not a plain identifier. A method ends
// "()." and so is neither.
func scipParameterSymbol(symbol string) (graph.NodeKind, string, bool) {
	var kind graph.NodeKind
	var open byte
	switch {
	case strings.HasSuffix(symbol, ")"):
		kind, open = graph.KindParam, '('
	case strings.HasSuffix(symbol, "]"):
		kind, open = graph.KindGenericParam, '['
	default:
		return "", "", false
	}
	body := symbol[:len(symbol)-1]
	if strings.HasSuffix(body, "`") {
		start := strings.LastIndexByte(body[:len(body)-1], '`')
		if start < 1 || body[start-1] != open {
			return "", "", false
		}
		return kind, body[start+1 : len(body)-1], true
	}
	start := strings.LastIndexByte(body, open)
	if start < 0 || start == len(body)-1 {
		return "", "", false
	}
	return kind, body[start+1:], true
}

// isParameterNodeKind reports whether a graph node is the kind of thing a
// "(name)" or "[name]" symbol names.
func isParameterNodeKind(kind graph.NodeKind) bool {
	return kind == graph.KindParam || kind == graph.KindGenericParam
}

// scipSymbolNamesContainer reports whether a SCIP symbol names a type or a
// namespace rather than a member of one. The schema's last descriptor suffix
// says which: "#" closes a type, "/" a namespace; a method ends "().", a term
// ".", a parameter ")", a type parameter "]".
func scipSymbolNamesContainer(symbol string) bool {
	return strings.HasSuffix(symbol, "#") || strings.HasSuffix(symbol, "/")
}

// isContainerNodeKind reports whether a graph node is the kind of thing a
// "#" or "/" symbol names.
func isContainerNodeKind(kind graph.NodeKind) bool {
	switch kind {
	case graph.KindType, graph.KindInterface, graph.KindPackage, graph.KindModule:
		return true
	}
	return false
}

// isDocumentLocalSymbol reports whether a SCIP symbol is scoped to the one
// document it appears in. The schema spells such a symbol "local <id>" and
// indexers restart the ids in every document, so "local 7" in one file and
// "local 7" in another are unrelated: a local variable here, a lambda parameter
// there. Keying them in the repository-wide symbol map joins every file's
// locals to whichever file was read last, and a reference to one then becomes a
// compiler-grade "calls" edge from its enclosing method to an unrelated method
// in another file. Locals are not graph nodes, so there is nothing for them to
// confirm; they are left out of the import entirely.
func isDocumentLocalSymbol(symbol string) bool {
	return strings.HasPrefix(symbol, "local ")
}

// inferEdgeKind determines the edge kind from the node types.
func inferEdgeKind(from, to *graph.Node) graph.EdgeKind {
	if to == nil {
		return ""
	}
	switch to.Kind {
	case graph.KindFunction, graph.KindMethod:
		return graph.EdgeCalls
	case graph.KindType, graph.KindInterface:
		if from.Kind == graph.KindFunction || from.Kind == graph.KindMethod {
			return graph.EdgeReferences
		}
		return graph.EdgeReferences
	default:
		return graph.EdgeReferences
	}
}

// extractSymbolName extracts the short symbol name from a SCIP symbol URI.
// SCIP symbols look like: "scip-go gomod github.com/foo/bar v1.0.0 pkg/Foo.Bar()."
func extractSymbolName(symbol string) string {
	parts := strings.Fields(symbol)
	if len(parts) == 0 {
		return ""
	}
	last := parts[len(parts)-1]
	// Remove trailing punctuation.
	last = strings.TrimRight(last, "().")
	// Extract the last component after '/'.
	if idx := strings.LastIndex(last, "/"); idx >= 0 {
		last = last[idx+1:]
	}
	// Extract after '.' or '#'.
	if idx := strings.LastIndex(last, "."); idx >= 0 {
		last = last[idx+1:]
	}
	if idx := strings.LastIndex(last, "#"); idx >= 0 {
		last = last[idx+1:]
	}
	return last
}

// extractTypeFromDocs extracts type information from SCIP documentation strings.
func extractTypeFromDocs(docs []string) string {
	for _, doc := range docs {
		// SCIP documentation often contains the type signature as the first line.
		lines := strings.SplitN(doc, "\n", 2)
		if len(lines) > 0 {
			line := strings.TrimSpace(lines[0])
			// Look for Go-style type signatures.
			if strings.HasPrefix(line, "func ") ||
				strings.HasPrefix(line, "type ") ||
				strings.HasPrefix(line, "var ") ||
				strings.HasPrefix(line, "const ") {
				return line
			}
			// Look for type annotations like "string", "int", "*Foo".
			if !strings.Contains(line, " ") && len(line) > 0 && len(line) < 100 {
				return line
			}
		}
	}
	return ""
}

// SCIPIndex represents a parsed SCIP index.
type SCIPIndex struct {
	Documents       []SCIPDocument   `json:"documents"`
	ExternalSymbols []SCIPSymbolInfo `json:"external_symbols"`
}

// SCIPDocument represents a single file in the SCIP index.
type SCIPDocument struct {
	RelativePath string           `json:"relative_path"`
	Occurrences  []SCIPOccurrence `json:"occurrences"`
	Symbols      []SCIPSymbolInfo `json:"symbols"`
}

// SCIPOccurrence represents a symbol occurrence in a document.
type SCIPOccurrence struct {
	Range       []int32 `json:"range"`
	Symbol      string  `json:"symbol"`
	SymbolRoles int32   `json:"symbol_roles"`
}

// IsDefinition returns true if this occurrence is a definition.
func (o *SCIPOccurrence) IsDefinition() bool {
	return o.SymbolRoles&1 != 0 // SymbolRole_Definition = 1
}

// StartLine returns the 1-indexed start line of the occurrence.
func (o *SCIPOccurrence) StartLine() int {
	if len(o.Range) >= 1 {
		return int(o.Range[0]) + 1 // SCIP uses 0-indexed lines
	}
	return 0
}

// SCIPSymbolInfo holds information about a symbol.
type SCIPSymbolInfo struct {
	Symbol        string             `json:"symbol"`
	Documentation []string           `json:"documentation"`
	Relationships []SCIPRelationship `json:"relationships"`
}

// SCIPRelationship describes a relationship between symbols.
type SCIPRelationship struct {
	Symbol           string `json:"symbol"`
	IsImplementation bool   `json:"is_implementation"`
	IsReference      bool   `json:"is_reference"`
	IsTypeDefinition bool   `json:"is_type_definition"`
}

// maxSCIPIndexBytes caps the size of a SCIP index ParseSCIPFile will read.
// A large real-world index is on the order of a hundred MB (docs/lsp.md cites
// a 121 MB index for an Unreal Engine project); 1 GiB leaves ample headroom
// while keeping a corrupt or runaway index from exhausting the daemon's memory.
const maxSCIPIndexBytes int64 = 1 << 30

// ParseSCIPFile reads and parses a SCIP index file.
// SCIP uses Protocol Buffers, but we support JSON-encoded SCIP for simplicity.
// For production use with protobuf, this would use the scip protobuf schema.
func ParseSCIPFile(path string) (*SCIPIndex, error) {
	return parseSCIPFileWithin(path, maxSCIPIndexBytes)
}

// parseSCIPFileWithin is ParseSCIPFile with an explicit size cap. It checks
// the file size before reading so an oversized index is rejected without
// allocating its contents, and bounds the read as well in case the file grows
// between the stat and the read.
func parseSCIPFileWithin(path string, maxBytes int64) (*SCIPIndex, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("SCIP index %q is too large: %d bytes (limit %d)", path, info.Size(), maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Size the buffer from the stat, as os.ReadFile does: io.ReadAll would
	// read in growing chunks and copy them into a final slice, more than
	// doubling the allocation for a large index.
	buf := bytes.NewBuffer(make([]byte, 0, info.Size()+bytes.MinRead))
	if _, err := buf.ReadFrom(io.LimitReader(f, maxBytes+1)); err != nil {
		return nil, err
	}
	data := buf.Bytes()
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("SCIP index %q is too large: more than %d bytes", path, maxBytes)
	}

	// Try JSON first (for testing and compatibility).
	var index SCIPIndex
	if err := json.Unmarshal(data, &index); err == nil && len(index.Documents) > 0 {
		return &index, nil
	}

	// Try protobuf decoding.
	idx, err := decodeSCIPProtobuf(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse SCIP file (tried JSON and protobuf): %w", err)
	}
	return idx, nil
}

// decodeSCIPProtobuf decodes a SCIP protobuf file into our internal types.
// This is a minimal protobuf decoder for the SCIP schema without requiring
// the full protobuf dependency.
func decodeSCIPProtobuf(data []byte) (*SCIPIndex, error) {
	// Minimal protobuf wire format decoder for SCIP Index message.
	// SCIP Index has: field 1 = Metadata, field 2 = Document[], field 3 = ExternalSymbol[]
	//
	// Document has: field 1 = relative_path, field 2 = Occurrence[], field 3 = SymbolInformation[]
	// (field 4 is the document's language, not its path)
	// Occurrence has: field 1 = range (repeated int32), field 2 = symbol (string), field 3 = symbol_roles (int32)
	// SymbolInformation has: field 1 = symbol (string), field 3 = documentation (repeated string), field 4 = Relationship[]
	// Relationship has: field 1 = symbol (string), field 2 = is_reference (bool),
	// field 3 = is_implementation (bool), field 4 = is_type_definition (bool)
	//
	// These numbers are the published schema's (scip.proto in
	// github.com/sourcegraph/scip); wire_format_test.go pins them.

	index := &SCIPIndex{}

	reader := &protoReader{data: data}
	for reader.hasMore() {
		fieldNum, wireType, err := reader.readTag()
		if err != nil {
			return nil, err
		}

		switch fieldNum {
		case 1: // Metadata — skip
			if err := reader.skipField(wireType); err != nil {
				return nil, err
			}
		case 2: // Document
			docData, err := reader.readBytes(wireType)
			if err != nil {
				return nil, err
			}
			doc, err := decodeSCIPDocument(docData)
			if err != nil {
				return nil, err
			}
			index.Documents = append(index.Documents, *doc)
		case 3: // ExternalSymbol
			symData, err := reader.readBytes(wireType)
			if err != nil {
				return nil, err
			}
			sym, err := decodeSCIPSymbolInfo(symData)
			if err != nil {
				return nil, err
			}
			index.ExternalSymbols = append(index.ExternalSymbols, *sym)
		default:
			if err := reader.skipField(wireType); err != nil {
				return nil, err
			}
		}
	}

	return index, nil
}

func decodeSCIPDocument(data []byte) (*SCIPDocument, error) {
	doc := &SCIPDocument{}
	reader := &protoReader{data: data}

	for reader.hasMore() {
		fieldNum, wireType, err := reader.readTag()
		if err != nil {
			return nil, err
		}

		switch fieldNum {
		case 1: // relative_path (string)
			s, err := reader.readString(wireType)
			if err != nil {
				return nil, err
			}
			doc.RelativePath = s
		case 2: // occurrence (message)
			occData, err := reader.readBytes(wireType)
			if err != nil {
				return nil, err
			}
			occ, err := decodeSCIPOccurrence(occData)
			if err != nil {
				return nil, err
			}
			doc.Occurrences = append(doc.Occurrences, *occ)
		case 3: // symbol (SymbolInformation message)
			symData, err := reader.readBytes(wireType)
			if err != nil {
				return nil, err
			}
			sym, err := decodeSCIPSymbolInfo(symData)
			if err != nil {
				return nil, err
			}
			doc.Symbols = append(doc.Symbols, *sym)
		default:
			if err := reader.skipField(wireType); err != nil {
				return nil, err
			}
		}
	}

	return doc, nil
}

func decodeSCIPOccurrence(data []byte) (*SCIPOccurrence, error) {
	occ := &SCIPOccurrence{}
	reader := &protoReader{data: data}

	for reader.hasMore() {
		fieldNum, wireType, err := reader.readTag()
		if err != nil {
			return nil, err
		}

		switch fieldNum {
		case 1: // range (repeated int32, packed)
			if wireType == 2 { // length-delimited (packed)
				rangeData, err := reader.readBytes(wireType)
				if err != nil {
					return nil, err
				}
				rr := &protoReader{data: rangeData}
				for rr.hasMore() {
					v, err := rr.readVarint()
					if err != nil {
						return nil, err
					}
					occ.Range = append(occ.Range, int32(v))
				}
			} else { // varint (non-packed, repeated)
				v, err := reader.readVarint()
				if err != nil {
					return nil, err
				}
				occ.Range = append(occ.Range, int32(v))
			}
		case 2: // symbol (string)
			s, err := reader.readString(wireType)
			if err != nil {
				return nil, err
			}
			occ.Symbol = s
		case 3: // symbol_roles (int32)
			v, err := reader.readVarint()
			if err != nil {
				return nil, err
			}
			occ.SymbolRoles = int32(v)
		default:
			if err := reader.skipField(wireType); err != nil {
				return nil, err
			}
		}
	}

	return occ, nil
}

func decodeSCIPSymbolInfo(data []byte) (*SCIPSymbolInfo, error) {
	sym := &SCIPSymbolInfo{}
	reader := &protoReader{data: data}

	for reader.hasMore() {
		fieldNum, wireType, err := reader.readTag()
		if err != nil {
			return nil, err
		}

		switch fieldNum {
		case 1: // symbol (string)
			s, err := reader.readString(wireType)
			if err != nil {
				return nil, err
			}
			sym.Symbol = s
		case 3: // documentation (repeated string)
			s, err := reader.readString(wireType)
			if err != nil {
				return nil, err
			}
			sym.Documentation = append(sym.Documentation, s)
		case 4: // relationship (message)
			relData, err := reader.readBytes(wireType)
			if err != nil {
				return nil, err
			}
			rel, err := decodeSCIPRelationship(relData)
			if err != nil {
				return nil, err
			}
			sym.Relationships = append(sym.Relationships, *rel)
		default:
			if err := reader.skipField(wireType); err != nil {
				return nil, err
			}
		}
	}

	return sym, nil
}

func decodeSCIPRelationship(data []byte) (*SCIPRelationship, error) {
	rel := &SCIPRelationship{}
	reader := &protoReader{data: data}

	for reader.hasMore() {
		fieldNum, wireType, err := reader.readTag()
		if err != nil {
			return nil, err
		}

		switch fieldNum {
		case 1: // symbol (string)
			s, err := reader.readString(wireType)
			if err != nil {
				return nil, err
			}
			rel.Symbol = s
		case 2: // is_reference (bool)
			v, err := reader.readVarint()
			if err != nil {
				return nil, err
			}
			rel.IsReference = v != 0
		case 3: // is_implementation (bool)
			v, err := reader.readVarint()
			if err != nil {
				return nil, err
			}
			rel.IsImplementation = v != 0
		case 4: // is_type_definition (bool)
			v, err := reader.readVarint()
			if err != nil {
				return nil, err
			}
			rel.IsTypeDefinition = v != 0
		default:
			if err := reader.skipField(wireType); err != nil {
				return nil, err
			}
		}
	}

	return rel, nil
}
