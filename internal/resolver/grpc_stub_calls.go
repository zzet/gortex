package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// grpcStubPrefix is the placeholder namespace the Go extractor emits
// for a gRPC client-stub call it can't land locally
// (`unresolved::grpc::<Service>::<Method>`).
const grpcStubPrefix = unresolvedPrefix + "grpc::"

// ResolveGRPCStubCalls is the graph-wide materialisation pass for the
// gRPC stub-call layer (M4). It lands every gRPC client-stub method
// call — emitted by the Go extractor as an EdgeCalls edge to the
// `unresolved::grpc::<Service>::<Method>` placeholder, carrying
// `Meta["via"]="grpc.stub"` plus `grpc_service` / `grpc_method` — on
// the server-side handler method that implements that RPC.
//
// Handler discovery uses two signals, in priority order:
//
//  1. Registration. The generated gRPC code's `Register<Service>Server`
//     helper is called by the server with the concrete implementation
//     as its second argument (`pb.RegisterUserServiceServer(s, &userServer{})`).
//     The Go extractor stamps `grpc_register_service` / `grpc_register_impl`
//     meta on that call edge; this pass joins the impl type's methods
//     by name. Most precise — independent of InferImplements and of the
//     forward-compat `Unimplemented<Service>Server` embedding pattern.
//     Resolved edges ride at ast_resolved.
//
//  2. Interface satisfaction. When no registration is found, the pass
//     falls back to the `<Service>Server` interface and the concrete
//     types that EdgeImplements it (materialised by InferImplements,
//     skipping the generated `Unimplemented*` stub type). Resolved
//     edges ride at ast_inferred.
//
// The pass is a full recompute and idempotent: every grpc.stub edge's
// target is recomputed from its own `grpc_service` / `grpc_method`
// meta, so it is incremental-safe — a reindex of either the client or
// the server file leaves the meta intact and the next pass re-lands
// (or un-lands) the edge. graph.ReindexEdge keeps the out/in buckets
// consistent. An edge whose handler is no longer in the graph is reset
// back to the placeholder and loses its resolution-tier metadata.
//
// Runs at every resolver settle point that already runs InferImplements
// (so signal 2 has its EdgeImplements edges) and before
// DetectCrossRepoEdges (so a cross-repo gRPC call gets its parallel
// cross_repo_calls edge).
//
// Returns the number of grpc.stub edges pointing at a resolved handler
// after the pass.
func ResolveGRPCStubCalls(g graph.Store) int {
	return resolveGRPCStubCalls(g, nil)
}

// resolveGRPCStubCalls uses the shared census candidates when available.
// Both the census and the direct scan include registrations as well as stubs.
func resolveGRPCStubCalls(g graph.Store, cands *frameworkPassCandidates) int {
	if g == nil {
		return 0
	}

	callsStream := g.EdgesByKind(graph.EdgeCalls)
	if cands != nil {
		callsStream = frameworkEdgeSeq(cands.calls)
	}

	resolved := 0
	var reindexBatch []graph.EdgeReindex
	// A registration can precede its client in the stream. Collect both
	// signals in one sweep and defer all handler reads until we have stubs.
	type stubEdge struct {
		edge            *graph.Edge
		service, method string
	}
	var stubs []stubEdge
	var registrations []*graph.Edge
	services := make(map[string]bool)
	fromIDs := make(map[string]struct{})
	for e := range callsStream {
		if e == nil || e.Meta == nil {
			continue
		}
		if svc, _ := e.Meta["grpc_register_service"].(string); svc != "" {
			registrations = append(registrations, e)
		}
		if v, _ := e.Meta["via"].(string); v != "grpc.stub" {
			continue
		}
		service, _ := e.Meta["grpc_service"].(string)
		method, _ := e.Meta["grpc_method"].(string)
		if service == "" || method == "" {
			continue
		}
		services[service] = true
		stubs = append(stubs, stubEdge{edge: e, service: service, method: method})
		if e.From != "" {
			fromIDs[e.From] = struct{}{}
		}
	}
	if len(stubs) == 0 {
		return 0
	}
	fromList := make([]string, 0, len(fromIDs))
	for id := range fromIDs {
		fromList = append(fromList, id)
	}
	callerNodes := g.GetNodesByIDs(fromList)
	idx := buildGRPCHandlerIndex(g, services, registrations)

	for _, s := range stubs {
		e := s.edge
		callerRepo := ""
		if from := callerNodes[e.From]; from != nil {
			callerRepo = from.RepoPrefix
		}
		handlerID, origin, conf := idx.lookup(s.service, s.method, callerRepo)

		want := handlerID
		if want == "" {
			want = grpcStubPlaceholder(s.service, s.method)
		}
		if e.To == want {
			if handlerID != "" {
				resolved++
			}
			continue
		}

		oldTo := e.To
		e.To = want
		if handlerID != "" {
			e.Origin = origin
			e.Confidence = conf
			e.ConfidenceLabel = graph.ConfidenceLabelFor(graph.EdgeCalls, conf)
			e.Meta["grpc_resolution"] = origin
			StampSynthesized(e, SynthGRPCStub)
			resolved++
		} else {
			// Re-orphaned (handler removed since the last pass): drop the
			// resolution-tier metadata so the edge reads as a plain
			// unresolved placeholder again.
			e.Origin = ""
			e.Confidence = 0
			e.ConfidenceLabel = ""
			delete(e.Meta, "grpc_resolution")
			UnstampSynthesized(e)
		}
		reindexBatch = append(reindexBatch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	if len(reindexBatch) > 0 {
		g.ReindexEdges(reindexBatch)
	}
	return resolved
}

// grpcStubPlaceholder is the canonical placeholder target for an
// unresolved gRPC stub call.
func grpcStubPlaceholder(service, method string) string {
	return grpcStubPrefix + service + "::" + method
}

// grpcHandlerIndex maps a gRPC service name to candidate handler method
// nodes, discovered via the registration and interface signals.
type grpcHandlerIndex struct {
	registration map[string][]*graph.Node // service → impl method nodes (ast_resolved)
	iface        map[string][]*graph.Node // service → impl method nodes (ast_inferred)
}

// lookup returns the handler node ID for (service, method), preferring
// the registration signal over the interface signal and a same-repo
// candidate over a cross-repo one. Returns ("", "", 0) when no unique
// handler is found.
func (idx *grpcHandlerIndex) lookup(service, method, callerRepo string) (id, origin string, confidence float64) {
	if n := pickGRPCHandler(idx.registration[service], method, callerRepo); n != nil {
		return n.ID, graph.OriginASTResolved, 0.9
	}
	if n := pickGRPCHandler(idx.iface[service], method, callerRepo); n != nil {
		return n.ID, graph.OriginASTInferred, 0.7
	}
	return "", "", 0
}

// buildGRPCHandlerIndex follows only the registered types and server
// interfaces of services requested by a stub. Keep both signals: a registered
// type need not implement every method a client calls.
func buildGRPCHandlerIndex(g graph.Store, services map[string]bool, registrations []*graph.Edge) *grpcHandlerIndex {
	// No additions are staged by this pass. Keep the underlying store's
	// kind-filtered adjacency reads, including the scoped view on edits.
	if batch, ok := g.(*frameworkEdgeBatchStore); ok && len(batch.staged) == 0 {
		g = batch.Store
	}
	names := make([]string, 0, len(services)+len(registrations))
	for service := range services {
		names = append(names, service+"Server")
	}
	var regFromIDs []string
	relevant := registrations[:0]
	for _, e := range registrations {
		service, _ := e.Meta["grpc_register_service"].(string)
		impl, _ := e.Meta["grpc_register_impl"].(string)
		if services[service] && impl != "" {
			relevant = append(relevant, e)
			names = append(names, impl)
			regFromIDs = append(regFromIDs, e.From)
		}
	}

	// Name lookups on a partial run can see declarations outside its seed.
	// Keep the scoped projections there, including their original order.
	var declarations map[string][]*graph.Node
	if _, scoped := g.(*frameworkScopedStore); scoped {
		declarations = make(map[string][]*graph.Node)
		for _, n := range nodesByKindsOrAll(g, graph.KindType, graph.KindInterface) {
			declarations[n.Name] = append(declarations[n.Name], n)
		}
	} else {
		declarations = g.FindNodesByNames(names)
	}

	idx := &grpcHandlerIndex{
		registration: map[string][]*graph.Node{},
		iface:        map[string][]*graph.Node{},
	}
	type binding struct {
		service, typeID string
		handlers        map[string][]*graph.Node
	}
	var bindings []binding
	regFrom := g.GetNodesByIDs(regFromIDs)
	for _, e := range relevant {
		service, _ := e.Meta["grpc_register_service"].(string)
		impl, _ := e.Meta["grpc_register_impl"].(string)
		var repo, dir string
		if from := regFrom[e.From]; from != nil {
			repo, dir = from.RepoPrefix, grpcParentDir(from.FilePath)
		}
		if n := pickGRPCType(declarations[impl], repo, dir); n != nil {
			bindings = append(bindings, binding{service, n.ID, idx.registration})
		}
	}

	var ifaceIDs []string
	ifaceService := make(map[string]string)
	for service := range services {
		for _, n := range declarations[service+"Server"] {
			if n.Kind == graph.KindInterface {
				ifaceIDs = append(ifaceIDs, n.ID)
				ifaceService[n.ID] = service
			}
		}
	}
	for id, impls := range grpcSourceNodes(g, ifaceIDs, graph.EdgeImplements) {
		for _, impl := range impls {
			if !strings.HasPrefix(impl.Name, "Unimplemented") {
				bindings = append(bindings, binding{ifaceService[id], impl.ID, idx.iface})
			}
		}
	}

	typeIDs := make([]string, 0, len(bindings))
	for _, b := range bindings {
		typeIDs = append(typeIDs, b.typeID)
	}
	members := grpcSourceNodes(g, typeIDs, graph.EdgeMemberOf)
	for _, b := range bindings {
		for _, m := range members[b.typeID] {
			if m.Kind == graph.KindMethod {
				b.handlers[b.service] = append(b.handlers[b.service], m)
			}
		}
	}
	return idx
}

// grpcSourceNodes joins incoming edges of one kind to their declarations.
func grpcSourceNodes(g graph.Store, targets []string, kind graph.EdgeKind) map[string][]*graph.Node {
	if len(targets) == 0 {
		return nil
	}
	var incoming map[string][]*graph.Edge
	if _, scoped := g.(*frameworkScopedStore); scoped {
		// As with declarations, a scoped scan is limited to the frontier;
		// a direct adjacency lookup would also admit unrelated rows.
		incoming = make(map[string][]*graph.Edge, len(targets))
		for _, id := range targets {
			incoming[id] = nil
		}
		for e := range graph.EdgesLightSeq(g, kind) {
			if _, ok := incoming[e.To]; ok {
				incoming[e.To] = append(incoming[e.To], e)
			}
		}
	} else {
		incoming = graph.InEdgesByNodeIDsOfKinds(g, targets, []graph.EdgeKind{kind})
	}
	var ids []string
	for _, edges := range incoming {
		for _, e := range edges {
			ids = append(ids, e.From)
		}
	}
	nodes := g.GetNodesByIDs(ids)
	out := make(map[string][]*graph.Node, len(incoming))
	for id, edges := range incoming {
		for _, e := range edges {
			if n := nodes[e.From]; n != nil {
				out[id] = append(out[id], n)
			}
		}
	}
	return out
}

// pickGRPCType selects the impl type node for a registration call from
// same-name candidates: an exact same-directory match wins outright,
// then a unique same-repo match. Returns nil when ambiguous.
func pickGRPCType(candidates []*graph.Node, repo, dir string) *graph.Node {
	var only, local, sameDir *graph.Node
	total, sameRepo := 0, 0
	for _, n := range candidates {
		if n.Kind != graph.KindType {
			continue
		}
		only = n
		total++
		if dir != "" && grpcParentDir(n.FilePath) == dir && (sameDir == nil || n.ID < sameDir.ID) {
			// SQLite's former combined-kind scan visited nodes in ID order.
			sameDir = n
		}
		if repo != "" && n.RepoPrefix == repo {
			local = n
			sameRepo++
		}
	}
	if total == 1 {
		return only
	}
	if sameDir != nil {
		return sameDir
	}
	if sameRepo == 1 {
		return local
	}
	return nil
}

// pickGRPCHandler selects the handler method named `name` from a
// service's candidate methods, preferring a unique same-repo match,
// then a unique match overall. Returns nil when no candidate matches
// or the choice is ambiguous.
func pickGRPCHandler(methods []*graph.Node, name, callerRepo string) *graph.Node {
	var all, sameRepo []*graph.Node
	seen := map[string]bool{}
	for _, m := range methods {
		if m == nil || m.Name != name || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		all = append(all, m)
		if callerRepo != "" && m.RepoPrefix == callerRepo {
			sameRepo = append(sameRepo, m)
		}
	}
	if len(sameRepo) == 1 {
		return sameRepo[0]
	}
	if len(sameRepo) == 0 && len(all) == 1 {
		return all[0]
	}
	return nil
}

// grpcParentDir returns the slash-separated parent directory of a graph
// file path. Graph paths are slash-normalised, so a plain byte scan is
// correct on every OS.
func grpcParentDir(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return ""
}
