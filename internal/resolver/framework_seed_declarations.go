package resolver

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// Per-synthesizer seed declarations.
//
// A scoped framework run sees the changed files through frameworkScopedStore:
// the files' own rows come from the scoped projections, and every other row a
// synthesizer enumerates must come from a seed. What a synthesizer needs from
// the change differs by synthesizer, and it is one of three things:
//
//   - the rows recorded elsewhere that name one of the changed identities
//     (incoming), for a pass that re-decides such rows when their target's
//     file changes — a gRPC stub bound into a changed handler;
//   - a named prefetch (names): the declarations elsewhere the changed rows
//     join to by name — a Gin registrar's handler names, a placeholder's
//     target name — so the pass's node enumeration sees them;
//   - every node the changed nodes share an edge with (endpoints).
//
// Each synthesizer declares which of them it needs. The run's seed caches
// incoming rows from outside the changed nodes, endpoints and named nodes on
// first use, with no row cap. Source-owned edges stream from the file projection
// for candidate gates and name extraction; only their join tokens survive name
// extraction. A change pays for no name or endpoint read a pass does not use.
// A pass sees only its own declared parts plus the files' own nodes, so one
// pass's declaration never widens another pass's candidates.
//
// A synthesizer not audited for its needs is declared legacy: it sees the
// shared bounded seed the run built before declarations existed (every
// incident row and endpoint of the changed files and every token-named
// node, up to frameworkScopeRetainedRowCap rows), built only when such a
// pass runs.

// frameworkSeedDeclaration is what one synthesizer needs from the change.
type frameworkSeedDeclaration struct {
	// name is the pass the declaration belongs to, set by frameworkSynthSeedDeclarationFor.
	name string
	// legacy selects the bounded shared seed (see above).
	legacy bool
	// incoming lists the edge kinds of rows sourced outside the changed
	// files that point at one of their nodes and that the pass enumerates as
	// candidates.
	incoming []graph.EdgeKind
	// endpoints admits every node the changed nodes share an edge with, of
	// any kind, as a node candidate.
	endpoints bool
	// nameKinds and nameEdge select the candidate edges — edges out of the
	// changed nodes, and incoming rows of a declared kind — whose join keys
	// (the placeholder target's name, the Meta values) name declarations
	// elsewhere that the pass enumerates by kind.
	nameKinds []graph.EdgeKind
	nameEdge  func(*graph.Edge) bool
	// candidateEdge, when set, narrows nameEdge for the candidate gate
	// (passCandidate): the rows whose presence in a change means the
	// pass can re-decide something. A row the pass only joins against — a
	// construction-site marker whose dispatch lives elsewhere — is still
	// seeded by nameEdge but does not by itself make the pass run.
	candidateEdge func(*graph.Edge) bool
	// candidateKinds, when set, are the kinds the candidate gate reads the
	// changed files' own rows of, for a pass that seeds nothing
	// (frameworkSeedNone) and so declares no nameKinds.
	candidateKinds []graph.EdgeKind
	// nameKeys restricts a candidate edge's join keys to these Meta keys (and
	// its placeholder target's name); nil takes every Meta value.
	nameKeys []string
	// nameNode adds, for one changed node, the Meta values that name
	// declarations elsewhere.
	nameNode func(n *graph.Node, add func(value any))
	// readNodes, when set, reads the declarations elsewhere itself, for a pass
	// whose lookups the parts above cannot name.
	readNodes func(d *frameworkDeclaredSeed) []*graph.Node
	// languages, when set, limits every part to changes that touch a node of
	// one of these languages: the pass's candidates and targets are that
	// ecosystem's rows, so a change elsewhere cannot reach them through the
	// seed.
	languages []string
}

// frameworkSeedNone is a pass that binds within the changed rows alone or
// looks everything else up itself (a point or name read the scoped store
// passes through): it needs nothing from the seed.
var frameworkSeedNone = frameworkSeedDeclaration{}

var frameworkSeedLegacy = frameworkSeedDeclaration{legacy: true}

// frameworkSynthSeedDeclarations holds every synthesizer that runs through the
// generic scoped store. frameworkSynthSeedDeclarationFor refuses a name that
// is missing, so a new synthesizer has to state its needs.
var frameworkSynthSeedDeclarations = map[string]frameworkSeedDeclaration{
	// Re-decides every grpc.stub call, bound or not: a stub bound into a
	// changed handler is an incoming call. The handler index joins the
	// stub's service and method, and the registration's impl type, by name.
	SynthGRPCStub: {
		incoming:  []graph.EdgeKind{graph.EdgeCalls},
		endpoints: true,
		nameKinds: []graph.EdgeKind{graph.EdgeCalls},
		nameKeys:  []string{"grpc_service", "grpc_method", "grpc_register_service", "grpc_register_impl"},
		nameEdge: func(e *graph.Edge) bool {
			if frameworkEdgeVia(e) == "grpc.stub" {
				return true
			}
			svc, _ := e.Meta["grpc_register_service"].(string)
			return svc != ""
		},
	},
	// Re-decides temporal.* calls (stubs, starts, registrations and the
	// wrapper callers) and reads temporal annotations.
	SynthTemporalStub: {
		incoming:  []graph.EdgeKind{graph.EdgeCalls, graph.EdgeAnnotated},
		endpoints: true,
		nameKinds: []graph.EdgeKind{graph.EdgeCalls, graph.EdgeAnnotated},
		nameEdge: func(e *graph.Edge) bool {
			if e.Kind == graph.EdgeAnnotated {
				role, method := temporalRoleForJavaAnnotation(e.To)
				return role != "" || method != ""
			}
			return strings.HasPrefix(frameworkEdgeVia(e), "temporal.")
		},
		// An executor-field marker is emitted for every keyed literal of
		// a composite (every config struct literal carries them); it
		// only rewrites a temporal.stub that reads the same type and
		// field, and a scoped run sees such a stub only as a changed or
		// incoming row, which selects the pass itself. So a change whose
		// only temporal rows are markers has nothing to re-decide.
		candidateEdge: func(e *graph.Edge) bool {
			if e.Kind == graph.EdgeAnnotated {
				role, method := temporalRoleForJavaAnnotation(e.To)
				return role != "" || method != ""
			}
			via := frameworkEdgeVia(e)
			return strings.HasPrefix(via, "temporal.") && via != temporalExecutorFieldVia
		},
	},
	// Joins a changed registrar's handler names to their definitions.
	SynthGinMiddleware: {
		nameNode: func(n *graph.Node, add func(any)) {
			if v, ok := n.Meta["gin_handlers"]; ok {
				add(v)
			}
		},
	},
	// Binds an unresolved receiver-typed call to the autoload the receiver
	// names and that script's member. Its scripts are GDScript files and its
	// autoloads project.godot rows: a change touching neither cannot bring
	// one into view.
	SynthGodotAutoload: {
		nameKinds: []graph.EdgeKind{graph.EdgeCalls},
		nameEdge:  frameworkUnresolvedReceiverCall,
		nameKeys:  []string{"receiver_type"},
		languages: []string{"gdscript", "godot_project"},
	},
	// The same calls, through a preload alias declared in the caller's file.
	SynthGodotPreloadAlias: {
		nameKinds: []graph.EdgeKind{graph.EdgeCalls},
		nameEdge:  frameworkUnresolvedReceiverCall,
		nameKeys:  []string{"receiver_type"},
		nameNode: func(n *graph.Node, add func(any)) {
			if v, ok := n.Meta["gd_preload"]; ok {
				add(v)
			}
		},
		languages: []string{"gdscript"},
	},
	// Re-decides every scene connection, bound or not; the handler method
	// is named on the connection. Connections are scene rows into GDScript
	// members.
	SynthGodotConnection: {
		incoming:  []graph.EdgeKind{graph.EdgeReferences},
		nameKinds: []graph.EdgeKind{graph.EdgeReferences},
		nameEdge: func(e *graph.Edge) bool {
			conn, _ := e.Meta["godot_connection"].(bool)
			return conn
		},
		nameKeys:  []string{"godot_method"},
		languages: []string{"gdscript", "godot_resource"},
	},
	// Acts only on the changed files' own placeholders and looks every hop
	// up by name itself.
	// Walks the changed files' own unresolved calls and references that
	// carry a factory chain's receiver expression and looks every
	// declaration up itself; a change without one has nothing to walk.
	SynthFactoryChain: {
		candidateKinds: []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences},
		candidateEdge:  factoryChainCandidate,
	},
	// Resolves the changed files' open Rust calls, overrides, supertraits and
	// module imports against declarations it looks up by name
	// (rust_scope_seed.go).
	SynthRustScope: rustScopeSeedDeclaration,
	// Binds each captured value to a definition in its own file, or looks
	// it up by name itself.
	SynthFnValue: frameworkSeedNone,
	// Binds each captured read to a constant declared in its own file.
	SynthValueRefName: frameworkSeedNone,
	// Re-decides every store-factory call, bound or not, against the
	// actions and getters its binding and action name.
	SynthStoreFactory: {
		incoming:  []graph.EdgeKind{graph.EdgeCalls},
		endpoints: true,
		nameKinds: []graph.EdgeKind{graph.EdgeCalls},
		nameKeys:  []string{"store_binding", "store_action"},
		nameEdge:  func(e *graph.Edge) bool { return frameworkEdgeVia(e) == storeFactoryVia },
	},
	// Binds the changed files' own unresolved Depends / router placeholders,
	// looking each name up itself (ResolveByConvention).
	SynthFastAPIResolve: frameworkSeedNone,
	// Counts a resolved call to a Python class as a call to its `__init__`
	// method when the class defines or inherits one. Caller-file changes see
	// their own outgoing calls and resolve the target class / `__init__` by
	// point lookup; class-file changes need incoming calls to the class (and
	// base-class edits follow incoming `EdgeExtends` to unchanged subclasses).
	SynthPythonInit: {
		incoming:  []graph.EdgeKind{graph.EdgeCalls},
		languages: []string{"python"},
	},
	// Re-decides every MediatR dispatch, bound or not, against the handlers
	// its placeholder names.
	SynthMediatR: {
		incoming:  []graph.EdgeKind{graph.EdgeCalls},
		nameKinds: []graph.EdgeKind{graph.EdgeCalls},
		nameKeys:  []string{"mediatr_request_type"},
		nameEdge:  func(e *graph.Edge) bool { return frameworkEdgeVia(e) == mediatrVia },
	},
}

// frameworkSeedLegacyPasses are the generic synthesizers whose needs are not
// yet declared; they keep the bounded shared seed.
var frameworkSeedLegacyPasses = []string{
	SynthEventChannel, SynthSwiftObjC, SynthReactNative, SynthReactNativePair,
	SynthObserverChannel, SynthClosureCollection, SynthReactSetState,
	SynthFlutterSetState, SynthKMPExpectActual, SynthExpoModules, SynthFabric,
	SynthMyBatis, SynthSQLCallsite, SynthReduxThunk, SynthNgRxEffect,
	SynthObjectRegistry, SynthRTKQuery, SynthVuexDispatch, SynthCelery,
	SynthSpringEvent, SynthSidekiq, SynthLaravelEvent, SynthFnPointerDispatch,
	SynthMacroExpansion, SynthExpressResolve, SynthReactResolve,
	SynthRailsResolve, SynthSwiftUIResolve, SynthUIKitResolve,
	SynthVaporResolve, SynthGoFrameRoute, SynthSvelteKitLoad,
	SynthPascalFormName,
}

func init() {
	for _, name := range frameworkSeedLegacyPasses {
		if _, dup := frameworkSynthSeedDeclarations[name]; !dup {
			frameworkSynthSeedDeclarations[name] = frameworkSeedLegacy
		}
	}
}

// frameworkSynthSeedDeclarationFor returns a synthesizer's declaration. A
// synthesizer with none is a registration error: it panics, like the
// scoped run's other refusal to guess (an unscoped synthesizer).
func frameworkSynthSeedDeclarationFor(name string) frameworkSeedDeclaration {
	decl, ok := frameworkSynthSeedDeclarations[name]
	if !ok {
		panic("framework synthesizer has no seed declaration: " + name)
	}
	decl.name = name
	return decl
}

func frameworkEdgeVia(e *graph.Edge) string {
	if e == nil || e.Meta == nil {
		return ""
	}
	via, _ := e.Meta["via"].(string)
	return via
}

func frameworkUnresolvedReceiverCall(e *graph.Edge) bool {
	if !graph.IsUnresolvedTarget(e.To) {
		return false
	}
	recv, _ := e.Meta["receiver_type"].(string)
	return recv != ""
}

func (d frameworkSeedDeclaration) declaresIncoming(kind graph.EdgeKind) bool {
	for _, k := range d.incoming {
		if k == kind {
			return true
		}
	}
	return false
}

func (d frameworkSeedDeclaration) needsNodes() bool {
	return d.endpoints || d.nameEdge != nil || d.nameNode != nil || d.readNodes != nil
}

// frameworkDeclaredSeed is one scoped run's seed: the changed files' nodes,
// read at construction, and the cached incoming, endpoint and named-node parts.
// Views handed to passes share its outputs overlay.
type frameworkDeclaredSeed struct {
	store   graph.Store
	scope   frameworkExecutionScope
	outputs *frameworkScopedOutputs

	fileNodes map[string]*graph.Node
	fileIDs   []string

	incomingRead bool
	incoming     map[graph.EdgeKind][]*graph.Edge

	// fused holds, per pass, the join tokens its candidate gate already
	// extracted from a streamed kind, so name extraction need not stream it again.
	fused map[string]map[graph.EdgeKind]map[string]struct{}
	gates map[graph.EdgeKind]frameworkGateKind

	endpointsRead bool
	endpoints     map[string]*graph.Node

	names map[string][]*graph.Node

	legacy *frameworkScopedSeed

	rows    int
	elapsed time.Duration
}

func newFrameworkDeclaredSeed(store graph.Store, repos map[string]bool, filePaths []string) *frameworkDeclaredSeed {
	started := time.Now()
	d := &frameworkDeclaredSeed{
		store: store,
		scope: newFrameworkExecutionScope(repos, filePaths),
		outputs: &frameworkScopedOutputs{
			nodes:   make(map[string]*graph.Node),
			edges:   make(map[graph.EdgeIdentity]*graph.Edge),
			removed: make(map[graph.EdgeIdentity]struct{}),
		},
		fileNodes: make(map[string]*graph.Node),
		names:     make(map[string][]*graph.Node),
	}
	if store != nil && len(d.scope.filePaths) > 0 {
		byFile := store.GetFileNodesByPaths(d.scope.filePaths)
		for _, filePath := range d.scope.filePaths {
			for _, node := range byFile[filePath] {
				if node == nil || node.ID == "" || !frameworkInExecutionScope(d.scope, node) {
					continue
				}
				if _, dup := d.fileNodes[node.ID]; dup {
					continue
				}
				d.fileNodes[node.ID] = node
				d.fileIDs = append(d.fileIDs, node.ID)
			}
		}
		d.rows += len(d.fileIDs)
	}
	d.elapsed += time.Since(started)
	return d
}

// frameworkInExecutionScope is frameworkScopedStore.inBaseScope for a scope.
func frameworkInExecutionScope(scope frameworkExecutionScope, node *graph.Node) bool {
	return (&frameworkScopedStore{scope: scope}).inBaseScope(node)
}

// passSeed is the seed one synthesizer's pass reads through.
func (d *frameworkDeclaredSeed) passSeed(name string) *frameworkScopedSeed {
	decl := frameworkSynthSeedDeclarationFor(name)
	if decl.legacy {
		return d.legacySeed()
	}
	if len(decl.languages) > 0 && !d.touchesLanguage(decl.languages) {
		decl = frameworkSeedNone
	}
	nodes := make(map[string]*graph.Node, len(d.fileNodes))
	for id, node := range d.fileNodes {
		nodes[id] = node
	}
	return &frameworkScopedSeed{
		store:          d.store,
		scope:          d.scope,
		nodes:          nodes,
		incidentByKind: make(map[graph.EdgeKind][]*graph.Edge),
		incidentSeen:   make(map[graph.EdgeIdentity]struct{}),
		outputs:        d.outputs,
		retainedRows:   len(nodes),
		declared:       d,
		decl:           decl,
		incidentReady:  make(map[graph.EdgeKind]bool),
	}
}

// touchesLanguage reports whether a changed node is of one of languages.
func (d *frameworkDeclaredSeed) touchesLanguage(languages []string) bool {
	for _, node := range d.fileNodes {
		for _, language := range languages {
			if node.Language == language {
				return true
			}
		}
	}
	return false
}

// passStore is the scoped store one synthesizer's pass runs against.
func (d *frameworkDeclaredSeed) passStore(name string) *frameworkScopedStore {
	return d.passSeed(name).newPassStore()
}

// legacySeed builds the bounded shared seed once, over the run's outputs.
func (d *frameworkDeclaredSeed) legacySeed() *frameworkScopedSeed {
	if d.legacy == nil {
		started := time.Now()
		d.legacy = newFrameworkScopedSeed(d.store, d.scope.repos, d.scope.filePaths)
		d.legacy.outputs = d.outputs
		d.rows += d.legacy.retainedRows
		d.elapsed += time.Since(started)
	}
	return d.legacy
}

// incomingOf returns the rows sourced outside the changed files that point
// at one of their nodes, of one kind. The incident read runs once per run.
func (d *frameworkDeclaredSeed) incomingOf(kind graph.EdgeKind) []*graph.Edge {
	d.readIncoming()
	return d.incoming[kind]
}

// readIncoming reads every kind into the changed nodes once, retaining only
// outside-source rows. The source-owned file projection serves the rest.
func (d *frameworkDeclaredSeed) readIncoming() {
	if !d.incomingRead {
		d.incomingRead = true
		started := time.Now()
		d.incoming = make(map[graph.EdgeKind][]*graph.Edge)
		if d.store != nil && len(d.fileIDs) > 0 {
			queryIDs := d.fileIDs
			var placeholderIDs []string
			var seenPlaceholders map[string]struct{}
			for _, id := range d.fileIDs {
				n := d.fileNodes[id]
				if n == nil || n.Meta == nil {
					continue
				}
				binding, _ := n.Meta["store_factory"].(string)
				if binding == "" {
					continue
				}
				member, _ := n.Meta["store_member"].(string)
				if member == "" {
					member = n.Name
				}
				if seenPlaceholders == nil {
					seenPlaceholders = make(map[string]struct{}, len(d.fileIDs)+8)
					for _, fid := range d.fileIDs {
						seenPlaceholders[fid] = struct{}{}
					}
				}
				for _, cand := range graph.UnresolvedNameCandidateIDsForName(binding+"."+member, n.RepoPrefix) {
					if _, dup := seenPlaceholders[cand]; !dup {
						seenPlaceholders[cand] = struct{}{}
						placeholderIDs = append(placeholderIDs, cand)
					}
				}
				for _, cand := range graph.UnresolvedNameCandidateIDsForName(member, n.RepoPrefix) {
					if _, dup := seenPlaceholders[cand]; !dup {
						seenPlaceholders[cand] = struct{}{}
						placeholderIDs = append(placeholderIDs, cand)
					}
				}
			}
			if len(placeholderIDs) > 0 {
				sort.Strings(placeholderIDs)
				queryIDs = make([]string, 0, len(d.fileIDs)+len(placeholderIDs))
				queryIDs = append(queryIDs, d.fileIDs...)
				queryIDs = append(queryIDs, placeholderIDs...)
			}
			rows := d.store.GetInEdgesByNodeIDs(queryIDs)
			for _, id := range d.fileIDs {
				for _, edge := range rows[id] {
					if edge == nil {
						continue
					}
					d.rows++
					if _, own := d.fileNodes[edge.From]; own {
						continue // already served by the source-owned file projection
					}
					d.incoming[edge.Kind] = append(d.incoming[edge.Kind], edge)
				}
			}
			for _, id := range placeholderIDs {
				for _, edge := range rows[id] {
					if edge == nil || frameworkEdgeVia(edge) != storeFactoryVia {
						continue
					}
					d.rows++
					if _, own := d.fileNodes[edge.From]; own {
						continue
					}
					d.incoming[edge.Kind] = append(d.incoming[edge.Kind], edge)
				}
			}
		}
		d.elapsed += time.Since(started)
	}
}

// endpointNodes returns every node a changed node shares an edge with.
func (d *frameworkDeclaredSeed) endpointNodes() map[string]*graph.Node {
	if d.endpointsRead {
		return d.endpoints
	}
	d.endpointsRead = true
	d.readIncoming()
	started := time.Now()
	d.endpoints = make(map[string]*graph.Node)
	if d.store == nil || len(d.fileIDs) == 0 {
		d.elapsed += time.Since(started)
		return d.endpoints
	}
	seen := make(map[string]struct{})
	var ids []string
	note := func(id string) {
		if id == "" || graph.IsUnresolvedTarget(id) {
			return
		}
		if _, own := d.fileNodes[id]; own {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, edges := range d.incoming {
		for _, edge := range edges {
			note(edge.From)
		}
	}
	outgoing := d.store.GetOutEdgesByNodeIDs(d.fileIDs)
	for _, id := range d.fileIDs {
		for _, edge := range outgoing[id] {
			if edge != nil {
				note(edge.To)
			}
		}
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		for id, node := range d.store.GetNodesByIDs(ids) {
			if node != nil {
				d.endpoints[id] = node
			}
		}
	}
	d.rows += len(d.endpoints)
	d.elapsed += time.Since(started)
	return d.endpoints
}

// declaredNames extracts the names one declaration prefetches, sorted.
func (d *frameworkDeclaredSeed) declaredNames(decl frameworkSeedDeclaration) []string {
	tokens := make(map[string]struct{})
	if decl.nameNode != nil {
		for _, id := range d.fileIDs {
			node := d.fileNodes[id]
			if node == nil || node.Meta == nil {
				continue
			}
			decl.nameNode(node, func(value any) { addDeclaredFrameworkToken(tokens, value) })
		}
	}
	if decl.nameEdge != nil {
		note := func(edge *graph.Edge) { decl.noteNameEdge(tokens, edge) }
		for _, kind := range decl.nameKinds {
			if got, ok := d.fused[decl.name][kind]; ok {
				for token := range got {
					tokens[token] = struct{}{}
				}
			} else if d.store != nil && len(d.fileIDs) > 0 {
				started := time.Now()
				for row := range graph.EdgesInScopeSeq(d.store, d.scope.repoPrefixes, d.scope.filePaths, kind) {
					if row.Edge != nil {
						d.rows++
						note(row.Edge)
					}
				}
				d.elapsed += time.Since(started)
			}
			if decl.declaresIncoming(kind) {
				for _, edge := range d.incomingOf(kind) {
					note(edge)
				}
			}
		}
	}
	names := make([]string, 0, len(tokens))
	for token := range tokens {
		names = append(names, token)
	}
	sort.Strings(names)
	return names
}

// noteNameEdge adds the join tokens of one edge the declaration names.
func (decl frameworkSeedDeclaration) noteNameEdge(tokens map[string]struct{}, edge *graph.Edge) {
	if edge == nil || edge.Meta == nil || !decl.nameEdge(edge) {
		return
	}
	if graph.IsUnresolvedTarget(edge.To) {
		addDeclaredFrameworkToken(tokens, graph.UnresolvedName(edge.To))
	}
	if decl.nameKeys == nil {
		for _, value := range edge.Meta {
			addDeclaredFrameworkToken(tokens, value)
		}
		return
	}
	for _, key := range decl.nameKeys {
		if value, ok := edge.Meta[key]; ok {
			addDeclaredFrameworkToken(tokens, value)
		}
	}
	if binding, _ := edge.Meta["store_binding"].(string); binding != "" {
		if action, _ := edge.Meta["store_action"].(string); action != "" {
			addDeclaredFrameworkToken(tokens, binding+"."+action)
		}
	}
}

// namedNodes returns every node carrying one of names, read once per name
// per run.
func (d *frameworkDeclaredSeed) namedNodes(names []string) []*graph.Node {
	var missing []string
	for _, name := range names {
		if _, ok := d.names[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 && d.store != nil {
		started := time.Now()
		matches := d.store.FindNodesByNames(missing)
		for _, name := range missing {
			nodes := append([]*graph.Node(nil), matches[name]...)
			sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
			d.names[name] = nodes
			d.rows += len(nodes)
		}
		d.elapsed += time.Since(started)
	}
	var out []*graph.Node
	for _, name := range names {
		out = append(out, d.names[name]...)
	}
	return out
}

// addDeclaredFrameworkToken is addFrameworkToken without the token cap: a
// declaration names only its own join keys.
func addDeclaredFrameworkToken(tokens map[string]struct{}, value any) {
	switch typed := value.(type) {
	case string:
		token := strings.TrimSpace(typed)
		if token == "" || len(token) > 256 {
			return
		}
		tokens[token] = struct{}{}
		if i := strings.LastIndexAny(token, ".:/#"); i >= 0 && i+1 < len(token) {
			tokens[token[i+1:]] = struct{}{}
		}
	case []string:
		for _, item := range typed {
			addDeclaredFrameworkToken(tokens, item)
		}
	case []any:
		for _, item := range typed {
			addDeclaredFrameworkToken(tokens, item)
		}
	}
}

// ensureNodes loads a declared view's node parts: the declared endpoints and
// named nodes. A legacy seed is complete at construction.
func (s *frameworkScopedSeed) ensureNodes() {
	if s == nil || s.declared == nil || s.nodesReady {
		return
	}
	s.nodesReady = true
	if !s.decl.needsNodes() {
		return
	}
	add := func(node *graph.Node) {
		if node == nil || node.ID == "" {
			return
		}
		if _, dup := s.nodes[node.ID]; dup {
			return
		}
		s.nodes[node.ID] = node
		s.retainedRows++
		s.retainedBytes += frameworkNodeBytes(node)
	}
	if s.decl.endpoints {
		ids := make([]string, 0)
		endpoints := s.declared.endpointNodes()
		for id := range endpoints {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			add(endpoints[id])
		}
	}
	for _, node := range s.declared.namedNodes(s.declared.declaredNames(s.decl)) {
		add(node)
	}
	if s.decl.readNodes != nil {
		for _, node := range s.decl.readNodes(s.declared) {
			add(node)
		}
	}
}

// ensureIncident loads a declared view's incoming rows of one kind, when
// its declaration names the kind.
func (s *frameworkScopedSeed) ensureIncident(kind graph.EdgeKind) {
	if s == nil || s.declared == nil || s.incidentReady[kind] {
		return
	}
	s.incidentReady[kind] = true
	if !s.decl.declaresIncoming(kind) {
		return
	}
	for _, edge := range s.declared.incomingOf(kind) {
		key := graph.EdgeIdentityFor(edge)
		if _, dup := s.incidentSeen[key]; dup {
			continue
		}
		s.incidentSeen[key] = struct{}{}
		s.incidentByKind[kind] = append(s.incidentByKind[kind], edge)
		s.retainedRows++
		s.retainedBytes += frameworkEdgeBytes(edge)
	}
}

// frameworkCandidateGatedPasses are the scoped passes whose candidates are
// exactly the rows their declaration's nameEdge selects, among the changed
// files' own rows and (for a declared incoming kind) the rows into them: a
// run whose change carries none has nothing to re-decide, and the pass does
// not run (passCandidate).
// temporalExecutorFieldVia marks a composite literal's keyed string field,
// the construction-site half of the executor-field join.
const temporalExecutorFieldVia = "temporal.executor-field"

var frameworkCandidateGatedPasses = map[string]bool{
	SynthFactoryChain:    true,
	SynthGRPCStub:        true,
	SynthTemporalStub:    true,
	SynthGodotConnection: true,
}

// passCandidate reports whether a candidate-gated pass has a row to
// re-decide in this run: a changed file's row, or a row into a changed node
// of a declared incoming kind, that the declaration selects (candidateEdge
// over candidateKinds when declared, else nameEdge over nameKinds). Passes
// that are not candidate-gated always report true.
//
// The row that made the pass run comes back with it (nil when the pass is not
// candidate-gated or has no declared selector), so a run can name why a gated
// pass was not skipped.
func (d *frameworkDeclaredSeed) passCandidate(name string) (bool, *graph.Edge) {
	if !frameworkCandidateGatedPasses[name] {
		return true, nil
	}
	decl := frameworkSynthSeedDeclarationFor(name)
	selects, kinds := decl.nameEdge, decl.nameKinds
	if decl.candidateEdge != nil {
		selects = decl.candidateEdge
	}
	if len(decl.candidateKinds) > 0 {
		kinds = decl.candidateKinds
	}
	if decl.legacy || selects == nil {
		return true, nil
	}
	if len(decl.languages) > 0 && !d.touchesLanguage(decl.languages) {
		return false, nil
	}
	for _, kind := range kinds {
		if d.store != nil && len(d.fileIDs) > 0 {
			res := d.gateKind(kind)[name]
			if res.tokens != nil {
				if d.fused == nil {
					d.fused = make(map[string]map[graph.EdgeKind]map[string]struct{})
				}
				if d.fused[name] == nil {
					d.fused[name] = make(map[graph.EdgeKind]map[string]struct{})
				}
				d.fused[name][kind] = res.tokens
			}
			if res.witness != nil {
				return true, res.witness
			}
		}
		if decl.declaresIncoming(kind) {
			for _, edge := range d.incomingOf(kind) {
				if edge != nil && edge.Meta != nil && selects(edge) {
					return true, edge
				}
			}
		}
	}
	return false, nil
}

type frameworkGateResult struct {
	witness *graph.Edge
	tokens  map[string]struct{}
}

type frameworkGateKind struct {
	writes  uint64
	results map[string]frameworkGateResult
}

func (o *frameworkScopedOutputs) writeMark() uint64 {
	if o == nil {
		return 0
	}
	return o.writes
}

// gateKind streams one kind once for every candidate-gated pass that reads
// it, keeping only each pass's witness and name tokens. A write through any
// pass view since the stream invalidates it.
func (d *frameworkDeclaredSeed) gateKind(kind graph.EdgeKind) map[string]frameworkGateResult {
	mark := d.outputs.writeMark()
	if cached, ok := d.gates[kind]; ok && cached.writes == mark {
		return cached.results
	}
	type reader struct {
		name    string
		decl    frameworkSeedDeclaration
		selects func(*graph.Edge) bool
	}
	var readers []reader
	results := make(map[string]frameworkGateResult)
	for name := range frameworkCandidateGatedPasses {
		decl := frameworkSynthSeedDeclarationFor(name)
		selects, kinds := decl.nameEdge, decl.nameKinds
		if decl.candidateEdge != nil {
			selects = decl.candidateEdge
		}
		if len(decl.candidateKinds) > 0 {
			kinds = decl.candidateKinds
		}
		if decl.legacy || selects == nil || !slices.Contains(kinds, kind) {
			continue
		}
		res := frameworkGateResult{}
		if decl.nameEdge != nil && slices.Contains(decl.nameKinds, kind) {
			res.tokens = make(map[string]struct{})
		}
		results[name] = res
		readers = append(readers, reader{name, decl, selects})
	}
	started := time.Now()
	for row := range graph.EdgesInScopeSeq(d.store, d.scope.repoPrefixes, d.scope.filePaths, kind) {
		edge := row.Edge
		if edge == nil {
			continue
		}
		d.rows++
		for _, r := range readers {
			res := results[r.name]
			if res.tokens != nil {
				r.decl.noteNameEdge(res.tokens, edge)
			}
			if res.witness == nil && edge.Meta != nil && r.selects(edge) {
				res.witness = edge
				results[r.name] = res
			}
		}
	}
	d.elapsed += time.Since(started)
	if d.gates == nil {
		d.gates = make(map[graph.EdgeKind]frameworkGateKind)
	}
	d.gates[kind] = frameworkGateKind{writes: mark, results: results}
	return results
}
