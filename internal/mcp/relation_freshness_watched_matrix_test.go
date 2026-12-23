//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// TestWatchedRelationFreshnessMatrix holds a real watcher publication for one
// changed file and reads the callers of a fixed target through a registered
// machine output while the relations are stale. A held reply must return one
// of the two real edge sets with pending relations disclosed in band and no
// fresh claim. After publication every reply must hold the exact edge set,
// and once no generation is pending for the file it carries no relation state.
func TestWatchedRelationFreshnessMatrix(t *testing.T) {
	const (
		target    = "main.go::Target"
		control   = "main.go::Control"
		mainFile  = "package main\nfunc Target() {}\nfunc Control() { Target() }\n"
		withCall  = "func Changed() int { Target(); return 1 }"
		withoutIt = "func Changed() int { return 2 }"
	)
	crossFile := map[string]string{
		"main.go":   "package main\nfunc Target() {}\nfunc Other() {}\nfunc Control() { Target() }\n",
		"caller.go": "package main\nfunc Changed() { Other() }\n",
	}
	cases := []struct {
		name   string
		toon   bool // facade relations in TOON; otherwise get_callers in JSON
		files  map[string]string
		file   string // the changed file
		hold   watchedMatrixHold
		old    string // empty: the file is deleted out of band
		new    string
		caller string
		// caller -> target edges before the change and after publication
		before, published int
	}{
		{
			name: "intra_file_call/json", files: map[string]string{"main.go": mainFile + withoutIt + "\n"},
			file: "main.go", hold: holdBeforeEviction, old: withoutIt, new: withCall,
			caller: "main.go::Changed", before: 0, published: 1,
		},
		{
			name: "intra_file_call/facade_toon", toon: true, files: map[string]string{"main.go": mainFile + withoutIt + "\n"},
			file: "main.go", hold: holdBeforeEviction, old: withoutIt, new: withCall,
			caller: "main.go::Changed", before: 0, published: 1,
		},
		{
			name: "caller_body_change/json", files: map[string]string{"main.go": mainFile + withCall + "\n"},
			file: "main.go", hold: holdBeforeEviction, old: withCall, new: withoutIt,
			caller: "main.go::Changed", before: 1, published: 0,
		},
		{
			name: "caller_body_change/facade_toon", toon: true, files: map[string]string{"main.go": mainFile + withCall + "\n"},
			file: "main.go", hold: holdBeforeEviction, old: withCall, new: withoutIt,
			caller: "main.go::Changed", before: 1, published: 0,
		},
		{
			name: "cross_file_call/json", files: crossFile,
			file: "caller.go", hold: holdAfterApply, old: "func Changed() { Other() }", new: "func Changed() { Target() }",
			caller: "caller.go::Changed", before: 0, published: 1,
		},
		{
			name: "cross_file_call/facade_toon", toon: true, files: crossFile,
			file: "caller.go", hold: holdAfterApply, old: "func Changed() { Other() }", new: "func Changed() { Target() }",
			caller: "caller.go::Changed", before: 0, published: 1,
		},
		{
			name: "out_of_band_delete/facade_toon", toon: true, files: map[string]string{
				"main.go": mainFile,
				"gone.go": "package main\nfunc Gone() { Target() }\n",
			},
			file: "gone.go", hold: holdBeforeEviction,
			caller: "gone.go::Gone", before: 1, published: 0,
		},
	}
	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			f := newWatchedMatrixFixture(t, row.files, row.file, row.hold, row.toon)
			stored := func() int {
				n := 0
				for _, edge := range f.store.GetInEdges(target) {
					if edge.From == row.caller && edge.Kind == graph.EdgeCalls {
						n++
					}
				}
				return n
			}
			probe := func(id int, phase string) string {
				t.Helper()
				tool, args := "get_callers", map[string]any{"id": target, "format": "json", "max_bytes": 0}
				if row.toon {
					tool, args = "relations", map[string]any{
						"operation": "callers",
						"target":    map[string]any{"symbol": target},
						"output":    map[string]any{"format": "toon", "max_bytes": 0},
					}
				}
				payload, state, fields := f.call(t, id, tool, args, row.toon, phase == "held")
				changed, controls := 0, 0
				edges, _ := payload["edges"].([]any)
				for _, value := range edges {
					edge, ok := value.(map[string]any)
					require.True(t, ok)
					if edge["to"] != target || edge["kind"] != "calls" {
						continue
					}
					switch edge["from"] {
					case row.caller:
						changed++
					case control:
						controls++
					}
				}
				require.Equal(t, 1, controls, "%s: the control caller must stay in the relation set", phase)
				switch phase {
				case "held":
					require.Contains(t, []int{row.before, row.published}, changed, "held reply invented an edge set")
					f.requirePending(t, row.toon, state, fields)
				case "before":
					require.Equal(t, row.before, changed)
					require.Empty(t, state)
				case "recovered":
					require.Equal(t, row.published, changed, "a reply after publication returned a stale edge set")
					if state != "" {
						f.requirePending(t, row.toon, state, fields)
					}
				}
				return state
			}

			require.Equal(t, row.before, stored())
			probe(2, "before")
			var ticket *indexer.MutationTicket
			var receipt *mutationReceipt
			if row.old == "" {
				f.store.armed.Store(true)
				require.NoError(t, os.Remove(f.path))
			} else {
				args := map[string]any{
					"path": row.file, "old_string": row.old, "new_string": row.new,
					"expected_occurrences": 1, "format": "json", "max_bytes": 0,
				}
				if row.toon {
					args = map[string]any{
						"operation": "file", "target": map[string]any{"file": row.file},
						"match": row.old, "replacement": row.new,
						"guard":  map[string]any{"expected_occurrences": 1},
						"output": map[string]any{"format": "json", "max_bytes": 0},
					}
				}
				ticket, receipt = f.edit(t, 3, args)
			}
			f.awaitHold(t)
			if row.old == "" {
				_, err := os.Stat(f.path)
				require.ErrorIs(t, err, os.ErrNotExist)
			} else {
				bytes, err := os.ReadFile(f.path)
				require.NoError(t, err)
				require.Equal(t, strings.Replace(row.files[row.file], row.old, row.new, 1), string(bytes))
				require.True(t, ticket.TierState().RelationsAt.IsZero())
			}
			held := f.watcher.TierState(f.path)
			require.NotZero(t, held.Generation)
			require.True(t, held.RelationsAt.IsZero())
			require.Equal(t, row.before, stored())
			probe(4, "held")
			require.Equal(t, row.before, stored(), "publication must stay held through the reply")

			f.release(t, receipt)
			if ticket != nil {
				require.False(t, ticket.TierState().RelationsAt.IsZero())
			} else {
				require.Nil(t, f.store.GetNode(row.caller))
			}
			require.Equal(t, row.published, stored())
			f.recovered(t, func(id int) string { return probe(id, "recovered") })
		})
	}
}

// TestWatchedSignatureChangeFreshness changes a function's signature so the
// following function moves down two lines, and reads the call chain through
// the facade in JSON and TOON while the watcher publication is held before
// eviction. A held reply must disclose pending relations; one serving the old
// line layout without that disclosure would be silent stale. After
// publication both formats carry the new layout and, once no generation is
// pending, no relation state.
func TestWatchedSignatureChangeFreshness(t *testing.T) {
	const (
		target      = "main.go::Target"
		following   = "main.go::Following"
		example     = "main.go::Example"
		head        = "package main\n\nfunc Example() int { return 1 }\n\n"
		old         = "func Target() int { return Example() }"
		replacement = "func Target(optional ...int) int {\n return Example()\n}"
		tail        = "\n\nfunc Following() int { return Target() }\n"
	)
	f := newWatchedMatrixFixture(t, map[string]string{"main.go": head + old + tail}, "main.go", holdBeforeEviction, true)
	storedGap := func() int {
		t.Helper()
		first, second := f.store.GetNode(target), f.store.GetNode(following)
		require.NotNil(t, first)
		require.NotNil(t, second)
		return second.StartLine - first.StartLine
	}
	probe := func(id int, phase, format string) string {
		t.Helper()
		payload, state, fields := f.call(t, id, "trace", map[string]any{
			"operation": "call_chain", "target": map[string]any{"symbol": following},
			"options": map[string]any{"depth": 2, "limit": 1000},
			"output":  map[string]any{"format": format, "max_bytes": 0},
		}, format == "toon", phase == "held")
		nodes, ok := payload["nodes"].([]any)
		require.True(t, ok)
		lines := make(map[string]int, 2)
		for _, value := range nodes {
			node, ok := value.(map[string]any)
			require.True(t, ok)
			id, _ := node["id"].(string)
			if id != target && id != following {
				continue
			}
			line, ok := node["start_line"].(float64)
			require.True(t, ok)
			require.NotContains(t, lines, id)
			lines[id] = int(line)
		}
		require.Len(t, lines, 2)
		gap := lines[following] - lines[target]
		edges, ok := payload["edges"].([]any)
		require.True(t, ok)
		for from, to := range map[string]string{following: target, target: example} {
			count := 0
			for _, value := range edges {
				edge, ok := value.(map[string]any)
				require.True(t, ok)
				if edge["kind"] == "calls" && edge["from"] == from && edge["to"] == to {
					count++
				}
			}
			require.Equal(t, 1, count, "%s -> %s", from, to)
		}
		switch phase {
		case "before":
			require.Equal(t, 2, gap)
			require.Empty(t, state)
		case "held":
			require.Contains(t, []int{2, 4}, gap, "held reply invented a line layout")
			f.requirePending(t, format == "toon", state, fields)
		case "recovered":
			require.Equal(t, 4, gap, "a reply after publication returned the old line layout")
			if state != "" {
				f.requirePending(t, format == "toon", state, fields)
			}
		}
		return state
	}

	require.Equal(t, 2, storedGap())
	probe(2, "before", "json")
	probe(3, "before", "toon")
	ticket, receipt := f.edit(t, 4, map[string]any{
		"operation":   "symbol",
		"target":      map[string]any{"symbol": target},
		"match":       old,
		"replacement": replacement,
		"guard":       map[string]any{"expected_occurrences": 1},
		"output":      map[string]any{"format": "json", "max_bytes": 0},
	})
	f.awaitHold(t)
	bytes, err := os.ReadFile(f.path)
	require.NoError(t, err)
	require.Equal(t, head+replacement+tail, string(bytes))
	require.True(t, ticket.TierState().RelationsAt.IsZero())
	require.Equal(t, 2, storedGap())
	probe(5, "held", "json")
	probe(6, "held", "toon")
	require.Equal(t, 2, storedGap(), "publication must stay held through the replies")
	require.True(t, ticket.TierState().RelationsAt.IsZero())

	f.release(t, receipt)
	require.False(t, ticket.TierState().RelationsAt.IsZero())
	require.Equal(t, 4, storedGap())
	for _, format := range []string{"json", "toon"} {
		f.recovered(t, func(id int) string { return probe(id, "recovered", format) })
	}
}
