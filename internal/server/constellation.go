package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
	"go.uber.org/zap"
)

const (
	constellationNodeLimit = 1600
	constellationEdgeLimit = 3000
	graphPreviewCacheLimit = 4
)

// graphPreviewRebuildInterval limits how often a moved store rebuilds a
// preview. An entry whose store has not moved serves as fresh indefinitely;
// once the mutation revision moves, the entry keeps serving (marked stale)
// until it is this old, and only then does a request rebuild it. A live daemon
// mutates constantly and a cold build of a large store takes minutes, so
// without the interval every request would rebuild. A var so tests can expire
// entries immediately.
var graphPreviewRebuildInterval = 60 * time.Second

type graphPreviewNode struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Kind   graph.NodeKind `json:"kind"`
	File   string         `json:"file_path,omitempty"`
	Repo   string         `json:"repo_prefix,omitempty"`
	Line   int            `json:"start_line,omitempty"`
	Degree int            `json:"degree"`
}

type constellationNode struct {
	graphPreviewNode
	X int `json:"x"`
	Y int `json:"y"`
}

// Edges contain source index, target index and bit flags (bit 0: cross-repository, bit 1: call).
type constellationEdge [3]int

const (
	previewCross = 1 << iota
	previewCall
)

const (
	previewRetryAfterSeconds = "5"
	previewScopeRemedyHint   = "Preview rebuild yielded to store maintenance; scope by repo or kind for faster updates"
	previewYielded503Message = "Graph preview rebuild yielded to store maintenance; retry shortly or scope by repo or kind"
)

type constellationSnapshot struct {
	Nodes      []constellationNode `json:"nodes"`
	Edges      []constellationEdge `json:"edges"`
	TotalNodes int                 `json:"total_nodes"`
	TotalEdges int                 `json:"total_edges"`
	View       *BaseScopedRider    `json:"view,omitempty"`
}

type graphPreviewEntry struct {
	key      string
	revision uint64
	builtAt  time.Time
	body     []byte
	etag     string
	// changed records that the corpus moved during the build. The snapshot is
	// internally consistent but already old, so it never answers as fresh.
	changed bool
}

type graphPreviewCache struct {
	mu      sync.Mutex
	entries []graphPreviewEntry
	once    sync.Once
	build   chan struct{}
}

func (c *graphPreviewCache) lookup(key string) (graphPreviewEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.entries {
		if c.entries[i].key == key {
			return c.entries[i], true
		}
	}
	return graphPreviewEntry{}, false
}

func (c *graphPreviewCache) remember(entry graphPreviewEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = slices.DeleteFunc(c.entries, func(old graphPreviewEntry) bool { return old.key == entry.key })
	if len(c.entries) == graphPreviewCacheLimit {
		c.entries = slices.Delete(c.entries, 0, 1)
	}
	c.entries = append(c.entries, entry)
}

func (h *Handler) handleConstellation(w http.ResponseWriter, r *http.Request) {
	h.handleGraphPreview(w, r, false)
}

func (h *Handler) handleGraph3D(w http.ResponseWriter, r *http.Request) {
	h.handleGraphPreview(w, r, true)
}

func (h *Handler) handleGraphPreview(w http.ResponseWriter, r *http.Request, threeD bool) {
	q := r.URL.Query()
	if len(r.URL.RawQuery) > 16384 || len(q["repo"]) > 256 || len(q["kind"]) > 64 || len(q["exclude_repo"]) > 256 {
		WriteJSONError(w, http.StatusBadRequest, "Graph preview filters exceed their limits")
		return
	}
	// Individual values are short identifiers; an oversized one is an abuse of
	// the endpoint, not a filter.
	for _, values := range [][]string{q["repo"], q["kind"], q["exclude_repo"]} {
		for _, v := range values {
			if len(v) > 255 {
				WriteJSONError(w, http.StatusBadRequest, "Graph preview filters exceed their limits")
				return
			}
		}
	}
	repos, err := h.resolveRepoFilter(strings.TrimSpace(q.Get("project")), "")
	if err != nil {
		WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, repo := range q["repo"] {
		if repo = strings.TrimSpace(repo); repo != "" {
			if repos == nil {
				repos = make(map[string]struct{})
			}
			repos[repo] = struct{}{}
		}
	}
	kinds := make(map[string]bool)
	for _, kind := range q["kind"] {
		if kind = strings.TrimSpace(kind); kind != "" {
			kinds[kind] = true
		}
	}
	// Exclusions express a wide selection within the wire limits: the corpus
	// minus the named repositories, still ranked inside that scope. When an
	// explicit repo/project selection is also present, subtract exclusions up
	// front so both SQLite and in-memory backends enforce the identical filter.
	excludes := make(map[string]struct{})
	for _, repo := range q["exclude_repo"] {
		if repo = strings.TrimSpace(repo); repo != "" {
			excludes[repo] = struct{}{}
		}
	}
	if repos != nil && len(excludes) > 0 {
		for repo := range excludes {
			delete(repos, repo)
		}
		clear(excludes)
	}
	emptyRepoScope := repos != nil && len(repos) == 0
	scope := graph.PreviewScope{
		Repos:        slices.Sorted(maps.Keys(repos)),
		NodeKinds:    slices.Sorted(maps.Keys(kinds)),
		ExcludeRepos: slices.Sorted(maps.Keys(excludes)),
	}
	// A cache key records resolved scope (rather than a potentially changed
	// project configuration), the request's view selector for the rider, and
	// the withdrawn-repository epoch so withdrawing a repository invalidates
	// pre-withdrawal previews immediately.
	withdrawnEpoch := graph.WithdrawnRepoEpoch(h.graph)
	keyJSON, _ := json.Marshal([6]any{threeD, repos, kinds, excludes, requestViewCWD(r), withdrawnEpoch})
	key := string(keyJSON)
	var prefix string
	if len(repos) == 1 {
		for repo := range repos {
			prefix = repo
		}
	}
	read := h.beginBaseRead(r, prefix, graphview.CapSyntaxGraph, graphview.CapResolutionLocal)
	defer read.release()
	store, pinnedWithdrawn := h.storeFor(r, read)
	revision, hasRevision := store.(interface{ MutationRevision() uint64 })
	// Fresh means the store has not moved since the entry was built: it answers
	// with its ETag for as long as that holds. Once the store moves the entry is
	// stale, and keeps serving as such until it is graphPreviewRebuildInterval
	// old; past that a request rebuilds it.
	current := func(entry graphPreviewEntry) bool {
		return hasRevision && !entry.changed && revision.MutationRevision() == entry.revision &&
			read.pin.ValidateCurrent() != graphview.ErrBaseCorpusChanged
	}
	c := &h.graphPreview
	if !pinnedWithdrawn {
		if entry, ok := c.lookup(key); ok {
			if current(entry) {
				writeGraphPreview(w, r, entry, false, "")
				return
			}
			if time.Since(entry.builtAt) < graphPreviewRebuildInterval {
				writeGraphPreview(w, r, entry, true, "")
				return
			}
		}
	}
	c.once.Do(func() { c.build = make(chan struct{}, 1) })
	select {
	case c.build <- struct{}{}:
		defer func() { <-c.build }()
	case <-r.Context().Done():
		return
	default:
		if !pinnedWithdrawn {
			if entry, ok := c.lookup(key); ok {
				writeGraphPreview(w, r, entry, !current(entry), "")
				return
			}
		}
		w.Header().Add("Access-Control-Expose-Headers", "Retry-After")
		w.Header().Set("Retry-After", previewRetryAfterSeconds)
		WriteJSONError(w, http.StatusServiceUnavailable, "Graph preview is being prepared; retry shortly")
		return
	}
	var start uint64
	if hasRevision {
		start = revision.MutationRevision()
	}
	corpus, err := readGraphPreview(r.Context(), store, scope, emptyRepoScope, threeD)
	var snapshot any
	var view **BaseScopedRider
	if err == nil {
		// Exclusions narrow an otherwise unscoped selection: as a display
		// filter they become the corpus's repositories minus the excluded ones.
		visibleRepos := repos
		if visibleRepos == nil && len(excludes) > 0 {
			visibleRepos = corpusReposExcept(corpus, excludes)
		}
		if threeD {
			scene := buildGraph3D(r.Context(), corpus, visibleRepos, kinds)
			snapshot, view = &scene, &scene.View
		} else {
			preview := selectConstellation(r.Context(), corpus, visibleRepos, kinds)
			snapshot, view = &preview, &preview.View
		}
	}
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		if errors.Is(err, graph.ErrPreviewPreempted) || errors.Is(err, context.Canceled) {
			if !pinnedWithdrawn {
				if entry, ok := c.lookup(key); ok {
					writeGraphPreview(w, r, entry, true, previewScopeRemedyHint)
					return
				}
			}
			w.Header().Add("Access-Control-Expose-Headers", "Retry-After")
			w.Header().Set("Retry-After", previewRetryAfterSeconds)
			WriteJSONError(w, http.StatusServiceUnavailable, previewYielded503Message)
			return
		}
		h.logger.Warn("graph preview read failed", zap.Error(err))
		WriteJSONError(w, http.StatusInternalServerError, "Graph preview could not be read")
		return
	}
	*view = read.close()
	changed := (hasRevision && revision.MutationRevision() != start) || (*view != nil && (*view).BaseChanged) || graph.WithdrawnRepoEpoch(store) != withdrawnEpoch
	body, err := json.Marshal(snapshot)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "Graph preview encoding failed")
		return
	}
	entry := graphPreviewEntry{key: key, revision: start, builtAt: time.Now(), body: body, etag: fmt.Sprintf(`"%x"`, sha256.Sum256(body)), changed: changed}
	// The ranked SQLite build reads in one transaction, so a build the store
	// moved under is old but internally consistent and may serve as stale. A
	// generic reader has no snapshot guarantee: its changed build is served
	// once and never cached. Pinned pre-withdrawal reads never populate the
	// shared cache.
	_, snapshotSafe := store.(graphPreviewTopReader)
	if !pinnedWithdrawn && hasRevision && (!changed || snapshotSafe) {
		c.remember(entry)
	}
	writeGraphPreview(w, r, entry, changed, "")
}

// corpusReposExcept is every repository prefix the corpus holds (including the
// empty prefix) except the excluded ones.
func corpusReposExcept(corpus graphPreviewCorpus, excludes map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{})
	for _, n := range corpus.nodes {
		if _, skip := excludes[n.Repo]; !skip {
			out[n.Repo] = struct{}{}
		}
	}
	return out
}

func writeGraphPreview(w http.ResponseWriter, r *http.Request, entry graphPreviewEntry, stale bool, hint string) {
	w.Header().Set("Content-Type", "application/json")
	if stale {
		expose := "X-Gortex-Snapshot-Stale, Age"
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Gortex-Snapshot-Stale", "true")
		age := max(0, int(time.Since(entry.builtAt)/time.Second))
		w.Header().Set("Age", strconv.Itoa(age))
		if hint != "" {
			w.Header().Set("X-Gortex-Snapshot-Hint", hint)
			expose += ", X-Gortex-Snapshot-Hint"
		}
		w.Header().Add("Access-Control-Expose-Headers", expose)
	} else {
		w.Header().Add("Access-Control-Expose-Headers", "X-Gortex-Snapshot-Stale")
		w.Header().Set("Cache-Control", "private, no-cache")
		w.Header().Set("ETag", entry.etag)
		for _, tag := range strings.Split(r.Header.Get("If-None-Match"), ",") {
			tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/")
			if tag == entry.etag || tag == "*" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	_, _ = w.Write(entry.body)
}

// graphPreviewTopReader is the bounded preview build: SQL ranks the scope's
// nodes by corpus degree, hydrates the best, and reads only edges between
// them, so a preview costs O(selection) memory instead of O(corpus).
// perRepoLimit > 0 selects each repository's own top nodes (the 3D scene's
// groups).
type graphPreviewTopReader interface {
	ReadGraphPreviewTop(ctx context.Context, scope graph.PreviewScope, includeCalls bool, maxNodes, perRepoLimit int, size func(int, int), node func(graph.Node, int), edge func(string, string, int)) error
}

type graphPreviewCountsReader interface {
	ReadGraphPreviewCounts(ctx context.Context) (int, int, error)
}

type graphPreviewCorpus struct {
	nodes []graphPreviewNode
	edges []constellationEdge
	// totals, when known, are the store's corpus counts. A bounded build reads
	// only its selection, so the slices cannot stand in for the corpus.
	totalsKnown bool
	totalNodes  int
	totalEdges  int
}

func readGraphPreview(ctx context.Context, store graph.Store, scope graph.PreviewScope, emptyRepoScope, threeD bool) (graphPreviewCorpus, error) {
	var corpus graphPreviewCorpus
	ids := make(map[string]int)
	// Call flags are cheap per row and every consumer uses them: the 3D scene
	// highlights calls, and the web UI derives its edge kinds from them.
	if emptyRepoScope {
		if counts, ok := store.(graphPreviewCountsReader); ok {
			nodes, edges, err := counts.ReadGraphPreviewCounts(ctx)
			if err != nil {
				return graphPreviewCorpus{}, err
			}
			return graphPreviewCorpus{totalsKnown: true, totalNodes: nodes, totalEdges: edges}, nil
		}
	} else if top, ok := store.(graphPreviewTopReader); ok {
		// The 3D scene ranks per repository so every repo keeps its own
		// nodes; the constellation ranks scope-wide.
		perRepo := 0
		if threeD {
			perRepo = maxGalaxyNodes
		}
		err := top.ReadGraphPreviewTop(ctx, scope, true, constellationNodeLimit, perRepo, func(nodes, edges int) {
			corpus.totalsKnown, corpus.totalNodes, corpus.totalEdges = true, nodes, edges
			nodeCap := max(0, min(nodes, constellationNodeLimit))
			edgeCap := max(0, min(edges, constellationEdgeLimit))
			corpus.nodes = make([]graphPreviewNode, 0, nodeCap)
			corpus.edges = make([]constellationEdge, 0, edgeCap)
			ids = make(map[string]int, nodeCap)
		}, func(n graph.Node, degree int) {
			ids[n.ID] = len(corpus.nodes)
			corpus.nodes = append(corpus.nodes, graphPreviewNode{ID: n.ID, Name: n.Name, Kind: n.Kind, File: n.FilePath, Line: n.StartLine, Repo: n.RepoPrefix, Degree: degree})
		}, func(from, to string, flags int) {
			a, aok := ids[from]
			b, bok := ids[to]
			if !aok || !bok {
				return
			}
			corpus.edges = append(corpus.edges, constellationEdge{a, b, flags})
		})
		return corpus, err
	}
	// A reader that cannot rank in the store reads the light corpus and the
	// selectors filter it, as before.
	for n := range graph.NodesLightSeq(graph.BindReadContext(store, ctx)) {
		if err := ctx.Err(); err != nil {
			return graphPreviewCorpus{}, err
		}
		ids[n.ID] = len(corpus.nodes)
		corpus.nodes = append(corpus.nodes, graphPreviewNode{ID: n.ID, Name: n.Name, Kind: n.Kind, File: n.FilePath, Line: n.StartLine, Repo: n.RepoPrefix})
	}
	all := store.AllEdges
	if light, ok := store.(graph.LightEdgeScanner); ok {
		all = func() []*graph.Edge { return light.AllEdgesLight() }
	}
	for _, e := range all() {
		if err := ctx.Err(); err != nil {
			return graphPreviewCorpus{}, err
		}
		a, aok := ids[e.From]
		b, bok := ids[e.To]
		if !aok || !bok {
			continue
		}
		var flags int
		if e.CrossRepo {
			flags |= previewCross
		}
		if e.Kind == graph.EdgeCalls {
			flags |= previewCall
		}
		corpus.nodes[a].Degree++
		corpus.nodes[b].Degree++
		corpus.edges = append(corpus.edges, constellationEdge{a, b, flags})
	}
	return corpus, ctx.Err()
}

func previewNodeVisible(n graphPreviewNode, repos map[string]struct{}, kinds map[string]bool) bool {
	if _, ok := repos[n.Repo]; repos != nil && !ok {
		return false
	}
	if len(kinds) == 0 {
		return n.Kind != graph.KindFile
	}
	return kinds[string(n.Kind)]
}

func selectConstellation(ctx context.Context, corpus graphPreviewCorpus, repos map[string]struct{}, kinds map[string]bool) constellationSnapshot {
	nodes, edges := corpus.nodes, corpus.edges
	result := constellationSnapshot{Nodes: []constellationNode{}, Edges: []constellationEdge{}, TotalNodes: len(nodes), TotalEdges: len(edges)}
	if corpus.totalsKnown {
		result.TotalNodes, result.TotalEdges = corpus.totalNodes, corpus.totalEdges
	}
	visible := make([]int, 0, len(nodes))
	for i, n := range nodes {
		if previewNodeVisible(n, repos, kinds) {
			visible = append(visible, i)
		}
	}
	slices.SortFunc(visible, func(a, b int) int {
		if order := cmp.Compare(nodes[b].Degree, nodes[a].Degree); order != 0 {
			return order
		}
		return cmp.Compare(nodes[a].ID, nodes[b].ID)
	})
	visible = visible[:min(len(visible), constellationNodeLimit)]
	selected := make([]int, len(nodes))
	for i := range selected {
		selected[i] = -1
	}
	for _, i := range visible {
		selected[i] = len(result.Nodes)
		result.Nodes = append(result.Nodes, constellationNode{graphPreviewNode: nodes[i]})
	}
	ranked := make(constellationEdgeHeap, 0, constellationEdgeLimit)
	// Rank by the degree on the complete corpus, as the browser did before
	// applying display filters. Keep a bounded set rather than sorting all edges.
	for _, e := range edges {
		a, b := selected[e[0]], selected[e[1]]
		if a < 0 || b < 0 || a == b {
			continue
		}
		row := rankedConstellationEdge{constellationEdge{a, b, e[2]}, nodes[e[0]].Degree + nodes[e[1]].Degree}
		keepPreviewEdge(&ranked, row)
	}
	result.Edges = sortedPreviewEdges(ranked)
	layoutConstellation(ctx, result.Nodes, result.Edges)
	return result
}

type rankedConstellationEdge struct {
	edge  constellationEdge
	score int
}
type constellationEdgeHeap []rankedConstellationEdge

func compareConstellationEdge(a, b rankedConstellationEdge) int {
	if order := cmp.Compare(a.score, b.score); order != 0 {
		return order
	}
	return slices.Compare(b.edge[:], a.edge[:])
}
func (h constellationEdgeHeap) Len() int           { return len(h) }
func (h constellationEdgeHeap) Less(i, j int) bool { return compareConstellationEdge(h[i], h[j]) < 0 }
func (h constellationEdgeHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *constellationEdgeHeap) Push(x any)        { *h = append(*h, x.(rankedConstellationEdge)) }
func (h *constellationEdgeHeap) Pop() any          { i := len(*h) - 1; x := (*h)[i]; *h = (*h)[:i]; return x }

// Deterministic bounded force layout: repulsion samples at most 32 points per
// node, and attraction uses one spring per visible undirected pair. Coordinates
// are fixed-point thousandths in a centered 22 by 13 display rectangle.
func layoutConstellation(ctx context.Context, nodes []constellationNode, edges []constellationEdge) {
	type point struct{ x, y float64 }
	n := len(nodes)
	if n < 2 {
		return
	}
	pos, force := make([]point, n), make([]point, n)
	for i := range pos {
		r := math.Sqrt(float64(i) + 0.5)
		theta := float64(i) * 2.399963229728653
		pos[i] = point{r * math.Cos(theta), r * math.Sin(theta)}
	}
	springs := make([][2]int, 0, len(edges))
	seen := make(map[[2]int]bool, len(edges))
	for _, e := range edges {
		k := [2]int{min(e[0], e[1]), max(e[0], e[1])}
		if !seen[k] {
			seen[k] = true
			springs = append(springs, k)
		}
	}
	const rounds = 80
	samples := min(32, n-1)
	for round := range rounds {
		if ctx.Err() != nil {
			return
		}
		for i, p := range pos {
			f := point{-.035 * p.x, -.035 * p.y}
			for s := range samples {
				j := i + 1 + (s*(n-1)/samples+round)%(n-1)
				if j >= n {
					j -= n
				}
				dx, dy := p.x-pos[j].x, p.y-pos[j].y
				rep := 1.4 / (dx*dx + dy*dy + .25)
				f.x += dx * rep
				f.y += dy * rep
			}
			force[i] = f
		}
		for _, e := range springs {
			a, b := e[0], e[1]
			dx, dy := (pos[b].x-pos[a].x)*.055, (pos[b].y-pos[a].y)*.055
			force[a].x += dx
			force[a].y += dy
			force[b].x -= dx
			force[b].y -= dy
		}
		step := .65*(1-float64(round)/rounds) + .04
		for i, f := range force {
			pos[i].x += step * max(-2, min(2, f.x))
			pos[i].y += step * max(-2, min(2, f.y))
		}
	}
	lo, hi := pos[0], pos[0]
	for _, p := range pos {
		lo.x = min(lo.x, p.x)
		lo.y = min(lo.y, p.y)
		hi.x = max(hi.x, p.x)
		hi.y = max(hi.y, p.y)
	}
	scale := min(22000/max(.001, hi.x-lo.x), 13000/max(.001, hi.y-lo.y))
	for i, p := range pos {
		nodes[i].X = int(math.Round((p.x - (lo.x+hi.x)/2) * scale))
		nodes[i].Y = int(math.Round((p.y - (lo.y+hi.y)/2) * scale))
	}
}
