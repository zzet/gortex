package resolver

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// An exact file link is useful for navigation but does not establish that
// unrelated symbols in the target's directory are visible to Ruby callers.
func isExactFileLink(e *graph.Edge) bool {
	path, _ := e.Meta[graph.RelativeFileLinkMeta].(string)
	return path != ""
}

// fileLinkOnlyTargets returns targets that have exact file-link evidence but
// no ordinary import evidence from the same source file. Read full edges only
// for Ruby files: the narrow adjacency projections intentionally omit Meta.
func (r *Resolver) fileLinkOnlyTargets(rubyFiles []string) (map[string]map[string]string, map[string][]string) {
	ordinaryFiles := make(map[string][]string)
	var result map[string]map[string]string
	for row := range graph.EdgesInScopeSeq(r.graph, nil, rubyFiles, graph.EdgeImports) {
		e := row.Edge
		if e == nil {
			continue
		}
		file := e.FilePath
		if row.Source != nil && row.Source.FilePath != "" {
			file = row.Source.FilePath
		}
		if hint := r.ordinaryRubyFileReachability(e, file); hint != "" {
			ordinaryFiles[file] = append(ordinaryFiles[file], hint)
		}
		if result == nil {
			result = make(map[string]map[string]string)
		}
		if result[file] == nil {
			result[file] = make(map[string]string)
		}
		// An ordinary import wins when both forms name the same target,
		// independently of iteration order.
		if previous, exists := result[file][e.To]; !exists || previous != "" {
			result[file][e.To] = r.exactFileReachability(e, file)
		}
	}
	return result, ordinaryFiles
}

// filterFileLinkReachability preserves the normal adjacency projection and
// removes only directory-wide evidence contributed solely by exact file links.
func (r *Resolver) filterFileLinkReachability(projected map[string][]string, sources map[string]*graph.Node) {
	// Interactive preparation has already hydrated caller nodes. Reuse their
	// language evidence when the directory index is intentionally lazy.
	languages := map[string]string{}
	if r.dirIndex == nil {
		for _, node := range sources {
			if node == nil || node.FilePath == "" || node.Language == "" {
				continue
			}
			if languages[node.FilePath] != "ruby" {
				languages[node.FilePath] = node.Language
			}
		}
	}
	var rubyFiles, unknown []string
	for file, targets := range projected {
		if len(targets) == 0 {
			continue
		}
		known := false
		for _, identity := range r.dirIndex[filePathDir(file)] {
			if identity.FilePath != file {
				continue
			}
			known = true
			if identity.Language == "ruby" {
				rubyFiles = append(rubyFiles, file)
			}
			break
		}
		if !known {
			if language := languages[file]; language != "" {
				if language == "ruby" {
					rubyFiles = append(rubyFiles, file)
				}
			} else {
				unknown = append(unknown, file)
			}
		}
	}
	// Indexed Ruby file nodes have the recording path as their ID, including
	// extensionless shebang scripts. Batch the uncached file-node lookups.
	if len(unknown) > 0 {
		for file, node := range r.graph.GetNodesByIDs(unknown) {
			if node != nil && node.Kind == graph.KindFile && node.Language == "ruby" {
				rubyFiles = append(rubyFiles, file)
			}
		}
	}
	if len(rubyFiles) == 0 {
		return
	}
	fileLinks, ordinaryFiles := r.fileLinkOnlyTargets(rubyFiles)
	for file, targets := range projected {
		links := fileLinks[file]
		if len(links) == 0 && len(ordinaryFiles[file]) == 0 {
			continue
		}
		// Projection result slices may be backed by an immutable layer cache.
		var kept []string
		for _, target := range targets {
			if exact := links[target]; exact != "" {
				if exact != exactFileReachabilityPrefix {
					kept = append(kept, exact)
				}
			} else {
				kept = append(kept, target)
			}
		}
		projected[file] = append(kept, ordinaryFiles[file]...)
	}
}

// Exact file evidence lives in the same pass-scoped reachability sets as
// directories, with a prefix that cannot occur in an indexed path. The bare
// prefix represents an exact import whose file is not present.
const exactFileReachabilityPrefix = "\x00file:"

func (r *Resolver) exactFileReachability(e *graph.Edge, caller string) string {
	target, _ := e.Meta[graph.RelativeFileLinkMeta].(string)
	if target == "" {
		return ""
	}
	// Imports may be unresolved when the first reachability pass is built.
	id := e.To
	if graph.IsUnresolvedTarget(id) || strings.HasPrefix(id, "external::") {
		id = relativeFileLinkTarget(r.cachedGetNode, caller, r.callerRepoPrefix(e), target)
	}
	if id == "" {
		return exactFileReachabilityPrefix
	}
	if node := r.cachedGetNode(id); node != nil && node.Kind == graph.KindFile {
		return exactFileReachabilityPrefix + node.FilePath
	}
	return exactFileReachabilityPrefix
}

// Ordinary require searches Ruby's runtime load path. An indexed file below
// a caller ancestor is useful static evidence only when a literal multi-part
// spec has exactly one such Ruby file in the same repository. Preserve the
// ordinary directory contribution and never rewrite the import edge from this
// heuristic. Ambiguous paths or bare gem names supply no file-level evidence.
func (r *Resolver) ordinaryRubyFileReachability(e *graph.Edge, caller string) string {
	spec, _ := e.Meta[graph.RubyRequirePathMeta].(string)
	if !strings.Contains(spec, "/") || !strings.HasSuffix(spec, ".rb") || strings.Contains(spec, "\\") {
		return ""
	}
	for _, part := range strings.Split(spec, "/") {
		if part == "" || part == "." || part == ".." {
			return ""
		}
	}
	var repo string
	if r.dirIndex != nil {
		for _, node := range r.dirIndex[filePathDir(caller)] {
			if node.FilePath == caller {
				repo = node.RepoPrefix
				break
			}
		}
	} else {
		repo = r.callerRepoPrefix(e)
	}
	var candidates []string
	for dir := filePathDir(caller); ; dir = filePathDir(dir) {
		candidate := spec
		if dir != "" && dir != "." {
			candidate = dir + "/" + spec
		}
		candidates = append(candidates, candidate)
		if dir == "" || dir == "." || dir == repo || filePathDir(dir) == dir {
			break
		}
	}
	var found string
	accept := func(file string) bool {
		if found != "" && found != file {
			return false
		}
		found = file
		return true
	}
	if r.dirIndex != nil {
		for _, candidate := range candidates {
			for _, node := range r.dirIndex[filePathDir(candidate)] {
				if node.FilePath == candidate && node.Language == "ruby" && node.RepoPrefix == repo && !accept(node.FilePath) {
					return ""
				}
			}
		}
	} else {
		// The incremental path deliberately keeps its directory index lazy.
		// Probe all candidate paths in one read instead of one query per ancestor.
		for _, node := range r.graph.GetNodesByIDs(candidates) {
			if node != nil && node.Kind == graph.KindFile && node.Language == "ruby" && node.RepoPrefix == repo && !accept(node.FilePath) {
				return ""
			}
		}
	}

	if found == "" {
		return ""
	}
	return exactFileReachabilityPrefix + found
}

func exactFileReachable(reachable map[string]struct{}, file string) bool {
	_, ok := reachable[exactFileReachabilityPrefix+file]
	return file != "" && ok
}

// rubyCoreReceiverConstants are the core Ruby constants whose methods the
// language supplies itself. A repository may reopen one, but without an
// in-repository owner a call such as File.expand_path has no project method
// to bind to, and the generic name fallback must leave it open.
var rubyCoreReceiverConstants = map[string]struct{}{
	"ARGF": {}, "ARGV": {}, "BasicObject": {}, "Binding": {}, "Class": {},
	"Comparable": {}, "Complex": {}, "ConditionVariable": {}, "Data": {},
	"Dir": {}, "ENV": {}, "Encoding": {}, "Enumerable": {}, "Enumerator": {},
	"Exception": {}, "FalseClass": {}, "Fiber": {}, "File": {}, "FileTest": {},
	"Float": {}, "GC": {}, "Hash": {}, "IO": {}, "Integer": {}, "Kernel": {},
	"Marshal": {}, "MatchData": {}, "Math": {}, "Method": {}, "Module": {},
	"Mutex": {}, "NilClass": {}, "Numeric": {}, "Object": {}, "ObjectSpace": {},
	"Proc": {}, "Process": {}, "Queue": {}, "Random": {}, "Range": {},
	"Rational": {}, "Regexp": {}, "RubyVM": {}, "Signal": {}, "SizedQueue": {},
	"String": {}, "Struct": {}, "Symbol": {}, "Thread": {}, "ThreadGroup": {},
	"Time": {}, "TrueClass": {}, "UnboundMethod": {},
}

// rubyCoreReceiverWithoutOwner reports whether a Ruby call on an unqualified
// core constant cannot name any class or module that the repository declares.
// A nested declaration of the same name is not an unqualified owner unless it
// shares the caller's file.
func (r *Resolver) rubyCoreReceiverWithoutOwner(e *graph.Edge) bool {
	if e == nil || e.Kind != graph.EdgeCalls || e.Meta == nil || e.Meta["recv_const_qualified"] == true {
		return false
	}
	recv, _ := e.Meta["recv_const"].(string)
	if _, core := rubyCoreReceiverConstants[recv]; !core {
		return false
	}
	repo := r.callerRepoPrefix(e)
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(recv, repo, e) {
		if n.Language != "ruby" || (n.Kind != graph.KindType && n.Kind != graph.KindPackage) {
			continue
		}
		if n.FilePath == e.FilePath || n.Meta["ruby_nested_constant"] != true {
			return false
		}
	}
	return true
}

// A constant receiver in a literally required Ruby file is stronger evidence
// than a method of the same name in the caller's directory. Like the Rails
// convention pass, bind the class when its method is inherited rather than
// guessing another class's method. Only use this when the exact import gives
// one matching class; ordinary imports and untyped/ambiguous calls fall back.
func (r *Resolver) rubyRequiredReceiver(e *graph.Edge, method string) *graph.Node {
	if e.Kind != graph.EdgeCalls {
		return nil
	}
	recv, _ := e.Meta["recv_const"].(string)
	if recv == "" || e.Meta["recv_const_qualified"] == true {
		return nil
	}
	reachable := r.reachableDirsByFile[e.FilePath]
	hasExact := false
	for key := range reachable {
		if strings.HasPrefix(key, exactFileReachabilityPrefix) {
			hasExact = true
			break
		}
	}
	if !hasExact {
		return nil
	}
	repo := r.callerRepoPrefix(e)
	var owners []*graph.Node
	seen := map[string]bool{}
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(recv, repo, e) {
		if n.Language != "ruby" || (n.Kind != graph.KindType && n.Kind != graph.KindPackage) {
			continue
		}
		if n.FilePath == e.FilePath {
			return nil // the caller itself declares this name; defer to normal lookup
		}
		if n.Meta["ruby_nested_constant"] == true || !exactFileReachable(reachable, n.FilePath) {
			continue
		}
		if !seen[n.ID] {
			seen[n.ID] = true
			owners = append(owners, n)
		}
	}
	if len(owners) == 0 {
		return nil
	}
	// A Ruby class can be reopened in several files that the caller requires.
	// Those declarations name one class, so pick a canonical declaration
	// instead of leaving the call to ranking, where an unrelated nested class
	// of the same name could win. The usual class file (post.rb for Post)
	// comes first, then the smallest id.
	recvFile := strings.ToLower(recv) + ".rb"
	ownerRank := func(n *graph.Node) int {
		if strings.EqualFold(filepath.Base(n.FilePath), recvFile) {
			return 0
		}
		return 1
	}
	slices.SortFunc(owners, func(a, b *graph.Node) int {
		return cmp.Or(cmp.Compare(ownerRank(a), ownerRank(b)), cmp.Compare(a.ID, b.ID))
	})
	owner := owners[0]
	ownerFiles := map[string]bool{}
	for _, o := range owners {
		ownerFiles[o.FilePath] = true
	}
	var methods []*graph.Node
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(method, repo, e) {
		if n.Kind == graph.KindMethod && ownerFiles[n.FilePath] && nodeReceiverType(n) == recv {
			methods = append(methods, n)
		}
	}
	if pick := methodOfOneType(methods); pick != nil {
		return pick
	}
	return owner
}
