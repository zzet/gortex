package server

import (
	"cmp"
	"container/heap"
	"context"
	"math"
	"slices"
	"unicode/utf16"
)

// All scenes share one compact node table. Coordinates are thousandths of a
// world unit; in City, Y is the height of the building rather than its base.
// A point is [node_index, x, y, z, hot]. Edges use the shared node table too.
type graph3DPoint [5]int

type graph3DGroup struct {
	Repo   string         `json:"repo"`
	Origin [3]int         `json:"origin"`
	Points []graph3DPoint `json:"points"`
}

type graph3DScene struct {
	Groups []graph3DGroup      `json:"groups"`
	Edges  []constellationEdge `json:"edges"`
}

type graph3DSnapshot struct {
	Nodes      []graphPreviewNode `json:"nodes"`
	Galaxies   graph3DScene       `json:"galaxies"`
	Strata     graph3DScene       `json:"strata"`
	City       graph3DScene       `json:"city"`
	TotalNodes int                `json:"total_nodes"`
	TotalEdges int                `json:"total_edges"`
	View       *BaseScopedRider   `json:"view,omitempty"`
}

const (
	maxGalaxyRepos = 16
	maxGalaxyNodes = 80
	maxGalaxyEdges = 500
	maxStrataRepos = 8
	maxStrataNodes = 60
	maxStrataEdges = 400
	maxCityRepos   = 12
	maxCityNodes   = 30
	maxCityEdges   = 80
)

func buildGraph3D(ctx context.Context, corpus graphPreviewCorpus, repos map[string]struct{}, kinds map[string]bool) graph3DSnapshot {
	result := graph3DSnapshot{Nodes: []graphPreviewNode{}, TotalNodes: len(corpus.nodes), TotalEdges: len(corpus.edges)}
	if corpus.totalsKnown {
		result.TotalNodes, result.TotalEdges = corpus.totalNodes, corpus.totalEdges
	}
	buckets := make(map[string][]int)
	for i, n := range corpus.nodes {
		if i%1024 == 0 && ctx.Err() != nil {
			return result
		}
		// 3D groups represent indexed repositories, not global builtin and
		// dependency nodes. Their links still contribute to corpus degree.
		if n.Repo != "" && previewNodeVisible(n, repos, kinds) {
			buckets[n.Repo] = append(buckets[n.Repo], i)
		}
	}
	prefixes := make([]string, 0, len(buckets))
	for prefix := range buckets {
		prefixes = append(prefixes, prefix)
	}
	slices.Sort(prefixes)
	prefixes = prefixes[:min(len(prefixes), maxGalaxyRepos)]

	// The Strata and City selections are subsets of Galaxies. Rank each
	// repository once using full-corpus degree, as the browser did before.
	selected := make([]int, len(corpus.nodes)) // index + 1; zero means absent
	for _, prefix := range prefixes {
		if ctx.Err() != nil {
			return result
		}
		indices := buckets[prefix]
		slices.SortFunc(indices, func(a, b int) int {
			x, y := corpus.nodes[a], corpus.nodes[b]
			if order := cmp.Compare(y.Degree, x.Degree); order != 0 {
				return order
			}
			if order := cmp.Compare(x.Kind, y.Kind); order != 0 {
				return order
			}
			if order := cmp.Compare(x.Name, y.Name); order != 0 {
				return order
			}
			return cmp.Compare(x.ID, y.ID)
		})
		indices = indices[:min(len(indices), maxGalaxyNodes)]
		buckets[prefix] = indices
		for _, i := range indices {
			result.Nodes = append(result.Nodes, corpus.nodes[i])
			selected[i] = len(result.Nodes)
		}
	}

	result.Galaxies = layoutGraph3D(prefixes, buckets, selected, corpus.nodes, maxGalaxyNodes, galaxyPosition, .7, 8)
	result.Strata = layoutGraph3D(prefixes[:min(len(prefixes), maxStrataRepos)], buckets, selected, corpus.nodes, maxStrataNodes, strataPosition, .6, 6)
	result.City = layoutGraph3D(prefixes[:min(len(prefixes), maxCityRepos)], buckets, selected, corpus.nodes, maxCityNodes, cityPosition, .6, 8)
	result.Galaxies.Edges, result.Strata.Edges, result.City.Edges = graph3DEdges(ctx, corpus.edges, selected, result)
	return result
}

type scenePosition func(index, groups int, prefix string) (x, y, z float64, point func(int, float64) (float64, float64, float64))

func layoutGraph3D(prefixes []string, buckets map[string][]int, selected []int, nodes []graphPreviewNode, limit int, position scenePosition, hotFraction float64, hotMin int) graph3DScene {
	scene := graph3DScene{Groups: make([]graph3DGroup, 0, len(prefixes)), Edges: []constellationEdge{}}
	for i, prefix := range prefixes {
		indices := buckets[prefix]
		indices = indices[:min(len(indices), limit)]
		x, y, z, point := position(i, len(prefixes), prefix)
		group := graph3DGroup{Repo: prefix, Origin: [3]int{fixed3D(x), fixed3D(y), fixed3D(z)}, Points: make([]graph3DPoint, 0, len(indices))}
		maxDegree := max(1, nodes[indices[0]].Degree)
		for j, id := range indices {
			degree := nodes[id].Degree
			x, y, z := point(j, float64(degree)/float64(maxDegree))
			hot := 0
			if degree >= hotMin && float64(degree) >= float64(maxDegree)*hotFraction {
				hot = 1
			}
			group.Points = append(group.Points, graph3DPoint{selected[id] - 1, fixed3D(x), fixed3D(y), fixed3D(z), hot})
		}
		scene.Groups = append(scene.Groups, group)
	}
	return scene
}

func fixed3D(x float64) int { return int(math.Round(x * 1000)) }

// Match the existing browser's UTF-16 FNV-1a hash and seeded layout jitter.
func hashSceneRepo(repo string) uint32 {
	const prime = 16777619
	h := uint32(2166136261)
	for _, r := range repo {
		if r > 0xffff {
			a, b := utf16.EncodeRune(r)
			h = (h ^ uint32(a)) * prime
			r = b
		}
		h = (h ^ uint32(r)) * prime
	}
	return h
}

func sceneRandom(seed uint32) func() float64 {
	return func() float64 {
		seed = seed*1664525 + 1013904223
		return float64(seed&0xfffffff) / 0xfffffff
	}
}

func galaxyPosition(i, n int, repo string) (float64, float64, float64, func(int, float64) (float64, float64, float64)) {
	h := hashSceneRepo(repo)
	theta := float64(i) / float64(n) * 2 * math.Pi
	sin, cos := math.Sincos(theta)
	x, y, z := 6*cos, (float64(h%1000)/1000-.5)*2.5, 6*sin
	if n == 1 {
		x, y, z = 0, 0, 0
	}
	rng := sceneRandom(h + 59)
	return x, y, z, func(_ int, _ float64) (float64, float64, float64) {
		r := math.Cbrt(rng()) * 2.2
		theta, phi := 2*math.Pi*rng(), math.Acos(2*rng()-1)
		sp, cp := math.Sincos(phi)
		st, ct := math.Sincos(theta)
		return x + r*sp*ct, y + r*sp*st, z + r*cp
	}
}

func strataPosition(i, n int, repo string) (float64, float64, float64, func(int, float64) (float64, float64, float64)) {
	y := (float64(n-1)/2 - float64(i)) * 2.6
	rng := sceneRandom(hashSceneRepo(repo) + 31)
	return 0, y, 0, func(_ int, _ float64) (float64, float64, float64) {
		return (rng() - .5) * 11.2, y + .06, (rng() - .5) * 5.4
	}
}

func cityPosition(i, n int, _ string) (float64, float64, float64, func(int, float64) (float64, float64, float64)) {
	cols, rows := min(4, n), (n+3)/4
	x, z := (float64(i%cols)-float64(cols-1)/2)*6.2, (float64(i/cols)-float64(rows-1)/2)*6.2
	return x, 0, z, func(j int, degreeNorm float64) (float64, float64, float64) {
		return x - 2.5 + (float64(j%6)+.5)*(5.0/6), .35 + 2.65*degreeNorm, z - 2.5 + float64(j/6) + .5
	}
}

func graph3DEdges(ctx context.Context, edges []constellationEdge, selected []int, snapshot graph3DSnapshot) ([]constellationEdge, []constellationEdge, []constellationEdge) {
	const strata, city = 1, 2
	membership := make([]int, len(snapshot.Nodes))
	mark := func(scene graph3DScene, bit int) {
		for _, g := range scene.Groups {
			for _, p := range g.Points {
				membership[p[0]] |= bit
			}
		}
	}
	mark(snapshot.Strata, strata)
	mark(snapshot.City, city)
	galaxyEdges := make(constellationEdgeHeap, 0, maxGalaxyEdges)
	strataEdges := make(constellationEdgeHeap, 0, maxStrataEdges)
	cityEdges := make(constellationEdgeHeap, 0, maxCityEdges)
	for i, e := range edges {
		if i%1024 == 0 && ctx.Err() != nil {
			break
		}
		a, b := selected[e[0]]-1, selected[e[1]]-1
		if a < 0 || b < 0 || a == b {
			continue
		}
		u, v := snapshot.Nodes[a], snapshot.Nodes[b]
		row := rankedConstellationEdge{constellationEdge{a, b, e[2]}, u.Degree + v.Degree}
		keepPreviewEdge(&galaxyEdges, row)
		if e[2]&previewCross != 0 && u.Repo != v.Repo {
			if membership[a]&membership[b]&strata != 0 {
				keepPreviewEdge(&strataEdges, row)
			}
			if e[2]&previewCall != 0 && membership[a]&membership[b]&city != 0 {
				keepPreviewEdge(&cityEdges, row)
			}
		}
	}
	return sortedPreviewEdges(galaxyEdges), sortedPreviewEdges(strataEdges), sortedPreviewEdges(cityEdges)
}

func keepPreviewEdge(ranked *constellationEdgeHeap, row rankedConstellationEdge) {
	if len(*ranked) < cap(*ranked) {
		heap.Push(ranked, row)
	} else if compareConstellationEdge(row, (*ranked)[0]) > 0 {
		(*ranked)[0] = row
		heap.Fix(ranked, 0)
	}
}

func sortedPreviewEdges(ranked constellationEdgeHeap) []constellationEdge {
	slices.SortFunc(ranked, func(a, b rankedConstellationEdge) int { return compareConstellationEdge(b, a) })
	edges := make([]constellationEdge, 0, len(ranked))
	for _, row := range ranked {
		edges = append(edges, row.edge)
	}
	return edges
}
