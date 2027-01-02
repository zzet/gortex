package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// `t *time.Timer` is no Timer of the project, and `t *pb.Timer` is. A callback's
// own `t *testing.T` has no method of the project either, so no test link.
func TestGoStdlibParameterIsNotTheProjectsType(t *testing.T) {
	files := map[string]string{
		"go.mod": "module example.com/shop\n\ngo 1.24\n",
		"pb/timer.go": `package pb

type Timer struct{ C int }

func (x *Timer) Reset(d int) {}
`,
		"retry/std.go": `package retry

import "time"

func std(t *time.Timer, d time.Duration) any {
	t.Reset(d)
	return t.C
}
`,
		"retry/own.go": `package retry

import "example.com/shop/pb"

func own(t *pb.Timer, d int) any {
	t.Reset(d)
	return t.C
}
`,
		"pb/log.go": `package pb

type logger struct{}

func (l *logger) Fatalf(format string) {}
`,
		"retry/std_test.go": `package retry

import "testing"

func TestStd(t *testing.T) {
	t.Run("callback", func(t *testing.T) {
		t.Fatalf("a")
	})
	_ = func(b *testing.B) { b.Fatalf("b") }
}
`,
	}
	links := func(g graph.Store) []string {
		var out []string
		for _, e := range g.AllEdges() {
			if !strings.HasPrefix(e.FilePath, "retry/") || !slices.Contains([]graph.EdgeKind{
				graph.EdgeTypedAs, graph.EdgeCalls, graph.EdgeTests, graph.EdgeArgOf, graph.EdgeReads,
			}, e.Kind) {
				continue
			}
			from, _, _ := strings.Cut(e.From, "@")
			to, _, _ := strings.Cut(e.To, "@")
			out = append(out, string(e.Kind)+" "+from+" -> "+to)
		}
		slices.Sort(out)
		return out
	}
	want := []string{
		"arg_of retry/own.go::own#param:d -> pb/timer.go::Timer.Reset#param:d",
		"arg_of retry/std.go::std#param:d -> unresolved::*.Reset",
		"calls retry/own.go::own -> pb/timer.go::Timer.Reset",
		"calls retry/std.go::std -> unresolved::*.Reset",
		"calls retry/std_test.go::TestStd -> unresolved::*.Fatalf",
		"calls retry/std_test.go::TestStd -> unresolved::*.Fatalf",
		"calls retry/std_test.go::TestStd -> unresolved::*.Run",
		"reads retry/own.go::own -> pb/timer.go::Timer.C",
		"reads retry/std.go::std -> unresolved::*.C",
		"typed_as retry/own.go::own#param:d -> builtin::go::type::int",
		"typed_as retry/own.go::own#param:t -> pb/timer.go::Timer",
		"typed_as retry/std.go::std#param:d -> unresolved::Duration",
		"typed_as retry/std.go::std#param:t -> unresolved::Timer",
		"typed_as retry/std_test.go::TestStd#param:t -> unresolved::T",
	}

	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range files {
				path := filepath.Join(dir, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				writeFile(t, path, body)
			}
			idx := newTestIndexer(graph.New())
			if backend == "sqlite" {
				idx, _ = newSQLiteIndexer(t)
			}
			_, err := idx.Index(dir)
			require.NoError(t, err)
			require.Equal(t, want, links(idx.Graph()), "after the index")

			for _, name := range []string{"retry/std.go", "pb/timer.go"} {
				path := filepath.Join(dir, name)
				bumpMtime(t, path, files[name]+"\n// saved\n")
				_, err := idx.IncrementalReindexPaths(dir, []string{path})
				require.NoError(t, err)
				require.Equal(t, want, links(idx.Graph()), "after saving "+name)
			}
		})
	}
}
