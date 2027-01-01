package resolver

import (
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Mutation batches bound the adjacency maps used for warm no-op checks.
// The censuses themselves are collected in ONE projection walk over the full
// repo list: the store filters scoped projections only after reading each
// row, so paging repos N at a time multiplied the workspace-wide edge-kind
// walks — the dominant cost — by ceil(repos/N) while bounding only compact
// method-name maps that never needed bounding.
const inferenceMutationBatchSize = 512

type implementationInterface struct {
	id      string
	node    *graph.Node
	methods []string
	// language is the interface node's language, which decides the types it
	// can be matched against (methodSetGuessAllowed).
	language string
}

type implementationType struct {
	node    *graph.Node
	methods map[string]struct{}
}

// implementationMatch is a type that has every method name of an interface.
type implementationMatch struct {
	typeInfo *implementationType
	iface    implementationInterface
}

type overrideCandidate struct {
	from   *graph.Node
	to     *graph.Node
	origin string
}

func inferencePairKey(from, to string) string { return from + "\x00" + to }

func allInferenceRepos(store graph.Store) []string {
	seen := map[string]struct{}{"": {}}
	for _, repo := range store.RepoPrefixes() {
		seen[repo] = struct{}{}
	}
	return sortedInferenceRepos(seen)
}

func sortedInferenceRepos(seen map[string]struct{}) []string {
	repos := make([]string, 0, len(seen))
	for repo := range seen {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	return repos
}

func implementationInferenceRepos(store graph.Store, scopeTypes, scopeIfaces map[string]bool) []string {
	if scopeTypes == nil {
		return allInferenceRepos(store)
	}
	ids := make([]string, 0, len(scopeTypes)+len(scopeIfaces))
	for id, affected := range scopeTypes {
		if affected {
			ids = append(ids, id)
		}
	}
	for id, affected := range scopeIfaces {
		if affected {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	nodes := store.GetNodesByIDs(ids)
	repos := make(map[string]struct{})
	for _, node := range nodes {
		if node != nil {
			repos[node.RepoPrefix] = struct{}{}
		}
	}
	return sortedInferenceRepos(repos)
}

func overrideInferenceRepos(store graph.Store, scope map[string]bool) []string {
	if scope == nil {
		return allInferenceRepos(store)
	}
	ids := make([]string, 0, len(scope))
	for id, affected := range scope {
		if affected {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}

	// A scoped parent can be the target of a structural edge owned by a child
	// in another repository. One batched incoming lookup discovers those source
	// repositories without falling back to a workspace scan.
	repos := make(map[string]struct{})
	for _, node := range store.GetNodesByIDs(ids) {
		if node != nil {
			repos[node.RepoPrefix] = struct{}{}
		}
	}
	incoming := store.GetInEdgesByNodeIDs(ids)
	childIDs := make([]string, 0)
	for _, id := range ids {
		for _, edge := range incoming[id] {
			if edge != nil && isOverrideParentKind(edge.Kind) {
				childIDs = append(childIDs, edge.From)
			}
		}
	}
	for _, node := range store.GetNodesByIDs(childIDs) {
		if node != nil {
			repos[node.RepoPrefix] = struct{}{}
		}
	}
	return sortedInferenceRepos(repos)
}

// InterfaceMethodNames is the method set the inference reads from an interface
// node's Meta["methods"]. A caller that has to compare an interface the change
// introduces with the copy the layer below holds reads both through this, so
// the comparison is of the same set the inference compares.
func InterfaceMethodNames(meta map[string]any) []string {
	if meta == nil {
		return nil
	}
	raw, ok := meta["methods"]
	if !ok {
		return nil
	}
	set := make(map[string]struct{})
	switch methods := raw.(type) {
	case []string:
		for _, method := range methods {
			set[method] = struct{}{}
		}
	case []any:
		for _, method := range methods {
			if name, ok := method.(string); ok {
				set[name] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for method := range set {
		out = append(out, method)
	}
	sort.Strings(out)
	return out
}

// declaredImplementationLanguages are the languages in which a type implements
// an interface (trait) only by declaring it, and whose extractor records that
// declaration as an "implements" edge. Having the interface's method names does
// not make a type an implementation there, so the method-set guess does not run
// for them: on C# repositories indexed with the compiler, 97% of the
// type-interface pairs it guessed were wrong, and each wrong pair also produced
// wrong "overrides" links.
//
// The list is limited to languages whose extractor emits the declared edge, so
// turning the guess off loses nothing that was right. Razor is listed because
// its @code blocks are C#, extracted by the C# extractor and only relabelled.
// Kotlin, Dart and Objective-C emit the declared edge from a class's supertype
// list, `implements` clause and adopted-protocol list; their extractors do not
// record an interface's method names, so the guess never found anything there.
// Java, Swift and Scala also require a declaration, but their extractors record
// it only as a reference, so the guess is still their only "implements" source
// and stays on until they emit the edge. Go, where a type satisfies any
// interface whose methods it has, keeps the guess, as does TypeScript, whose
// interfaces are matched by shape.
var declaredImplementationLanguages = map[string]bool{
	"csharp": true,
	"dart":   true,
	"kotlin": true,
	"objc":   true,
	"php":    true,
	"razor":  true,
	"rust":   true,
	"vbnet":  true,
}

// ImplementsByMethodSet reports whether a type or interface of this language
// takes part in the method-set guess. It is shared with the sparse builder's
// closure walk so its declaration filter applies exactly the same language
// gates as InferImplements.
func ImplementsByMethodSet(node *graph.Node) bool {
	return node != nil && !declaredImplementationLanguages[node.Language]
}

// runtimeFamilies groups the languages whose types can implement one another's
// interfaces because they compile to one runtime: the JVM languages, Swift and
// Objective-C, and TypeScript and JavaScript, including the scripts embedded
// in Vue, Svelte and Astro files, whose nodes carry the host file's language.
// A language not listed is a family of its own.
var runtimeFamilies = map[string]string{
	"java":       "jvm",
	"kotlin":     "jvm",
	"scala":      "jvm",
	"groovy":     "jvm",
	"clojure":    "jvm",
	"swift":      "apple",
	"objc":       "apple",
	"typescript": "js",
	"javascript": "js",
	"vue":        "js",
	"svelte":     "js",
	"astro":      "js",
}

// interfaceDefinitionLanguages declare interfaces that are implemented in
// other languages by design: a Protocol Buffers service is implemented by a
// server written in Go, Java, Python and so on.
var interfaceDefinitionLanguages = map[string]bool{
	"protobuf": true,
}

func runtimeFamily(language string) string {
	if family, ok := runtimeFamilies[language]; ok {
		return family
	}
	return language
}

// methodSetGuessAllowed reports whether the method-set guess may link a type
// of typeLanguage to an interface of ifaceLanguage: the two share a runtime,
// or the interface comes from an interface definition language. Without this,
// a type would be linked to any interface in the repository whose method names
// it happens to have, such as a Python class to a TypeScript interface.
func methodSetGuessAllowed(typeLanguage, ifaceLanguage string) bool {
	return interfaceDefinitionLanguages[ifaceLanguage] ||
		runtimeFamily(typeLanguage) == runtimeFamily(ifaceLanguage)
}

// methodSetGuessPairAllowed applies both rules to a stored type and interface:
// each takes part in the guess, and the pair is allowed across languages.
func methodSetGuessPairAllowed(typeNode, ifaceNode *graph.Node) bool {
	return ImplementsByMethodSet(typeNode) && ImplementsByMethodSet(ifaceNode) &&
		methodSetGuessAllowed(typeNode.Language, ifaceNode.Language)
}

// MethodSetGuessPairAllowed reports whether method-set inference may pair a
// type and interface with these node languages/kinds. It is shared with the
// sparse builder's closure walk so its base-layer candidate search applies
// exactly the same language gates as InferImplements.
func MethodSetGuessPairAllowed(typeNode, ifaceNode *graph.Node) bool {
	return methodSetGuessPairAllowed(typeNode, ifaceNode)
}

// goUnexportedMethodElsewhere reports whether a Go interface asks for an
// unexported method and the Go type is declared in another package. The type's
// own method of that name is then a different method, so the interface's method
// can only reach the type from another one (mayPromoteGoMethods). A node
// without a recorded package clause decides nothing.
func goUnexportedMethodElsewhere(typeNode, ifaceNode *graph.Node) bool {
	if typeNode == nil || ifaceNode == nil || typeNode.Language != "go" || ifaceNode.Language != "go" {
		return false
	}
	typePkg, ifacePkg := nodeGoPackage(typeNode), nodeGoPackage(ifaceNode)
	if typePkg == "" || ifacePkg == "" ||
		typePkg == ifacePkg && path.Dir(typeNode.FilePath) == path.Dir(ifaceNode.FilePath) {
		return false
	}
	return slices.ContainsFunc(InterfaceMethodNames(ifaceNode.Meta), func(name string) bool {
		return !isExportedGoName(name)
	})
}

// mayPromoteGoMethods reports whether the edge can give a Go type the methods
// of another one: an embedding, or a definition on a type that may have them.
// `type Level int` also records an extends edge, but a predeclared type has no
// method to pass on.
func mayPromoteGoMethods(e *graph.Edge) bool {
	if e == nil {
		return false
	}
	if e.Kind == graph.EdgeComposes {
		return true
	}
	if e.Kind != graph.EdgeExtends || graph.IsBuiltinStub(e.To) {
		return false
	}
	_, predeclared := goBuiltinTypes[graph.UnresolvedName(e.To)]
	return !predeclared
}

// goTypesWithPromotion is the types among ids that have such an edge.
func (r *Resolver) goTypesWithPromotion(ids map[string]struct{}) map[string]bool {
	if len(ids) == 0 {
		return nil
	}
	promoting := make(map[string]bool)
	for id, edges := range r.graph.GetOutEdgesByNodeIDs(sortedIDSet(ids)) {
		if slices.ContainsFunc(edges, mayPromoteGoMethods) {
			promoting[id] = true
		}
	}
	return promoting
}

func collectImplementationInterfaces(store graph.Store, repos []string) map[string][]implementationInterface {
	byRepo := make(map[string][]implementationInterface)
	for node := range graph.NodesInScopeSeq(store, repos, nil, graph.KindInterface) {
		if !ImplementsByMethodSet(node) {
			continue
		}
		methods := InterfaceMethodNames(node.Meta)
		if len(methods) == 0 {
			continue
		}
		byRepo[node.RepoPrefix] = append(byRepo[node.RepoPrefix], implementationInterface{
			id: node.ID, node: node, methods: methods, language: node.Language,
		})
	}
	for repo := range byRepo {
		sort.Slice(byRepo[repo], func(i, j int) bool { return byRepo[repo][i].id < byRepo[repo][j].id })
	}
	return byRepo
}

func collectImplementationTypes(store graph.Store, repos []string, ifacesByRepo map[string][]implementationInterface) map[string]map[string]*implementationType {
	byRepo := make(map[string]map[string]*implementationType)
	for row := range graph.EdgesInScopeSeq(store, repos, nil, graph.EdgeMemberOf) {
		method, owner := row.Source, row.Target
		if method == nil || owner == nil || method.Kind != graph.KindMethod {
			continue
		}
		if owner.Kind != graph.KindType && owner.Kind != graph.KindInterface {
			continue
		}
		if len(ifacesByRepo[owner.RepoPrefix]) == 0 || !ImplementsByMethodSet(owner) {
			continue
		}
		types := byRepo[owner.RepoPrefix]
		if types == nil {
			types = make(map[string]*implementationType)
			byRepo[owner.RepoPrefix] = types
		}
		typeInfo := types[owner.ID]
		if typeInfo == nil {
			typeInfo = &implementationType{node: owner, methods: make(map[string]struct{})}
			types[owner.ID] = typeInfo
		}
		typeInfo.methods[method.Name] = struct{}{}
	}
	return byRepo
}

// collectImplementationTypesProjected uses the compact member-method join on
// whole-workspace runs. Only owner type nodes are hydrated, once in an ID batch;
// method edge payloads and method Meta never cross the storage boundary.
func collectImplementationTypesProjected(
	store graph.Store,
	ifacesByRepo map[string][]implementationInterface,
) (map[string]map[string]*implementationType, bool) {
	projector, ok := store.(graph.MemberMethodsByType)
	if !ok {
		return nil, false
	}
	rowsByType := projector.MemberMethodsByType()
	typeIDs := make([]string, 0, len(rowsByType))
	for typeID := range rowsByType {
		typeIDs = append(typeIDs, typeID)
	}
	sort.Strings(typeIDs)
	owners := store.GetNodesByIDs(typeIDs)
	byRepo := make(map[string]map[string]*implementationType)
	for _, typeID := range typeIDs {
		owner := owners[typeID]
		if owner == nil || (owner.Kind != graph.KindType && owner.Kind != graph.KindInterface) {
			continue
		}
		if len(ifacesByRepo[owner.RepoPrefix]) == 0 || !ImplementsByMethodSet(owner) {
			continue
		}
		types := byRepo[owner.RepoPrefix]
		if types == nil {
			types = make(map[string]*implementationType)
			byRepo[owner.RepoPrefix] = types
		}
		typeInfo := &implementationType{node: owner, methods: make(map[string]struct{})}
		for _, method := range rowsByType[typeID] {
			typeInfo.methods[method.Name] = struct{}{}
		}
		types[typeID] = typeInfo
	}
	return byRepo, true
}

func collectExistingImplementationPairs(store graph.Store, repos []string) map[string]struct{} {
	existing := make(map[string]struct{})
	for row := range graph.EdgesInScopeSeq(store, repos, nil, graph.EdgeImplements) {
		if row.Edge != nil {
			existing[inferencePairKey(row.Edge.From, row.Edge.To)] = struct{}{}
		}
	}
	return existing
}

// visitImplementationMatches uses one rarest-required-method posting per
// interface. Every satisfying type necessarily has that anchor, so this is
// complete while avoiding the old types×interfaces Cartesian loop. It returns
// the number of actual method-set comparisons for scale regression tests.
func visitImplementationMatches(
	typesByRepo map[string]map[string]*implementationType,
	ifacesByRepo map[string][]implementationInterface,
	scopeTypes, scopeIfaces map[string]bool,
	visit func(*implementationType, implementationInterface),
) int {
	repos := make([]string, 0, len(ifacesByRepo))
	for repo := range ifacesByRepo {
		repos = append(repos, repo)
	}
	sort.Strings(repos)

	comparisons := 0
	for _, repo := range repos {
		types := typesByRepo[repo]
		if len(types) == 0 {
			continue
		}
		frequency := make(map[string]int)
		for _, typeInfo := range types {
			for method := range typeInfo.methods {
				frequency[method]++
			}
		}
		postings := make(map[string][]implementationInterface)
		for _, iface := range ifacesByRepo[repo] {
			anchor := iface.methods[0]
			anchorFrequency := frequency[anchor]
			for _, method := range iface.methods[1:] {
				if count := frequency[method]; count < anchorFrequency {
					anchor, anchorFrequency = method, count
				}
			}
			if anchorFrequency > 0 {
				postings[anchor] = append(postings[anchor], iface)
			}
		}

		typeIDs := make([]string, 0, len(types))
		for typeID := range types {
			typeIDs = append(typeIDs, typeID)
		}
		sort.Strings(typeIDs)
		for _, typeID := range typeIDs {
			typeInfo := types[typeID]
			methodNames := make([]string, 0, len(typeInfo.methods))
			for method := range typeInfo.methods {
				if len(postings[method]) > 0 {
					methodNames = append(methodNames, method)
				}
			}
			sort.Strings(methodNames)
			for _, method := range methodNames {
				for _, iface := range postings[method] {
					if iface.id == typeID || !methodSetGuessAllowed(typeInfo.node.Language, iface.language) {
						continue
					}
					if scopeTypes != nil && !scopeTypes[typeID] && !scopeIfaces[iface.id] {
						continue
					}
					comparisons++
					satisfies := true
					for _, required := range iface.methods {
						if _, ok := typeInfo.methods[required]; !ok {
							satisfies = false
							break
						}
					}
					if satisfies {
						visit(typeInfo, iface)
					}
				}
			}
		}
	}
	return comparisons
}

func (r *Resolver) inferImplements(scopeTypes, scopeIfaces map[string]bool) int {
	return r.inferImplementationsByRepo(scopeTypes, scopeIfaces)
}

func (r *Resolver) inferImplementationsByRepo(scopeTypes, scopeIfaces map[string]bool) int {
	repos := implementationInferenceRepos(r.graph, scopeTypes, scopeIfaces)
	if len(repos) == 0 {
		return 0
	}
	// Guesses an earlier version made where the guess no longer runs.
	r.dropGuessesInScope(repos, scopeTypes, scopeIfaces)
	ifacesByRepo := collectImplementationInterfaces(r.graph, repos)
	if len(ifacesByRepo) == 0 {
		return 0
	}
	var typesByRepo map[string]map[string]*implementationType
	if scopeTypes == nil && scopeIfaces == nil {
		if projected, ok := collectImplementationTypesProjected(r.graph, ifacesByRepo); ok {
			typesByRepo = projected
		} else {
			typesByRepo = collectImplementationTypes(r.graph, repos, ifacesByRepo)
		}
	} else {
		typesByRepo = collectImplementationTypes(r.graph, repos, ifacesByRepo)
	}
	if len(typesByRepo) == 0 {
		return 0
	}
	existing := collectExistingImplementationPairs(r.graph, repos)
	added := 0
	batch := make([]*graph.Edge, 0, inferenceMutationBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		r.graph.AddBatch(nil, batch)
		batch = make([]*graph.Edge, 0, inferenceMutationBatchSize)
	}
	emit := func(typeInfo *implementationType, iface implementationInterface) {
		key := inferencePairKey(typeInfo.node.ID, iface.id)
		if _, found := existing[key]; found {
			return
		}
		existing[key] = struct{}{}
		batch = append(batch, &graph.Edge{
			From:     typeInfo.node.ID,
			To:       iface.id,
			Kind:     graph.EdgeImplements,
			FilePath: typeInfo.node.FilePath,
			Line:     typeInfo.node.StartLine,
			Meta:     map[string]any{"via": MetaViaMethodSetInference},
		})
		added++
		if len(batch) == inferenceMutationBatchSize {
			flush()
		}
	}
	// Set aside, so that the edges of their types are read in one batch.
	var elsewhere []implementationMatch
	elsewhereTypes := make(map[string]struct{})
	visitImplementationMatches(typesByRepo, ifacesByRepo, scopeTypes, scopeIfaces,
		func(typeInfo *implementationType, iface implementationInterface) {
			if goUnexportedMethodElsewhere(typeInfo.node, iface.node) {
				elsewhere = append(elsewhere, implementationMatch{typeInfo: typeInfo, iface: iface})
				elsewhereTypes[typeInfo.node.ID] = struct{}{}
				return
			}
			emit(typeInfo, iface)
		})
	promoting := r.goTypesWithPromotion(elsewhereTypes)
	for _, match := range elsewhere {
		if promoting[match.typeInfo.node.ID] {
			emit(match.typeInfo, match.iface)
		}
	}
	flush()
	return added
}

func isOverrideParentKind(kind graph.EdgeKind) bool {
	return kind == graph.EdgeExtends || kind == graph.EdgeImplements || kind == graph.EdgeComposes
}

func relevantOverrideParent(row graph.ScopedEdgeRow, scope map[string]bool) bool {
	if row.Edge == nil || row.Source == nil || row.Target == nil || row.Edge.From == row.Edge.To {
		return false
	}
	if !isOverrideParentKind(row.Edge.Kind) {
		return false
	}
	if row.Source.Kind != graph.KindType && row.Source.Kind != graph.KindInterface {
		return false
	}
	if row.Target.Kind != graph.KindType && row.Target.Kind != graph.KindInterface {
		return false
	}
	return scope == nil || scope[row.Edge.From] || scope[row.Edge.To]
}

func overrideOrigin(parentOrigin string) string {
	if parentOrigin == graph.OriginASTResolved {
		return graph.OriginASTResolved
	}
	if graph.OriginRank(parentOrigin) >= graph.OriginRank(graph.OriginLSPDispatch) {
		return parentOrigin
	}
	return graph.OriginASTInferred
}

func overrideMethodRepos(store graph.Store, sourceRepos []string, scope map[string]bool) []string {
	repos := make(map[string]struct{}, len(sourceRepos))
	for _, repo := range sourceRepos {
		repos[repo] = struct{}{}
	}
	for row := range graph.EdgesInScopeSeq(store, sourceRepos, nil,
		graph.EdgeExtends, graph.EdgeImplements, graph.EdgeComposes) {
		if relevantOverrideParent(row, scope) {
			repos[row.Target.RepoPrefix] = struct{}{}
		}
	}
	return sortedInferenceRepos(repos)
}

// overridePair is one child method and the parent method it overrides.
type overridePair struct {
	child, parent *graph.Node
}

// overrideParamShape holds the parameter signature used to pair overloads.
type overrideParamShape struct {
	types string
	count int
	known bool
}

// isNonOverridableStaticMethod reports whether a method is a static method in
// a language where static methods cannot be overridden. Objective-C `+`
// methods and Swift `class func` both set is_static and can be overridden, so
// this is limited to Java for now (#3576).
func isNonOverridableStaticMethod(node *graph.Node) bool {
	if node == nil || node.Language != "java" {
		return false
	}
	static, _ := node.Meta["is_static"].(bool)
	return static
}

func isNonOverridableStaticMethodInfo(row graph.MemberMethodInfo) bool {
	return row.Language == "java" && row.IsStatic
}

// loadOverrideParamShapes batches param_of lookups for the given methods in
// one round trip. Only called for names that have overloads on at least one
// side of a type pair (#3576).
func loadOverrideParamShapes(store graph.Store, methods []*graph.Node) map[string]overrideParamShape {
	if len(methods) == 0 {
		return nil
	}
	ids := make([]string, 0, len(methods))
	seen := make(map[string]struct{}, len(methods))
	byID := make(map[string]*graph.Node, len(methods))
	for _, method := range methods {
		if method == nil || method.ID == "" {
			continue
		}
		if _, dup := seen[method.ID]; dup {
			continue
		}
		seen[method.ID] = struct{}{}
		ids = append(ids, method.ID)
		byID[method.ID] = method
	}
	if len(ids) == 0 {
		return nil
	}
	incoming := graph.InEdgesByNodeIDsOfKinds(store, ids, []graph.EdgeKind{graph.EdgeParamOf})
	paramIDs := make([]string, 0)
	for _, id := range ids {
		for _, edge := range incoming[id] {
			if edge != nil && edge.Kind == graph.EdgeParamOf {
				paramIDs = append(paramIDs, edge.From)
			}
		}
	}
	var params map[string]*graph.Node
	if len(paramIDs) > 0 {
		params = store.GetNodesByIDs(paramIDs)
	}
	shapes := make(map[string]overrideParamShape, len(ids))
	missingMetaIDs := make([]string, 0)
	for _, id := range ids {
		positions := make([]int, 0)
		byPos := make(map[int]string)
		for _, edge := range incoming[id] {
			if edge == nil || edge.Kind != graph.EdgeParamOf {
				continue
			}
			param := params[edge.From]
			if param == nil || param.Kind != graph.KindParam {
				continue
			}
			pos, ok := metaIntValue(param.Meta["position"])
			if !ok {
				pos = len(positions)
			}
			typ, _ := param.Meta["type"].(string)
			positions = append(positions, pos)
			byPos[pos] = typ
		}
		sort.Ints(positions)
		parts := make([]string, len(positions))
		for i, pos := range positions {
			parts[i] = byPos[pos]
		}
		got := overrideParamShape{types: strings.Join(parts, ","), count: len(positions), known: len(positions) > 0}
		if !got.known {
			method := byID[id]
			if method.Meta != nil {
				if count, ok := metaIntValue(method.Meta[graph.MetaParamCount]); ok {
					got = overrideParamShape{count: count, known: true}
				}
			} else {
				missingMetaIDs = append(missingMetaIDs, id)
			}
		}
		shapes[id] = got
	}
	if len(missingMetaIDs) > 0 {
		full := store.GetNodesByIDs(missingMetaIDs)
		for _, id := range missingMetaIDs {
			node := full[id]
			if node == nil {
				continue
			}
			if count, ok := metaIntValue(node.Meta[graph.MetaParamCount]); ok {
				shapes[id] = overrideParamShape{count: count, known: true}
			}
		}
	}
	return shapes
}

func allowsSingleChildOptionalParamMatch(lang string) bool {
	switch lang {
	case "typescript", "javascript", "python", "php":
		return true
	default:
		return false
	}
}

// matchOverrideOverloads pairs each child method with the parent method of
// the same name it overrides (#3576). A single method on each side pairs
// directly without reading parameters. Otherwise parameter types decide first,
// then parameter count alone, then declaration order, skipping pairs whose
// counts are both known and differ. For a single TypeScript, JavaScript,
// Python, or PHP child method against multiple parent signatures, keep one
// link (best match from the rounds above, else the parent's first declaration).
func matchOverrideOverloads(children, parents []*graph.Node, shapes map[string]overrideParamShape) []overridePair {
	if len(children) == 0 || len(parents) == 0 {
		return nil
	}
	if len(children) == 1 && len(parents) == 1 {
		if children[0].ID == parents[0].ID {
			return nil
		}
		return []overridePair{{child: children[0], parent: parents[0]}}
	}
	shapeOf := func(method *graph.Node) overrideParamShape {
		return shapes[method.ID]
	}

	order := func(methods []*graph.Node) []*graph.Node {
		out := append([]*graph.Node(nil), methods...)
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].FilePath != out[j].FilePath {
				return out[i].FilePath < out[j].FilePath
			}
			if out[i].StartLine != out[j].StartLine {
				return out[i].StartLine < out[j].StartLine
			}
			return out[i].ID < out[j].ID
		})
		return out
	}
	children, parents = order(children), order(parents)

	taken := make(map[string]bool, len(parents))
	claim := func(child *graph.Node, want func(overrideParamShape) bool, same func(parent, child overrideParamShape) bool) *graph.Node {
		childShape := shapeOf(child)
		if !want(childShape) {
			return nil
		}
		for _, parent := range parents {
			if taken[parent.ID] || parent.ID == child.ID {
				continue
			}
			parentShape := shapeOf(parent)
			if want(parentShape) && same(parentShape, childShape) {
				return parent
			}
		}
		return nil
	}
	pairs := make([]overridePair, 0, len(children))
	assign := func(want func(overrideParamShape) bool, same func(parent, child overrideParamShape) bool) {
		for _, child := range children {
			if taken[child.ID] {
				continue
			}
			parent := claim(child, want, same)
			if parent == nil {
				continue
			}
			taken[child.ID] = true
			taken[parent.ID] = true
			pairs = append(pairs, overridePair{child: child, parent: parent})
		}
	}
	// Types first, then parameter count alone, only among methods whose
	// parameters are known.
	assign(
		func(s overrideParamShape) bool { return s.known && s.types != "" },
		func(p, c overrideParamShape) bool { return p.count == c.count && p.types == c.types },
	)
	assign(
		func(s overrideParamShape) bool { return s.known },
		func(p, c overrideParamShape) bool { return p.count == c.count },
	)
	childLeft := make([]*graph.Node, 0)
	parentLeft := make([]*graph.Node, 0)
	for _, method := range children {
		if !taken[method.ID] {
			childLeft = append(childLeft, method)
		}
	}
	for _, method := range parents {
		if !taken[method.ID] {
			parentLeft = append(parentLeft, method)
		}
	}
	for i := 0; i < len(childLeft) && i < len(parentLeft); i++ {
		if childLeft[i].ID == parentLeft[i].ID {
			continue
		}
		cs, ps := shapeOf(childLeft[i]), shapeOf(parentLeft[i])
		if cs.known && ps.known && cs.count != ps.count {
			continue
		}
		pairs = append(pairs, overridePair{child: childLeft[i], parent: parentLeft[i]})
	}
	if len(pairs) == 0 && len(children) == 1 && allowsSingleChildOptionalParamMatch(children[0].Language) {
		for _, parent := range parents {
			if parent.ID != children[0].ID {
				pairs = append(pairs, overridePair{child: children[0], parent: parent})
				break
			}
		}
	}
	return pairs
}

func collectOverrideMethods(store graph.Store, repos []string) map[string]map[string][]*graph.Node {
	byType := make(map[string]map[string][]*graph.Node)
	for row := range graph.EdgesInScopeSeq(store, repos, nil, graph.EdgeMemberOf) {
		method, owner := row.Source, row.Target
		if method == nil || owner == nil || method.Kind != graph.KindMethod {
			continue
		}
		// A Java static method belongs to the type and overrides nothing (#3576).
		if isNonOverridableStaticMethod(method) {
			continue
		}
		methods := byType[owner.ID]
		if methods == nil {
			methods = make(map[string][]*graph.Node)
			byType[owner.ID] = methods
		}
		methods[method.Name] = append(methods[method.Name], method)
	}
	return byType
}

// collectOverrideMethodsProjected builds the same per-name method lists from
// the compact member-method projection without loading full method nodes. A
// Java static method is dropped: it overrides nothing (#3576).
func collectOverrideMethodsProjected(store graph.Store) (map[string]map[string][]*graph.Node, bool) {
	projector, ok := store.(graph.MemberMethodsByType)
	if !ok {
		return nil, false
	}
	rowsByType := projector.MemberMethodsByType()
	byType := make(map[string]map[string][]*graph.Node, len(rowsByType))
	for typeID, rows := range rowsByType {
		methods := make(map[string][]*graph.Node)
		seen := make(map[string]bool, len(rows))
		for _, row := range rows {
			if row.MethodID == "" || seen[row.MethodID] {
				continue
			}
			seen[row.MethodID] = true
			if isNonOverridableStaticMethodInfo(row) {
				continue
			}
			node := &graph.Node{
				ID: row.MethodID, Kind: graph.KindMethod, Name: row.Name,
				FilePath: row.FilePath, StartLine: row.StartLine, RepoPrefix: row.RepoPrefix,
				Language: row.Language,
			}
			methods[row.Name] = append(methods[row.Name], node)
		}
		if len(methods) > 0 {
			byType[typeID] = methods
		}
	}
	return byType, true
}

func (r *Resolver) flushOverrideCandidates(candidates []overrideCandidate) int {
	if len(candidates) == 0 {
		return 0
	}
	fromSet := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		fromSet[candidate.from.ID] = struct{}{}
	}
	fromIDs := make([]string, 0, len(fromSet))
	for id := range fromSet {
		fromIDs = append(fromIDs, id)
	}
	sort.Strings(fromIDs)
	outByFrom := r.graph.GetOutEdgesByNodeIDs(fromIDs)
	existing := make(map[string]*graph.Edge, len(candidates))
	for _, id := range fromIDs {
		for _, edge := range outByFrom[id] {
			if edge == nil || edge.Kind != graph.EdgeOverrides {
				continue
			}
			key := inferencePairKey(edge.From, edge.To)
			if existing[key] == nil {
				existing[key] = edge
			}
		}
	}

	staged := make(map[string]*graph.Edge, len(candidates))
	edges := make([]*graph.Edge, 0, len(candidates))
	provenance := make(map[string]graph.EdgeProvenanceUpdate)
	added := 0
	for _, candidate := range candidates {
		key := inferencePairKey(candidate.from.ID, candidate.to.ID)
		if edge := existing[key]; edge != nil {
			if graph.OriginRank(edge.Origin) < graph.OriginRank(candidate.origin) {
				update := provenance[key]
				if update.Edge == nil || graph.OriginRank(update.NewOrigin) < graph.OriginRank(candidate.origin) {
					provenance[key] = graph.EdgeProvenanceUpdate{Edge: edge, NewOrigin: candidate.origin}
				}
			}
			continue
		}
		if edge := staged[key]; edge != nil {
			if graph.OriginRank(edge.Origin) < graph.OriginRank(candidate.origin) {
				edge.Origin = candidate.origin
			}
			continue
		}
		edge := &graph.Edge{
			From:            candidate.from.ID,
			To:              candidate.to.ID,
			Kind:            graph.EdgeOverrides,
			FilePath:        candidate.from.FilePath,
			Line:            candidate.from.StartLine,
			Confidence:      1.0,
			ConfidenceLabel: "EXTRACTED",
			Origin:          candidate.origin,
		}
		staged[key] = edge
		edges = append(edges, edge)
		added++
	}
	if len(edges) > 0 {
		r.graph.AddBatch(nil, edges)
	}
	if len(provenance) > 0 {
		keys := make([]string, 0, len(provenance))
		for key := range provenance {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		updates := make([]graph.EdgeProvenanceUpdate, 0, len(keys))
		for _, key := range keys {
			updates = append(updates, provenance[key])
		}
		r.graph.SetEdgeProvenanceBatch(updates)
	}
	return added
}

func (r *Resolver) inferOverrides(scope map[string]bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inferOverridesByRepo(scope)
}

func (r *Resolver) inferOverridesByRepo(scope map[string]bool) int {
	repos := overrideInferenceRepos(r.graph, scope)
	if len(repos) == 0 {
		return 0
	}
	// Unscoped inference already spans every repository (including ""), so a
	// parent's repo is always in the source list and the discovery walk over
	// the structural kinds would be a pure duplicate of the candidate walk
	// below. Only a scoped pass can name a parent repo outside its sources.
	methodRepos := repos
	if scope != nil {
		methodRepos = overrideMethodRepos(r.graph, repos, scope)
	}
	var methodsByType map[string]map[string][]*graph.Node
	if scope == nil {
		if projected, ok := collectOverrideMethodsProjected(r.graph); ok {
			methodsByType = projected
		} else {
			methodsByType = collectOverrideMethods(r.graph, methodRepos)
		}
	} else {
		methodsByType = collectOverrideMethods(r.graph, methodRepos)
	}
	if len(methodsByType) == 0 {
		return 0
	}
	added := 0
	candidates := make([]overrideCandidate, 0, inferenceMutationBatchSize)
	flush := func() {
		added += r.flushOverrideCandidates(candidates)
		candidates = make([]overrideCandidate, 0, inferenceMutationBatchSize)
	}
	var rustParents []rustOverrideParent
	visitParent := func(fromID, toID, parentOrigin, language string, fromKind, toKind graph.NodeKind) {
		if language == "rust" {
			if fromKind == graph.KindType && toKind == graph.KindInterface && fromID != toID {
				rustParents = append(rustParents, rustOverrideParent{fromID, toID})
			}
			return
		}
		if fromID == toID {
			return
		}
		childMethods := methodsByType[fromID]
		parentMethods := methodsByType[toID]
		if len(childMethods) == 0 || len(parentMethods) == 0 {
			return
		}
		names := make([]string, 0, len(childMethods))
		for name := range childMethods {
			names = append(names, name)
		}
		sort.Strings(names)
		origin := overrideOrigin(parentOrigin)
		var overloadedNames []string
		var overloadMethods []*graph.Node
		for _, name := range names {
			children := childMethods[name]
			parents := parentMethods[name]
			if len(children) == 0 || len(parents) == 0 {
				continue
			}
			if len(children) == 1 && len(parents) == 1 {
				if parents[0].ID == children[0].ID {
					continue
				}
				candidates = append(candidates, overrideCandidate{from: children[0], to: parents[0], origin: origin})
				if len(candidates) == inferenceMutationBatchSize {
					flush()
				}
				continue
			}
			overloadedNames = append(overloadedNames, name)
			overloadMethods = append(overloadMethods, children...)
			overloadMethods = append(overloadMethods, parents...)
		}
		if len(overloadedNames) > 0 {
			shapes := loadOverrideParamShapes(r.graph, overloadMethods)
			for _, name := range overloadedNames {
				for _, pair := range matchOverrideOverloads(childMethods[name], parentMethods[name], shapes) {
					if pair.parent == nil || pair.parent.ID == pair.child.ID {
						continue
					}
					candidates = append(candidates, overrideCandidate{from: pair.child, to: pair.parent, origin: origin})
					if len(candidates) == inferenceMutationBatchSize {
						flush()
					}
				}
			}
		}
	}
	if scope == nil {
		if projector, ok := r.graph.(graph.StructuralParentEdges); ok {
			for _, row := range projector.StructuralParentEdges() {
				if (row.FromKind != graph.KindType && row.FromKind != graph.KindInterface) ||
					(row.ToKind != graph.KindType && row.ToKind != graph.KindInterface) {
					continue
				}
				visitParent(row.FromID, row.ToID, row.Origin, row.FromLanguage, row.FromKind, row.ToKind)
			}
			flush()
			return added + r.bindRustOverrideParents(rustParents)
		}
	}
	for row := range graph.EdgesInScopeSeq(r.graph, repos, nil,
		graph.EdgeExtends, graph.EdgeImplements, graph.EdgeComposes) {
		if !relevantOverrideParent(row, scope) {
			continue
		}
		visitParent(row.Edge.From, row.Edge.To, row.Edge.Origin, row.Source.Language, row.Source.Kind, row.Target.Kind)
	}
	flush()
	return added + r.bindRustOverrideParents(rustParents)
}
