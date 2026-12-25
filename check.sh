#!/bin/bash
# What does a save of a large Python file cost with the change for #3015 and without it, and are the calls of the file right afterwards?
# Part 1: Django 5.2, tests/queries/tests.py (4,600 lines). Part 2: SQLAlchemy 2.0.40, test/orm/test_query.py.
# Part 3: a branch switch in Django, 5.1 to 5.2 and back. Part 4: the same in Caddy, v2.9.1 to v2.10.2 (Go). Measured until every link is looked up.
# One index and one program for both versions: a switch turns the change off, and the two take turns save by save, so machine and store are the same.
# Kinds of save: a comment (nothing is declared), a class with a method of a new name, a class with a method whose name the file calls very often. Both ways of saving, one file and a batch.
# After every save the file is removed and written again, not measured, so that every save starts from the same links.
# Rule, fixed before the data: the median is at most 1.05 times the one without the change, for every kind; no call that is right without the change is wrong with it.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
base=b4f7f96e3444a23d35b4d7255b944dfc4207737b
[ "$(git rev-parse HEAD~3)" = $base ] || { echo "RESULT BAD not two commits on the release branch"; exit 1; }
git log -2 --format='measured commit %H %s' HEAD^
python3 - internal/indexer/incremental_resolve.go <<'END' || { echo "RESULT BAD the switch can't be put in"; exit 1; }
import sys
s = open(sys.argv[1]).read()
old = '\tif len(added) == 0 {\n\t\treturn pending\n'
assert s.count(old) == 1
s = s.replace(old, '\tif len(added) == 0 || withoutChange {\n\t\treturn pending\n') + '\n// withoutChange turns the change off, for this measurement only.\nvar withoutChange bool\n'
open(sys.argv[1], 'w').write(s)
END
cat > internal/indexer/added_name_cost_test.go <<'GOFILE'
package indexer

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

type largeFile struct {
	t          *testing.T
	mi         *MultiIndexer
	root, name string
	text       string
}

func openLargeFile(t *testing.T, root, name, text string) *largeFile {
	t.Helper()
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
	registry := parser.NewRegistry()
	registry.Register(languages.NewPythonExtractor())
	mi := NewMultiIndexer(openTestSqlite(t), registry, search.NewNull(), cm, zap.NewNop())
	writeFile(t, filepath.Join(root, name), text)
	_, err := mi.IndexAll()
	require.NoError(t, err)
	mi.ResetBatch()
	return &largeFile{t, mi, root, name, text}
}

func (f *largeFile) save(text string, batch bool) time.Duration {
	path := filepath.Join(f.root, f.name)
	if text == "" {
		require.NoError(f.t, os.Remove(path))
	} else {
		writeFile(f.t, path, text)
	}
	from := time.Now()
	if batch {
		_, err := f.mi.IncrementalReindexRepo("repo", []string{path})
		require.NoError(f.t, err)
	} else {
		require.NoError(f.t, f.mi.GetIndexer("repo").IndexFile(path))
	}
	return time.Since(from)
}

// again brings back the links of the file as it was at first.
func (f *largeFile) again() {
	f.save("", true)
	f.save(f.text, true)
}

// calls are the calls of the file: how often each one leads to each target.
func (f *largeFile) calls() map[string]int {
	var ids []string
	for _, n := range f.mi.graph.GetFileNodes("repo/" + f.name) {
		ids = append(ids, n.ID)
	}
	out := map[string]int{}
	for _, edges := range f.mi.graph.GetOutEdgesByNodeIDs(ids) {
		for _, e := range edges {
			if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
				out[fmt.Sprintf("%s:%d -> %s", e.From, e.Line, e.To)]++
			}
		}
	}
	return out
}

func only(a, b map[string]int) (out []string) {
	for call := range a {
		if b[call] == 0 {
			out = append(out, call)
		}
	}
	slices.Sort(out)
	return out
}

func median(times []time.Duration) time.Duration {
	times = slices.Clone(times)
	slices.Sort(times)
	return (times[(len(times)-1)/2] + times[len(times)/2]) / 2
}

func class(name string) string {
	return "\n\nclass ExtraThing:\n    def " + name + "(self, key):\n        return key\n"
}

// tree reads the source files of a folder.
func tree(t *testing.T, root string) map[string]string {
	files := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || !strings.HasSuffix(path, ".py") && !strings.HasSuffix(path, ".go") && d.Name() != "go.mod" {
			return err
		}
		content, err := os.ReadFile(path)
		name, _ := filepath.Rel(root, path)
		files[name] = string(content)
		return err
	}))
	return files
}

// linked counts the calls of the whole project that lead somewhere, and the open ones.
func linked(mi *MultiIndexer) (there, open int) {
	for e := range mi.graph.EdgesByKind(graph.EdgeCalls) {
		if graph.IsUnresolvedTarget(e.To) {
			open++
		} else {
			there++
		}
	}
	return there, open
}

func TestSwitchCost(t *testing.T) {
	old, now := tree(t, os.Getenv("TREE")+"/old"), tree(t, os.Getenv("TREE")+"/new")
	root := t.TempDir()
	write := func(files map[string]string, name string) {
		path := filepath.Join(root, name)
		content, there := files[name]
		if !there {
			require.NoError(t, os.Remove(path))
			return
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, content)
	}
	for name := range old {
		write(old, name)
	}
	var changed []string
	for name, content := range now {
		if before, there := old[name]; !there || before != content {
			changed = append(changed, name)
		}
	}
	for name := range old {
		if _, there := now[name]; !there {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
	registry := parser.NewRegistry()
	registry.Register(languages.NewPythonExtractor())
	registry.Register(languages.NewGoExtractor())
	mi := NewMultiIndexer(openTestSqlite(t), registry, search.NewNull(), cm, zap.NewNop())
	started := time.Now()
	_, err := mi.IndexAll()
	require.NoError(t, err)
	mi.ResetBatch()
	fmt.Printf("PROJECT %d files, %d change; indexed in %v, %d nodes, %d links\n", len(old), len(changed), time.Since(started).Round(time.Second), mi.graph.NodeCount(), mi.graph.EdgeCount())
	switchTo := func(files map[string]string) time.Duration {
		paths := make([]string, 0, len(changed))
		for _, name := range changed {
			write(files, name)
			paths = append(paths, filepath.Join(root, name))
		}
		runtime.GC()
		from := time.Now()
		_, err := mi.IncrementalReindexRepo("repo", paths)
		require.NoError(t, err)
		return time.Since(from)
	}
	took := map[string]map[bool][]time.Duration{"there": {}, "back": {}}
	for i := range 7 { // the first round is not counted
		order := []bool{true, false}
		if i%2 == 1 {
			slices.Reverse(order)
		}
		for _, without := range order {
			withoutChange = without
			there := switchTo(now)
			calls, open := linked(mi)
			back := switchTo(old)
			callsBack, openBack := linked(mi)
			fmt.Printf("SWITCH round %d, without the change %t: there %v, %d calls linked, %d open; back %v, %d linked, %d open\n", i, without, there.Round(time.Millisecond), calls, open, back.Round(time.Millisecond), callsBack, openBack)
			if i > 0 {
				took["there"][without] = append(took["there"][without], there)
				took["back"][without] = append(took["back"][without], back)
			}
		}
	}
	for _, way := range []string{"there", "back"} {
		with, without := median(took[way][false]), median(took[way][true])
		verdict := "ok  "
		if float64(with) > 1.05*float64(without) {
			verdict = "BAD "
		}
		fmt.Printf("RESULT %s branch switch %s: %.3f times; median without %v, with %v; without %v to %v, with %v to %v\n", verdict, way, float64(with)/float64(without), without.Round(time.Millisecond), with.Round(time.Millisecond),
			slices.Min(took[way][true]).Round(time.Millisecond), slices.Max(took[way][true]).Round(time.Millisecond), slices.Min(took[way][false]).Round(time.Millisecond), slices.Max(took[way][false]).Round(time.Millisecond))
	}
}

func TestAddedNameCost(t *testing.T) {
	root, name := os.Getenv("TREE"), os.Getenv("LARGE")
	files := 0
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".py") {
			files++
		}
		return err
	}))
	content, err := os.ReadFile(filepath.Join(root, name))
	require.NoError(t, err)
	text := string(content)
	started := time.Now()
	f := openLargeFile(t, root, name, text)
	base := f.calls()
	require.NotEmpty(t, base)
	fmt.Printf("PROJECT %s, %d Python files, indexed in %v, %d nodes, %d links; %s has %d lines and %d linked calls\n",
		root, files, time.Since(started).Round(time.Second), f.mi.graph.NodeCount(), f.mi.graph.EdgeCount(), name, strings.Count(text, "\n"), len(base))
	f.again()
	start := f.calls()
	fmt.Printf("START removed and written again: %d linked calls, only in the new index %d, only now %d\n", len(start), len(only(base, start)), len(only(start, base)))
	comment := strings.Replace(text, "\nclass ", "\n# a note\nclass ", 1)
	require.NotEqual(t, text, comment)
	names := strings.Fields(os.Getenv("NAMES"))
	for _, s := range []struct{ what, text string }{{"a comment", comment}, {"a class with the new method frobnicate", text + class("frobnicate")}, {"a class with the method " + names[0], text + class(names[0])}} {
		for _, batch := range []bool{true, false} {
			took := map[bool][]time.Duration{}
			for i := range 16 {
				order := []bool{true, false}
				if (i%2 == 0) == (os.Getenv("FIRST") == "with") {
					slices.Reverse(order)
				}
				for _, without := range order {
					withoutChange = without
					runtime.GC()
					d := f.save(s.text, batch)
					if i > 0 {
						took[without] = append(took[without], d)
					}
					f.again()
				}
			}
			withoutChange = false
			if now := f.calls(); !maps.Equal(now, start) {
				fmt.Printf("RESULT BAD the starting state moved: %d and %d calls differ\n", len(only(start, now)), len(only(now, start)))
			}
			with, without := median(took[false]), median(took[true])
			var pairs []float64
			for i := range took[true] {
				pairs = append(pairs, float64(took[false][i])/float64(took[true][i]))
			}
			slices.Sort(pairs)
			way, verdict := "one file", "ok  "
			if batch {
				way = "batch"
			}
			ratio := float64(with) / float64(without)
			if ratio > 1.05 {
				verdict = "BAD "
			}
			fmt.Printf("RESULT %s cost, %s, %s: %.3f times; median without %v, with %v; %d pairs, their median %.3f, from %.3f to %.3f; fastest without %v, with %v\n", verdict, s.what, way, ratio,
				without.Round(100*time.Microsecond), with.Round(100*time.Microsecond), len(pairs), pairs[len(pairs)/2], pairs[0], pairs[len(pairs)-1],
				slices.Min(took[true]).Round(100*time.Microsecond), slices.Min(took[false]).Round(100*time.Microsecond))
		}
	}
	if os.Getenv("FIRST") == "with" { // the calls are the same in every round
		return
	}
	for _, called := range names {
		fresh := openLargeFile(t, root, name, text+class(called)).calls()
		writeFile(t, filepath.Join(root, name), text)
		for _, batch := range []bool{true, false} {
			wrong := map[bool][2][]string{}
			for _, without := range []bool{true, false} {
				withoutChange = without
				f.save(text+class(called), batch)
				withoutChange = false
				f.save(text+class(called)+"# a note\n", batch)
				now := f.calls()
				wrong[without] = [2][]string{only(fresh, now), only(now, fresh)}
				f.again()
			}
			var worse []string
			for i := range 2 {
				for _, call := range wrong[false][i] {
					if !slices.Contains(wrong[true][i], call) {
						worse = append(worse, call)
					}
				}
			}
			verdict := "ok  "
			if len(worse) > 0 {
				verdict = "BAD "
			}
			example := func(calls []string) string { return strings.Join(calls[:min(3, len(calls))], " | ") }
			fmt.Printf("RESULT %s calls after adding a method %s, batch %v: a new index has %d; without the change %d of them are missing and %d others there, with it %d and %d; worse with it: %d %s\n   missing without: %s\n   missing with: %s\n   others with: %s\n",
				verdict, called, batch, len(fresh), len(wrong[true][0]), len(wrong[true][1]), len(wrong[false][0]), len(wrong[false][1]), len(worse), example(worse),
				example(wrong[true][0]), example(wrong[false][0]), example(wrong[false][1]))
		}
	}
}
GOFILE
unformatted=$(gofmt -l internal/indexer/added_name_cost_test.go internal/indexer/incremental_resolve.go); [ -z "$unformatted" ] || echo "not formatted: $unformatted"
export TREE LARGE NAMES FIRST=without
test='^TestAddedNameCost$'
case ${PART:-1} in
1) TREE=$HOME/trees/django LARGE=tests/queries/tests.py NAMES="filter count datetime"; git clone -q --depth 1 -b 5.2 https://github.com/django/django $TREE;;
2) TREE=$HOME/trees/sqlalchemy LARGE=test/orm/test_query.py NAMES="select filter count"; git clone -q --depth 1 -b rel_2_0_40 https://github.com/sqlalchemy/sqlalchemy $TREE;;
3) TREE=$HOME/trees LARGE=new/django/__init__.py test='^TestSwitchCost$'; for x in "old 5.1" "new 5.2"; do set -- $x; git clone -q --depth 1 -b $2 https://github.com/django/django $TREE/$1; done;;
4) TREE=$HOME/trees LARGE=new/caddy.go test='^TestSwitchCost$'; for x in "old v2.9.1" "new v2.10.2"; do set -- $x; git clone -q --depth 1 -b $2 https://github.com/caddyserver/caddy $TREE/$1; done;;
esac
[ -s "$TREE/$LARGE" ] || { echo "RESULT BAD no project"; exit 1; }
log=$(mktemp)
go test -count=1 -timeout 80m -run "$test" -v ./internal/indexer 2>&1 | tee "$log" | grep --line-buffered -E '^(PROJECT|START|SWITCH|RESULT|   (missing|others) )'
ended=${PIPESTATUS[0]}
[ "$ended" = 0 ] || { echo "RESULT BAD the measurement ended with an error"; grep -vE '"level":|^=== ' "$log" | tail -40 | cut -c1-400; exit 1; }
! grep -q '^RESULT BAD' "$log"
