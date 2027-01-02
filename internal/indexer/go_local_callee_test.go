//go:build !gortex_indexer_sharded || gortex_indexer_shard2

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

// A call through a parameter or a local variable doesn't reach the package
// function of the same name, and neither does the data that flows through it:
// that goes to the parameter. Where the local name is out of scope, both reach it.
func TestGoCallThroughLocalNameIsNoCallToThePackageFunction(t *testing.T) {
	const (
		callee = "package p\n\nfunc inScope(id string) bool { return id != \"\" }\n"
		caller = `package p

func param(inScope func(string) bool, id string) bool {
	ok := inScope(id)
	return ok
}

type T struct{}

func (t T) method(inScope func(string) bool, id string) bool {
	return inScope(id)
}

func variable(id string) {
	inScope := func(string) bool { return true }
	inScope(id)
	go inScope(id)
}

func closure(id string) {
	inScope := func(string) bool { return true }
	func() { inScope(id) }()
}

func closureParam(id string) {
	func(inScope func(string) bool) { inScope(id) }(nil)
}

func ranged(id string, all []func(string) bool) {
	for _, inScope := range all {
		inScope(id)
	}
}

func conversion(id string) {
	type inScope string
	_ = inScope(id)
}

func direct(id string) bool {
	return inScope(id)
}

func initializer(id string) {
	inScope := inScope(id)
	_ = inScope
}

func before(id string) {
	inScope(id)
	inScope := func(string) bool { return true }
	_ = inScope
}

func after(id string) {
	if inScope := len(id); inScope > 0 {
		_ = inScope
	}
	inScope(id)
}

func inOtherClosure(id string) {
	func(inScope func(string) bool) {}(nil)
	func() { inScope(id) }()
}

func spawned(id string) {
	go inScope(id)
}
`
	)
	links := func(g graph.Store) []string {
		var out []string
		for _, e := range g.AllEdges() {
			switch e.Kind {
			case graph.EdgeCalls, graph.EdgeSpawns, graph.EdgeArgOf, graph.EdgeValueFlow:
			default:
				continue
			}
			from, to := strings.TrimPrefix(e.From, "use.go::"), strings.TrimPrefix(e.To, "def.go::")
			if e.FilePath == "use.go" && (strings.HasPrefix(to, "inScope") || strings.HasSuffix(to, "#param:inScope") || strings.HasPrefix(e.From, "def.go::")) {
				from, _, _ = strings.Cut(from, "@")
				out = append(out, string(e.Kind)+" "+from+" -> "+to)
			}
		}
		slices.Sort(out)
		return out
	}
	want := []string{
		"arg_of T.method#param:id -> use.go::T.method#param:inScope",
		"arg_of after#param:id -> inScope#param:id",
		"arg_of before#param:id -> inScope#param:id",
		"arg_of direct#param:id -> inScope#param:id",
		"arg_of initializer#param:id -> inScope#param:id",
		"arg_of param#param:id -> use.go::param#param:inScope",
		"arg_of spawned#param:id -> inScope#param:id",
		"calls after -> inScope",
		"calls before -> inScope",
		"calls direct -> inScope",
		"calls inOtherClosure -> inScope",
		"calls initializer -> inScope",
		"calls spawned -> inScope",
		"spawns spawned -> inScope",
		"value_flow def.go::inScope -> use.go::direct",
	}

	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			def, use := filepath.Join(dir, "def.go"), filepath.Join(dir, "use.go")
			writeFile(t, def, callee)
			writeFile(t, use, caller)

			idx := newTestIndexer(graph.New())
			if backend == "sqlite" {
				idx, _ = newSQLiteIndexer(t)
			}
			_, err := idx.Index(dir)
			require.NoError(t, err)
			require.Equal(t, want, links(idx.Graph()), "after the index")

			for _, path := range []string{use, def} {
				body := caller
				if path == def {
					body = callee
				}
				bumpMtime(t, path, body+"\n// saved\n")
				_, err := idx.IncrementalReindexPaths(dir, []string{path})
				require.NoError(t, err)
				require.Equal(t, want, links(idx.Graph()), "after saving "+filepath.Base(path))
			}
		})
	}
}

// A parameter called for an argument of a method stays local, and the argument
// goes to the method of the receiver. A timer of the time package is no Timer of
// another package here.
func TestGoLocalCallbackAsArgumentFollowsTheReceiver(t *testing.T) {
	files := map[string]string{
		"go.mod": "module example.com/shop\n\ngo 1.24\n",
		"pb/timer.go": `package pb

type Timer struct{}

func (x *Timer) Reset() {}
`,
		"clock/alarm.go": `package clock

type Alarm struct{}

func NewAlarm(d int) *Alarm { return nil }

func (a *Alarm) Reset(d int) {}
`,
		"retry/std.go": `package retry

import "time"

func backoff(n int) time.Duration { return 0 }

func std(backoff func(int) time.Duration) {
	timer := time.NewTimer(0)
	timer.Reset(backoff(1))
}
`,
		"retry/own.go": `package retry

import "example.com/shop/clock"

func own(backoff func(int) int) {
	alarm := clock.NewAlarm(0)
	alarm.Reset(backoff(1))
}
`,
	}
	links := func(g graph.Store) []string {
		var out []string
		for _, e := range g.AllEdges() {
			if !strings.HasPrefix(e.FilePath, "retry/") || e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeArgOf ||
				!strings.Contains(e.To, "Reset") && !strings.Contains(e.To, "backoff") {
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
		"arg_of retry/own.go::own#param:backoff -> clock/alarm.go::Alarm.Reset#param:d",
		"arg_of retry/std.go::std#param:backoff -> unresolved::*.Reset",
		"calls retry/own.go::own -> clock/alarm.go::Alarm.Reset",
		"calls retry/own.go::own -> unresolved::backoff",
		"calls retry/std.go::std -> unresolved::*.Reset",
		"calls retry/std.go::std -> unresolved::backoff",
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
