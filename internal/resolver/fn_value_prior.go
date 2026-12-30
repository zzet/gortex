package resolver

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
)

// A per-save run of the fn-value gate over a changed file re-resolved every
// captured function value in it, and a value no same-file function binds is
// looked up by name across the whole store (resolveFnValueCrossModuleMemo):
// on a store of many repositories, names like Err, Done or C return thousands
// of nodes each, so a one-declaration edit of a file with a few dozen callback
// values cost seconds.
//
// The outcome of a value depends only on the functions and methods named what
// it names (and, for `<self>`, on its registering function). A save changes
// only the changed files' nodes, so a value whose name no changed file defines
// or stopped defining under another identity resolves exactly as it did: its
// prior registrations are republished at its current line. FnValuePrior
// carries what that needs, read from the changed files' prior rows before they
// were evicted.
//
// It holds the files of one save, or of the saves that joined before the gate ran,
// and is gone once the gate has run after them or the daemon restarts. Until
// then a value's registrations are dropped as soon as the value or its function
// is gone, or the functions of its name in its file are others: then it
// resolves anew.

// FnValuePrior is the fn-value state of the files one incremental mutation
// re-parses, read before the files are evicted.
type FnValuePrior struct {
	// Files are the graph paths it was captured for.
	Files map[string]struct{}
	// candidates is, per candidate key (fnValuePriorKey), the candidate's
	// resolution inputs; conflicting inputs under one key are
	// fnValueInputsConflict.
	candidates map[string]string
	// registrations is, per candidate key, the registrations it landed and the
	// promoted reads that may have kept one from being stored
	// (fnValuePromotedReads).
	registrations map[string][]*graph.Edge
	// callables is, per name, the function/method identities the files
	// defined.
	callables map[string]map[string]struct{}
	// groups is, per file, captured name and form (fnValueGroupKey), the
	// candidates' shared resolution inputs and the registrations they
	// landed, whoever registered them: what a candidate whose registering
	// function was renamed resolves to.
	groups map[string]*fnValueGroup
	// goPackages is, per Go file, the folders its imports led to: a selector
	// binds only into those (fnValueGoPackages).
	goPackages map[string]string
}

// fnValueGroup is the candidates of one file capturing one name in one form.
type fnValueGroup struct {
	inputs string
	// selfRisk is set when a registering function carried the captured
	// name itself: the gate never binds a value to its own registrar, so the
	// group's targets depend on who registered it.
	selfRisk bool
	regs     []*graph.Edge
}

func fnValueGroupKey(file, name string, edge *graph.Edge) string {
	form, _ := edge.Meta["fn_ref_form"].(string)
	return file + "\x00" + name + "\x00" + form
}

// fnValueRegistrarNamed reports whether a registering function's identity
// ends in name (the gate's self-exclusion can then apply to it).
func fnValueRegistrarNamed(from, name string) bool {
	return fnValueIDName(from) == name
}

// fnValueIDName is the last segment of a function/method identity.
func fnValueIDName(id string) string {
	if i := strings.LastIndex(id, "::"); i >= 0 {
		id = id[i+2:]
	}
	if i := strings.LastIndex(id, "."); i >= 0 {
		id = id[i+1:]
	}
	return id
}

// fnValueReadSite is a line of a registering function and a name it uses there.
type fnValueReadSite struct {
	line int
	name string
}

// fnValuePromotedReads indexes a registering function's reference rows other
// than the gate's own. `use(Handle)` is also a read the resolver promotes to a
// reference, under the identity of the registration. SQLite keeps the row it
// has, so such a value has no registration in the prior although it binds.
func fnValuePromotedReads(graphPath string, out []*graph.Edge) map[fnValueReadSite][]*graph.Edge {
	reads := make(map[fnValueReadSite][]*graph.Edge)
	for _, edge := range out {
		if edge == nil || edge.Kind != graph.EdgeReferences || edge.FilePath != graphPath ||
			graph.IsUnresolvedTarget(edge.To) || isFnValueRegistration(edge) {
			continue
		}
		name := fnValueIDName(edge.To)
		site := fnValueReadSite{line: edge.Line, name: name}
		reads[site] = append(reads[site], edge)
		// A duplicate declaration's identity ends in _L<line>.
		if i := strings.LastIndex(name, "_L"); i > 0 {
			site.name = name[:i]
			reads[site] = append(reads[site], edge)
		}
	}
	return reads
}

func isFnValueRegistration(edge *graph.Edge) bool {
	via, _ := edge.Meta["via"].(string)
	return via == fnValueRegistrationVia
}

// fnValueRegistrationIdentity is the identity a prior row to target has at the
// candidate's current place.
func fnValueRegistrationIdentity(candidate *graph.Edge, target string) graph.EdgeIdentity {
	return graph.EdgeIdentity{
		From:     candidate.From,
		To:       target,
		Kind:     graph.EdgeReferences,
		FilePath: candidate.FilePath,
		Line:     candidate.Line,
	}
}

// NewFnValuePrior returns an empty prior for the files.
func NewFnValuePrior() *FnValuePrior {
	return &FnValuePrior{
		Files:         make(map[string]struct{}),
		candidates:    make(map[string]string),
		registrations: make(map[string][]*graph.Edge),
		callables:     make(map[string]map[string]struct{}),
		groups:        make(map[string]*fnValueGroup),
		goPackages:    make(map[string]string),
	}
}

func (p *FnValuePrior) group(key string) *fnValueGroup {
	if p.groups == nil {
		p.groups = make(map[string]*fnValueGroup)
	}
	g := p.groups[key]
	if g == nil {
		g = &fnValueGroup{inputs: "\x02unset"}
		p.groups[key] = g
	}
	return g
}

// AddFile records one file's prior nodes and each prior node's outgoing rows.
func (p *FnValuePrior) AddFile(graphPath string, nodes []*graph.Node, outByNode map[string][]*graph.Edge) {
	if p == nil {
		return
	}
	p.Files[graphPath] = struct{}{}
	if strings.HasSuffix(graphPath, ".go") {
		p.goPackages[graphPath] = goImportFoldersKey(goImportFolders(outByNode[graphPath]))
	}
	for _, node := range nodes {
		if node == nil || node.ID == "" {
			continue
		}
		if node.Kind == graph.KindFunction || node.Kind == graph.KindMethod {
			ids := p.callables[node.Name]
			if ids == nil {
				ids = make(map[string]struct{})
				p.callables[node.Name] = ids
			}
			ids[node.ID] = struct{}{}
		}
		var reads map[fnValueReadSite][]*graph.Edge
		for _, edge := range outByNode[node.ID] {
			if edge == nil || edge.Meta == nil || edge.Kind != graph.EdgeReferences || edge.FilePath != graphPath {
				continue
			}
			via, _ := edge.Meta["via"].(string)
			name, _ := edge.Meta[metaFnValueName].(string)
			if name == "" {
				continue
			}
			key := fnValuePriorKey(edge.From, name, edge)
			switch via {
			case fnValueCandidateVia:
				inputs := fnValueCandidateInputs(edge)
				if old, seen := p.candidates[key]; seen && old != inputs {
					inputs = fnValueInputsConflict
				}
				p.candidates[key] = inputs
				g := p.group(fnValueGroupKey(graphPath, name, edge))
				switch g.inputs {
				case "\x02unset":
					g.inputs = fnValueCandidateInputs(edge)
				case fnValueCandidateInputs(edge):
				default:
					g.inputs = fnValueInputsConflict
				}
				if fnValueRegistrarNamed(edge.From, name) {
					g.selfRisk = true
				}
				if reads == nil {
					reads = fnValuePromotedReads(graphPath, outByNode[node.ID])
				}
				for _, read := range reads[fnValueReadSite{line: edge.Line, name: name}] {
					p.addRegistration(key, g, read)
				}
			case fnValueRegistrationVia:
				p.addRegistration(key, p.group(fnValueGroupKey(graphPath, name, edge)), edge)
			}
		}
	}
}

// addRegistration records a row a candidate landed, or the promoted read in
// its place, under the candidate's key and its group.
func (p *FnValuePrior) addRegistration(key string, g *fnValueGroup, edge *graph.Edge) {
	c := *edge
	p.registrations[key] = append(p.registrations[key], &c)
	for _, r := range g.regs {
		if r.To == c.To {
			return
		}
	}
	g.regs = append(g.regs, &c)
}

// Merge adds other's files to p.
func (p *FnValuePrior) Merge(other *FnValuePrior) *FnValuePrior {
	if other == nil {
		return p
	}
	if p == nil {
		return other
	}
	for f := range other.Files {
		p.Files[f] = struct{}{}
	}
	for f, folders := range other.goPackages {
		p.goPackages[f] = folders
	}
	for k, v := range other.candidates {
		if old, seen := p.candidates[k]; seen && old != v {
			v = fnValueInputsConflict
		}
		p.candidates[k] = v
	}
	for k, v := range other.registrations {
		p.registrations[k] = append(p.registrations[k], v...)
	}
	for k, g := range other.groups {
		dst := p.group(k)
		switch dst.inputs {
		case "\x02unset":
			dst.inputs = g.inputs
		case g.inputs:
		default:
			dst.inputs = fnValueInputsConflict
		}
		dst.selfRisk = dst.selfRisk || g.selfRisk
		dst.regs = append(dst.regs, g.regs...)
	}
	for name, ids := range other.callables {
		dst := p.callables[name]
		if dst == nil {
			dst = make(map[string]struct{})
			p.callables[name] = dst
		}
		for id := range ids {
			dst[id] = struct{}{}
		}
	}
	return p
}

// FollowedBy is the prior of two mutations whose gate runs once, after both: p
// was captured before the first and next before the second. Their files are
// joined. A file that both have keeps p's record, as the gate has not run since.
func (p *FnValuePrior) FollowedBy(next *FnValuePrior) *FnValuePrior {
	if p == nil || next == nil {
		return nil
	}
	// Every key begins with the file or with an ID in it.
	inBoth := func(key string) bool {
		file, _, _ := strings.Cut(key, "\x00")
		file, _, _ = strings.Cut(file, "::")
		_, ok := p.Files[file]
		return ok
	}
	added := NewFnValuePrior().Merge(next)
	maps.DeleteFunc(added.candidates, func(k, _ string) bool { return inBoth(k) })
	maps.DeleteFunc(added.registrations, func(k string, _ []*graph.Edge) bool { return inBoth(k) })
	maps.DeleteFunc(added.groups, func(k string, _ *fnValueGroup) bool { return inBoth(k) })
	maps.DeleteFunc(added.goPackages, func(k, _ string) bool { return inBoth(k) })
	for _, ids := range added.callables {
		maps.DeleteFunc(ids, func(id string, _ struct{}) bool { return inBoth(id) })
	}
	return NewFnValuePrior().Merge(p).Merge(added)
}

// Covers reports whether the prior was captured for all the files.
func (p *FnValuePrior) Covers(files []string) bool {
	return p != nil && len(files) > 0 && !slices.ContainsFunc(files, func(f string) bool {
		_, ok := p.Files[f]
		return !ok
	})
}

// fnValueInputsConflict marks a key two prior candidates shared with different
// resolution inputs; no candidate's inputs equal it, so it is never reused.
const fnValueInputsConflict = "\x01conflict"

// fnValuePriorKey keys a candidate or registration by its registering
// function, the captured name and the captured form; the line is left out so
// a save that moves the registration keeps its key.
func fnValuePriorKey(from, name string, edge *graph.Edge) string {
	form, _ := edge.Meta["fn_ref_form"].(string)
	return from + "\x00" + name + "\x00" + form
}

// fnValueCandidateInputs is everything a candidate's resolution reads off the
// candidate itself.
func fnValueCandidateInputs(edge *graph.Edge) string {
	recvHint, _ := edge.Meta["fn_ref_recv_hint"].(string)
	ungated, _ := edge.Meta["fn_value_ungated"].(bool)
	skipGate, _ := edge.Meta["skip_gate"].(bool)
	var b strings.Builder
	b.WriteString(recvHint)
	if ungated {
		b.WriteString("\x00u")
	}
	if skipGate {
		b.WriteString("\x00s")
	}
	return b.String()
}

// changedNames is every name whose function/method identities in the prior's
// files differ between the prior and g now, with the ones that differ: the
// names whose resolution the save can have moved. now is what the files define,
// and count how many functions and methods of a name (or only functions) each
// file has.
func (p *FnValuePrior) changedNames(g graph.Store) (changed map[string][]string, now map[string]map[string]struct{}, count map[fnValueFileName]int) {
	now = make(map[string]map[string]struct{})
	count = make(map[fnValueFileName]int)
	files := make([]string, 0, len(p.Files))
	for f := range p.Files {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		for _, node := range g.GetFileNodes(f) {
			if node == nil || (node.Kind != graph.KindFunction && node.Kind != graph.KindMethod) {
				continue
			}
			count[fnValueFileName{f, node.Name, false}]++
			if node.Kind == graph.KindFunction {
				count[fnValueFileName{f, node.Name, true}]++
			}
			ids := now[node.Name]
			if ids == nil {
				ids = make(map[string]struct{})
				now[node.Name] = ids
			}
			ids[node.ID] = struct{}{}
		}
	}
	changed = make(map[string][]string)
	note := func(some, other map[string]map[string]struct{}) {
		for name, ids := range some {
			for id := range ids {
				if _, both := other[name][id]; !both {
					changed[name] = append(changed[name], id)
				}
			}
		}
	}
	note(p.callables, now)
	note(now, p.callables)
	return changed, now, count
}

// decidedInFile reports whether a candidate is linked to a function of its own
// file whatever other files declare, and the file declares the name as before.
func (p *FnValuePrior) decidedInFile(edge *graph.Edge, name string, changed []string) bool {
	recvHint, _ := edge.Meta["fn_ref_recv_hint"].(string)
	skipGate, _ := edge.Meta["skip_gate"].(bool)
	if recvHint != "" || skipGate {
		return false
	}
	inFile := func(id string) bool { return strings.HasPrefix(id, edge.FilePath+"::") }
	return slices.ContainsFunc(slices.Collect(maps.Keys(p.callables[name])), inFile) && !slices.ContainsFunc(changed, inFile)
}

// reusable returns the registrations a candidate landed before the save, and
// whether they still stand: the candidate is in a file the prior covers, it
// existed there with the same resolution inputs, and no changed file moved
// the identities of the name it captures. If the file has several callables of
// that name (counted as the gate does for the form of the reference), the place
// of the value decides, which a save can move.
func (p *FnValuePrior) reusable(edge *graph.Edge, name string, changed map[string][]string, count map[fnValueFileName]int) ([]*graph.Edge, bool) {
	if p == nil {
		return nil, false
	}
	if _, covered := p.Files[edge.FilePath]; !covered {
		return nil, false
	}
	if ids := changed[name]; len(ids) > 0 && !p.decidedInFile(edge, name, ids) {
		return nil, false
	}
	form, _ := edge.Meta["fn_ref_form"].(string)
	if count[fnValueFileName{edge.FilePath, name, form == fnRefFormBare}] > 1 {
		return nil, false
	}
	key := fnValuePriorKey(edge.From, name, edge)
	inputs, existed := p.candidates[key]
	if existed {
		if inputs != fnValueCandidateInputs(edge) {
			return nil, false
		}
		return p.registrations[key], true
	}
	// The registering function is new (a rename of it, say): the value
	// resolves as the file's other captures of the same name and form did,
	// unless the capture is a self-member one (resolved against the
	// registrar's own type), a registrar carries the captured name (the
	// gate's self-exclusion then depends on who registers it) or the file has
	// several methods of the name (the type of the registrar can decide).
	g := p.groups[fnValueGroupKey(edge.FilePath, name, edge)]
	if g == nil || g.selfRisk || g.inputs != fnValueCandidateInputs(edge) || fnValueRegistrarNamed(edge.From, name) ||
		count[fnValueFileName{edge.FilePath, name, false}] > 1 {
		return nil, false
	}
	if recvHint, _ := edge.Meta["fn_ref_recv_hint"].(string); recvHint == "<self>" {
		return nil, false
	}
	fnValueGroupReused.Add(1)
	return g.regs, true
}

// reusableRegistrations returns, per candidate index, the prior rows of every
// candidate that is reusable. One whose registration gave way to a promoted
// read stays reusable only while the save wrote that read again: once
// `use(Handle)` became `fn := Handle`, nothing but the registration refers to
// Handle, so the candidate is resolved. A read of anything but a function or
// method kept no registration from being stored: the type check linked
// `res.StatusCode` to the field, and its placeholder is back until the next
// check. Resolved by name, it would lead to any method called StatusCode.
//
// A candidate of a file that the prior doesn't cover has nothing to land while
// its registration stands: the file was not re-parsed, only its references were
// bound again.
func (p *FnValuePrior) reusableRegistrations(g graph.Store, candidates []*graph.Edge, goPackages *fnValueGoPackages) map[int][]*graph.Edge {
	changed, now, count := p.changedNames(g)
	reusable := make(map[int][]*graph.Edge, len(candidates))
	for i := range p.standing(g, candidates, changed) {
		reusable[i] = nil
	}
	var reads []graph.EdgeIdentity
	elsewhere := make(map[string][]int) // functions of other files, with the candidates
	for i, edge := range candidates {
		name, _ := edge.Meta[metaFnValueName].(string)
		regs, ok := p.reusable(edge, name, changed, count)
		if !ok {
			continue
		}
		if isUngatedGoFnValue(edge) && p.goPackages[edge.FilePath] != goImportFoldersKey(goPackages.imported(edge.FilePath)) {
			continue // the save changed what the file imports
		}
		reusable[i] = regs
		for _, reg := range regs {
			if !isFnValueRegistration(reg) {
				reads = append(reads, fnValueRegistrationIdentity(edge, reg.To))
			} else if _, here := now[name][reg.To]; !here {
				elsewhere[reg.To] = append(elsewhere[reg.To], i)
			}
		}
	}
	if len(elsewhere) > 0 {
		nodes := g.GetNodesByIDs(slices.Collect(maps.Keys(elsewhere)))
		for id, indexes := range elsewhere {
			if nodes[id] == nil {
				for _, i := range indexes {
					delete(reusable, i)
				}
			}
		}
	}
	if len(reads) == 0 {
		return reusable
	}
	current := findFrameworkEdgesByIdentities(g, reads)
	gone := make(map[int][]string)
	var targets []string
	for i, regs := range reusable {
		for _, reg := range regs {
			if !isFnValueRegistration(reg) && current[fnValueRegistrationIdentity(candidates[i], reg.To)] == nil {
				gone[i] = append(gone[i], reg.To)
				targets = append(targets, reg.To)
			}
		}
	}
	if len(targets) == 0 {
		return reusable
	}
	nodes := g.GetNodesByIDs(targets)
	for i, ids := range gone {
		for _, id := range ids {
			if n := nodes[id]; n != nil && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
				delete(reusable, i)
				break
			}
		}
	}
	return reusable
}

// standing returns the indexes of the candidates outside the prior's files whose
// registration is still in g and whose name no file of the prior changed.
func (p *FnValuePrior) standing(g graph.Store, candidates []*graph.Edge, changed map[string][]string) map[int]struct{} {
	outside := make(map[string]int)
	var from []string
	for i, edge := range candidates {
		name, _ := edge.Meta[metaFnValueName].(string)
		if _, covered := p.Files[edge.FilePath]; covered || len(changed[name]) > 0 {
			continue
		}
		outside[fmt.Sprint(fnValuePriorKey(edge.From, name, edge), edge.Line)] = i
		from = append(from, edge.From)
	}
	standing := make(map[int]struct{})
	if len(outside) == 0 {
		return standing
	}
	for _, edges := range g.GetOutEdgesByNodeIDs(from) {
		for _, edge := range edges {
			if edge == nil || !isFnValueRegistration(edge) || graph.IsUnresolvedTarget(edge.To) {
				continue
			}
			name, _ := edge.Meta[metaFnValueName].(string)
			if i, ok := outside[fmt.Sprint(fnValuePriorKey(edge.From, name, edge), edge.Line)]; ok {
				standing[i] = struct{}{}
			}
		}
	}
	return standing
}

// fnValueGroupReused counts the candidates reused through their file's
// same-name group rather than their own registrar's key (tests).
var fnValueGroupReused atomic.Int64

// republishFnValueRegistration is a prior registration landed again from the candidate at its
// current place.
func republishFnValueRegistration(prior, candidate *graph.Edge) *graph.Edge {
	meta := make(map[string]any, len(prior.Meta))
	for k, v := range prior.Meta {
		meta[k] = v
	}
	return &graph.Edge{
		From:            candidate.From,
		To:              prior.To,
		Kind:            graph.EdgeReferences,
		FilePath:        candidate.FilePath,
		Line:            candidate.Line,
		Confidence:      prior.Confidence,
		ConfidenceLabel: prior.ConfidenceLabel,
		Origin:          prior.Origin,
		Meta:            meta,
	}
}

// fnValueReused / fnValueResolved count the candidates republished from a
// prior and resolved (tests and the per-save log).
var fnValueReused, fnValueResolved atomic.Int64

// FnValueGateCounts returns how many fn-value candidates were republished
// from a prior and how many resolved, since the process started.
func FnValueGateCounts() (reused, resolved int64) {
	return fnValueReused.Load(), fnValueResolved.Load()
}

// ResolveFnValuesAgain gates the function values with the given names, by the function
// that has them. One row can be both a read and a value's registration
// (fnValuePromotedReads): when a save takes it for the read, the value has none.
func ResolveFnValuesAgain(g graph.Store, names map[string]map[string]struct{}) int {
	from := slices.Sorted(maps.Keys(names))
	outByNode := g.GetOutEdgesByNodeIDs(from)
	var candidates []*graph.Edge
	for _, id := range from {
		for _, edge := range outByNode[id] {
			if edge == nil || edge.Kind != graph.EdgeReferences || edge.Meta["via"] != fnValueCandidateVia {
				continue
			}
			name, _ := edge.Meta[metaFnValueName].(string)
			if _, again := names[id][name]; again && !isFnValueNonTarget(name) {
				candidates = append(candidates, edge)
			}
		}
	}
	return resolveFnValueCandidates(g, candidates, nil, newFnValueGoPackages(g, candidates))
}

// ResolveFnValueCallbacksForFiles gates the fn-value candidates recorded in
// files, republishing from prior what the save cannot have moved. It is the
// per-save pass for a save that re-parsed the files without moving anything
// the framework pass re-derives (a body edit): the files' registrations were
// evicted with them and nothing else lands them again.
func ResolveFnValueCallbacksForFiles(g graph.Store, files []string, prior *FnValuePrior) int {
	if g == nil || len(files) == 0 {
		return 0
	}
	inFiles := make(map[string]struct{}, len(files))
	var ids []string
	for _, f := range files {
		inFiles[f] = struct{}{}
		for _, node := range g.GetFileNodes(f) {
			if node != nil && node.ID != "" {
				ids = append(ids, node.ID)
			}
		}
	}
	sort.Strings(ids)
	var candidates []*graph.Edge
	outByNode := g.GetOutEdgesByNodeIDs(ids)
	for _, id := range ids {
		for _, edge := range outByNode[id] {
			if edge == nil || edge.Meta == nil || edge.Kind != graph.EdgeReferences {
				continue
			}
			if _, ok := inFiles[edge.FilePath]; !ok {
				continue
			}
			if via, _ := edge.Meta["via"].(string); via != fnValueCandidateVia {
				continue
			}
			name, _ := edge.Meta[metaFnValueName].(string)
			if name == "" || isFnValueNonTarget(name) {
				continue
			}
			candidates = append(candidates, edge)
		}
	}
	return resolveFnValueCandidates(g, candidates, prior, goPackagesFromRows(g, files, outByNode))
}
