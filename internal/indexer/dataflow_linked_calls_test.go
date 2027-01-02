//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const linkedCallsSink = `package sink

type Sink struct{ last int }

func (s *Sink) Put(value int) { s.last = value }

type Drain struct{ last int }

func (d *Drain) Put(amount int) { d.last = amount }
`

const linkedCallsUse = `package p

import (
	"encoding/json"
	"io"

	"example.com/p/go-paint"
	"example.com/p/radio"
	"example.com/p/sink"
)

type putter interface{ Put(int) }

type hook struct{ Put func(int) }

func Outside(w io.Writer, body any) error {
	return json.NewEncoder(w).Encode(body)
}

func Own(x any, count int) {
	x.(*sink.Sink).Put(count)
}

func Chain(x any, count int) {
	x.(interface{ Sink() *sink.Sink }).
		Sink().
		Put(count)
}

func Again(x any, count int) {
	x.(*sink.Sink).Put(1); x.(*sink.Sink).Put(count)
}

func Named(count int) {
	paint.Draw(count)
}

func Both(x any, first, second int) {
	x.(*sink.Sink).Put(first); x.(*sink.Drain).Put(second)
}

func Interface(x any, first, second int) {
	x.(putter).Put(first); x.(*sink.Drain).Put(second)
}

func Separate(x, y any, first, second int) {
	x.(putter).Put(first); y.(*sink.Drain).Put(second)
}

func Constant(x putter, y any, first int) {
	x.Put(first); y.(*sink.Drain).Put(1)
}

func Same(x, y any, first, second int) {
	x.(*sink.Sink).Put(first); y.(*sink.Sink).Put(second)
}

func Packages(x *sink.Sink, y *radio.Sink, first, second int) {
	x.Put(first); y.Put(second)
}

func Parameters(x, y *sink.Sink, first, second int) {
	x.Put(first); y.Put(second)
}

func Receiver(x *sink.Sink, count int) {
	x.Put(count)
}

func Field(h hook, first int) {
	h.Put(first)
}

func Expression(s *sink.Sink, count int) {
	(*sink.Sink).Put(s, count)
}
`

func linkedCallsTree() map[string]string {
	return map[string]string{
		"go.mod":            "module example.com/p\n\ngo 1.22\n",
		"go-paint/paint.go": "package paint\n\nfunc Draw(size int) {}\n",
		"radio/radio.go":    "package radio\n\ntype Sink struct{ last int }\n\nfunc (s *Sink) Put(volume int) { s.last = volume }\n",
		"sink/sink.go":      linkedCallsSink,
		"use.go":            linkedCallsUse,
	}
}

// argumentTargets maps each parameter of use.go that is passed on to where it
// goes, without the repository prefix.
func argumentTargets(g graph.Reader) map[string]string {
	trim := func(id string) string {
		return strings.TrimPrefix(strings.TrimPrefix(id, builderRepoPrefix+"/"), "use.go::")
	}
	out := make(map[string]string)
	for _, edge := range g.AllEdges() {
		if edge.Kind == graph.EdgeArgOf && edge.FilePath == builderRepoPrefix+"/use.go" && strings.Contains(edge.From, "#param:") {
			out[trim(edge.From)] = trim(edge.To)
		}
	}
	return out
}

// TestArgumentFollowsLinkedCall covers calls that only the Go type check can
// link. It runs after the resolver, which left their arguments open.
func TestArgumentFollowsLinkedCall(t *testing.T) {
	const put = "sink/sink.go::Sink.Put#param:value"
	want := map[string]string{
		"Outside#param:body":      "ext::go:encoding/json::Encoder.Encode",
		"Own#param:count":         put,
		"Chain#param:count":       put,
		"Again#param:count":       put,
		"Named#param:count":       "go-paint/paint.go::Draw#param:size",
		"Both#param:first":        "unresolved::*.Put",
		"Both#param:second":       "unresolved::*.Put",
		"Interface#param:first":   "unresolved::*.Put",
		"Interface#param:second":  "unresolved::*.Put",
		"Separate#param:first":    "unresolved::*.Put",
		"Separate#param:second":   "unresolved::*.Put",
		"Constant#param:first":    "unresolved::*.Put",
		"Same#param:first":        put,
		"Same#param:second":       put,
		"Packages#param:first":    "unresolved::*.Put",
		"Packages#param:second":   "unresolved::*.Put",
		"Parameters#param:first":  put,
		"Parameters#param:second": put,
		"Receiver#param:count":    put,
		"Field#param:first":       "unresolved::*.Put",
		"Expression#param:s":      "unresolved::*.Put",
		"Expression#param:count":  "unresolved::*.Put",
	}
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	for name, open := range map[string]func(*testing.T) graph.Store{
		"sqlite": func(t *testing.T) graph.Store { return builderOpenStore(t, "linked-calls") },
		"memory": func(*testing.T) graph.Store { return graph.New() },
	} {
		t.Run(name, func(t *testing.T) {
			repo := builderTempDir(t, "linked-calls")
			builderGit(t, repo, "init", "--initial-branch=main")
			builderWriteTree(t, repo, linkedCallsTree())
			store := open(t)
			idx := newGoDeletionTestIndexer(t, store)
			_, err := idx.Index(repo)
			require.NoError(t, err)
			require.Equal(t, want, argumentTargets(store))

			follows := func(saved string, also ...string) {
				t.Helper()
				got := argumentTargets(store)
				for _, from := range append(also, "Outside#param:body", "Own#param:count", "Chain#param:count", "Again#param:count", "Named#param:count",
					"Both#param:first", "Both#param:second", "Interface#param:first", "Interface#param:second",
					"Separate#param:first", "Separate#param:second", "Constant#param:first",
					"Packages#param:first", "Packages#param:second", "Field#param:first") {
					require.Equal(t, want[from], got[from], "%s after a save of %s", from, saved)
				}
			}
			save := func(file, text string) {
				t.Helper()
				require.NoError(t, os.WriteFile(filepath.Join(repo, file), []byte(text), 0o644))
				_, err := idx.IncrementalReindexPaths(repo, []string{file})
				require.NoError(t, err)
			}
			// The links wait while the file of the methods is replaced.
			save("sink/sink.go", linkedCallsSink+"\nfunc added() {}\n")
			follows("sink.go", "Same#param:first", "Same#param:second",
				"Parameters#param:first", "Parameters#param:second", "Receiver#param:count")

			// A save keeps the compiler's links, so it has to end up at the same place.
			save("use.go", strings.Replace(linkedCallsUse, "type putter", "// A line more.\ntype putter", 1))
			follows("use.go")

			save("sink/sink.go", linkedCallsSink)
			follows("sink.go again")
		})
	}
}

// TestSavedArgumentIsNoCaller passes the result of a method on to a method of
// another type. The type of the first one says nothing about the call.
func TestSavedArgumentIsNoCaller(t *testing.T) {
	const use = `package p

import (
	"bytes"
	"io"
)

func Fill(buf *bytes.Buffer, text []byte) { buf.Write(text) }

func Copy(w io.Writer, buf *bytes.Buffer) { w.Write(buf.Bytes()) }
`
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "argument-no-caller")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, map[string]string{"go.mod": "module example.com/p\n\ngo 1.22\n", "use.go": use})
	store := builderOpenStore(t, "argument-no-caller")
	idx := newGoDeletionTestIndexer(t, store)
	check := func() {
		t.Helper()
		found := 0
		for _, edge := range store.AllEdges() {
			if edge.Kind == graph.EdgeArgOf && strings.HasSuffix(edge.From, "Bytes") {
				found++
				require.Equal(t, "ext::go:io::Writer.Write", edge.To)
			}
		}
		require.Equal(t, 1, found)
	}
	_, err := idx.Index(repo)
	require.NoError(t, err)
	check()

	require.NoError(t, os.WriteFile(filepath.Join(repo, "use.go"), []byte(use+"\n// A line more.\n"), 0o644))
	_, err = idx.IncrementalReindexPaths(repo, []string{"use.go"})
	require.NoError(t, err)
	check()
}

// TestSavedArgumentFollowsNewReceiver changes only the receiver of a call. The
// argument was passed to a method of the same name before.
func TestSavedArgumentFollowsNewReceiver(t *testing.T) {
	const use = `package p

import (
	"bytes"
	"strings"
)

var _ strings.Builder

func Fill(text []byte) {
	var out bytes.Buffer
	out.Write(text)
}
`
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "argument-new-receiver")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, map[string]string{"go.mod": "module example.com/p\n\ngo 1.22\n", "use.go": use})
	store := builderOpenStore(t, "argument-new-receiver")
	idx := newGoDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)
	require.Equal(t, "ext::go:bytes::Buffer.Write", argumentTargets(store)["Fill#param:text"])

	edited := strings.Replace(strings.Replace(use, "out bytes.Buffer", "out strings.Builder", 1), "_ strings.Builder", "_ bytes.Buffer", 1)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "use.go"), []byte(edited), 0o644))
	_, err = idx.IncrementalReindexPaths(repo, []string{"use.go"})
	require.NoError(t, err)
	// The call is open until the next type check, and so is its argument.
	require.Equal(t, "unresolved::*.Write", argumentTargets(store)["Fill#param:text"])
}

// TestCheckoutArgumentFollowsLinkedCall adds a call to a method of an unchanged
// file in a worktree: the parameter it goes to is in the layer below.
func TestCheckoutArgumentFollowsLinkedCall(t *testing.T) {
	f, c, _ := semanticGoChainFixture(t, linkedCallsTree(), true)
	coordinatorReconcile(t, c)
	added := linkedCallsUse + "\nfunc Added(x any, count int) {\n\tx.(*sink.Sink).Put(count)\n}\n"
	require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "use.go"), []byte(added), 0o644))
	out := coordinatorReconcile(t, c)
	require.True(t, goTypesRan(out.DirtyWork))

	view := chainMaterialize(t, f)
	defer view.Close()
	targets := argumentTargets(view.Reader)
	require.Equal(t, "sink/sink.go::Sink.Put#param:value", targets["Added#param:count"])
	require.Equal(t, "sink/sink.go::Sink.Put#param:value", targets["Own#param:count"])
}
