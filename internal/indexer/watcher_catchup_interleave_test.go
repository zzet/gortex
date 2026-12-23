//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// interleaveRig drives one repository's point edits hold by hold, beside a
// second repository of the same store, without a running watcher.
type interleaveRig struct {
	t     *testing.T
	rootA string
	rootB string
	store *store_sqlite.Store
	mi    *MultiIndexer
	idx   *Indexer
	w     *Watcher
	split bool
	tick  int
	parks int
}

func newInterleaveRig(t *testing.T, split bool, a, b map[string]string) *interleaveRig {
	r := &interleaveRig{t: t, rootA: t.TempDir(), rootB: t.TempDir(), store: openTestSqlite(t), split: split}
	put := func(root string, files map[string]string) {
		for n, c := range files {
			p := filepath.Join(root, n)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0700))
			require.NoError(t, os.WriteFile(p, []byte(c), 0600))
		}
	}
	put(r.rootA, a)
	put(r.rootB, b)
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Path: r.rootA, Name: "repo"}, {Path: r.rootB, Name: "other"}})
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewTypeScriptExtractor())
	r.mi = NewMultiIndexer(graph.Store(r.store), reg, search.NewNull(), cm, zap.NewNop())
	_, err := r.mi.IndexAll()
	require.NoError(t, err)
	r.mi.ResetBatch()
	mw, err := NewMultiWatcher(r.mi, map[string]config.WatchConfig{"repo": {Enabled: true, DebounceMs: 5}}, zap.NewNop())
	require.NoError(t, err)
	r.w, r.idx = mw.watchers["repo"], r.mi.GetIndexer("repo")
	return r
}

func (r *interleaveRig) write(p, c string) {
	r.tick++
	require.NoError(r.t, os.WriteFile(p, []byte(c), 0600))
	ts := time.Now().Add(time.Duration(r.tick) * time.Second)
	require.NoError(r.t, os.Chtimes(p, ts, ts))
}

func (r *interleaveRig) hold(p string) *catchupHold {
	if !r.split {
		return nil
	}
	return &catchupHold{began: time.Now(), budget: time.Nanosecond, forceAfter: time.Hour,
		newer: func(string, uint64) bool { return false }, landing: &catchupLanding{watcher: r.w, path: p}}
}

func (r *interleaveRig) edit(name, content string) {
	p := filepath.Join(r.rootA, name)
	r.write(p, content)
	for {
		mode := r.w.pointRelationsMode(p, 0, nil)
		mode.hold = r.hold(p)
		res, err := r.mi.incrementalReindexRepoRawMode("repo", []string{p}, mode)
		if errors.Is(err, errCatchupYielded) {
			continue
		}
		require.NoError(r.t, err)
		if res.catchupParked {
			r.parks++
		}
		return
	}
}

func (r *interleaveRig) batch(names ...string) {
	var ps []string
	for _, n := range names {
		ps = append(ps, filepath.Join(r.rootA, n))
	}
	_, err := r.mi.IncrementalReindexRepo("repo", ps)
	require.NoError(r.t, err)
}

func (r *interleaveRig) resume() {
	if r.split {
		_, err := r.idx.resumeCatchup(r.hold(""))
		require.NoError(r.t, err)
	}
}

func (r *interleaveRig) finish() {
	reachDone := &catchupTopology{}
	_, err := r.idx.runCatchup(nil, true, reachDone)
	require.NoError(r.t, err)
}

// A resolve that runs while a catch-up is parked, and finds the declaration
// gone, must not leave the callers unresolved once the declaration is back.
// There are more callers than the affected-by bound admits.
func TestResolveBesideParkedCatchupKeepsCallers(t *testing.T) {
	withFoo, noFoo := "package sample\nfunc Keep() {}\nfunc Foo() {}\n", "package sample\nfunc Keep() {}\n"
	const callers = defaultAffectedByMax + 5
	for name, beside := range map[string]func(*interleaveRig) error{
		"nothing": func(*interleaveRig) error { return nil },
		"other repository saved": func(r *interleaveRig) error {
			z := filepath.Join(r.rootB, "z.go")
			r.write(z, "package zed\nfunc Foo(b string, c int) {}\n")
			_, err := r.mi.IncrementalReindexRepo("other", []string{z})
			return err
		},
		"namesake file resolved again": func(r *interleaveRig) error {
			return r.idx.ReresolveFileScoped(filepath.Join(r.rootA, "sub", "y.go"))
		},
		"caller resolved again": func(r *interleaveRig) error {
			return r.idx.ReresolveFileScoped(filepath.Join(r.rootA, "u000.go"))
		},
		"whole graph resolved": func(r *interleaveRig) error {
			return r.mi.RunPreEnrichResolve(r.t.Context(), nil, nil)
		},
	} {
		for _, split := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/split=%t", name, split), func(t *testing.T) {
				a := map[string]string{"go.mod": "module a.test/a\n", "x.go": withFoo, "sub/y.go": "package sub\nfunc Foo(a int) {}\n"}
				for i := range callers {
					a[fmt.Sprintf("u%03d.go", i)] = fmt.Sprintf("package sample\nfunc Use%d() { Foo() }\n", i)
				}
				r := newInterleaveRig(t, split, a, map[string]string{"go.mod": "module b.test/b\n", "z.go": "package zed\nfunc Foo(b string) {}\n"})
				unbound := func() (n int) {
					for i := range callers {
						bound := false
						for _, e := range r.store.GetOutEdges(fmt.Sprintf("repo/u%03d.go::Use%d", i, i)) {
							bound = bound || e.Kind == graph.EdgeCalls && e.To == "repo/x.go::Foo"
						}
						if !bound {
							n++
						}
					}
					return n
				}
				require.Zero(t, unbound())
				r.edit("x.go", noFoo)
				require.Equal(t, split, r.parks == 1)
				require.NoError(t, beside(r))
				r.edit("x.go", withFoo)
				r.finish()
				require.Zero(t, unbound(), "callers of the restored declaration stay unresolved")
			})
		}
	}
}

// Point edits given up between stages, mixed with batches, deletions,
// evictions, resolution-input changes, forced re-resolves and saves of another
// repository, leave the relations a whole index of the final files has, both
// when every catch-up finishes in its own hold and when holds park it. The
// reference is a whole index because both modes can share a wrong binding.
func TestIncrementalMutationsMatchWholeIndex(t *testing.T) {
	goBody := func(rng *rand.Rand, f int) string {
		var b strings.Builder
		b.WriteString("package sample\n")
		for i := range rng.Intn(3) {
			fmt.Fprintf(&b, "// s%d\n", i)
		}
		if rng.Intn(2) == 0 {
			fmt.Fprintf(&b, "type T%d struct{ A int }\nfunc (t T%d) M%d() { F%d_0() }\n", f, f, rng.Intn(3), rng.Intn(3))
		}
		for fn := range 4 {
			if rng.Intn(4) == 0 {
				continue
			}
			fmt.Fprintf(&b, "func F%d_%d(%s) {\n", f, fn, []string{"", "n int"}[rng.Intn(2)])
			for range rng.Intn(3) {
				fmt.Fprintf(&b, "\tF%d_%d()\n", rng.Intn(3), rng.Intn(4))
			}
			// The argument's row is recorded in this file and leaves no node of it.
			fmt.Fprintf(&b, "\tv := F%d_1()\n\tF%d_2(v)\n", (f+1)%3, (f+2)%3)
			fmt.Fprintf(&b, "\tvar t T%d; t.M%d()\n}\n", rng.Intn(3), rng.Intn(3))
		}
		return b.String()
	}
	tsBody := func(rng *rand.Rand, f int) string {
		var b strings.Builder
		o := (f + 1 + rng.Intn(2)) % 3
		fmt.Fprintf(&b, "import { g%d_0, g%d_1, g%d_2 as alias } from '%s';\n", o, o, o, []string{fmt.Sprintf("./t%d", o), fmt.Sprintf("@lib/t%d", o)}[rng.Intn(2)])
		if rng.Intn(3) == 0 {
			fmt.Fprintf(&b, "export { g%d_%d as re%d } from './t%d';\n", o, rng.Intn(3), f, o)
		}
		if rng.Intn(3) == 0 {
			fmt.Fprintf(&b, "import { re%d } from './t%d';\nexport function useRe%d() { re%d(); }\n", o, o, f, o)
		}
		for fn := range 3 {
			if rng.Intn(4) == 0 {
				continue
			}
			fmt.Fprintf(&b, "export function g%d_%d(%s) { %s; }\n", f, fn, []string{"", "n: number"}[rng.Intn(2)],
				[]string{fmt.Sprintf("g%d_0()", o), fmt.Sprintf("g%d_1()", o), "alias()"}[rng.Intn(3)])
		}
		return b.String()
	}
	tsconfig := func(rng *rand.Rand) string {
		return fmt.Sprintf(`{"compilerOptions":{"baseUrl":".","paths":{"@lib/*":["%s/*"]}}}`, []string{".", "./nowhere"}[rng.Intn(2)])
	}
	for seed := int64(100); seed < 104; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			lang := []string{"go", "ts"}[seed%2]
			body := func(rng *rand.Rand, f int) (string, string) {
				if lang == "go" {
					return fmt.Sprintf("f%d.go", f), goBody(rng, f)
				}
				return fmt.Sprintf("t%d.ts", f), tsBody(rng, f)
			}
			var out [2][]string
			var whole []string
			var script []string
			for pass, split := range []bool{false, true} {
				rng := rand.New(rand.NewSource(seed))
				a := map[string]string{"go.mod": "module a.test/a\n", "tsconfig.json": tsconfig(rng)}
				for f := range 3 {
					n, c := body(rng, f)
					a[n] = c
				}
				r := newInterleaveRig(t, split, a, map[string]string{"go.mod": "module b.test/b\n", "z.go": "package zed\nfunc F0_0() {}\n", "z.ts": "export function g0_0() {}\n"})
				script = nil
				for step := range 20 {
					op := rng.Intn(14)
					f := rng.Intn(3)
					n, c := body(rng, f)
					n2, c2 := body(rng, (f+1)%3)
					cfg := tsconfig(rng)
					switch {
					case op < 6:
						script = append(script, "edit "+n)
						r.edit(n, c)
					case op < 9:
						script = append(script, "resume")
						r.resume()
					case op == 9:
						script = append(script, "batch "+n+" "+n2)
						r.write(filepath.Join(r.rootA, n), c)
						r.write(filepath.Join(r.rootA, n2), c2)
						r.batch(n, n2)
					case op == 10:
						script = append(script, "delete "+n)
						require.NoError(t, os.RemoveAll(filepath.Join(r.rootA, n)))
						r.batch(n)
					case op == 11:
						script = append(script, "evict "+n)
						_, _, err := r.mi.incrementalEvictRepoRaw("repo", filepath.Join(r.rootA, n))
						require.NoError(t, err)
						r.edit(n, c)
					case op == 12:
						script = append(script, "foreign")
						z := []string{"z.go", "z.ts"}[seed%2]
						zc := fmt.Sprintf("package zed\nfunc F%d_%d(a%d int) {}\n", f, step%4, step)
						if lang == "ts" {
							zc = fmt.Sprintf("export function g%d_%d(a%d: number) {}\n", f, step%3, step)
						}
						r.write(filepath.Join(r.rootB, z), zc)
						_, err := r.mi.IncrementalReindexRepo("other", []string{filepath.Join(r.rootB, z)})
						require.NoError(t, err)
					case op == 13 && lang == "ts":
						script = append(script, "tsconfig")
						r.write(filepath.Join(r.rootA, "tsconfig.json"), cfg)
						r.batch("tsconfig.json")
					default:
						script = append(script, "reresolve "+n)
						require.NoError(t, r.idx.ReresolveFileScoped(filepath.Join(r.rootA, n)))
					}
				}
				r.finish()
				require.Equal(t, split, r.parks > 0, "parked catch-ups: %d", r.parks)
				require.Empty(t, r.store.RepoWork("repo"))
				out[pass] = catchupEdges(r.store)
				if split {
					fresh := func(root string) map[string]string {
						files := map[string]string{}
						entries, _ := os.ReadDir(root)
						for _, e := range entries {
							if e.Type().IsRegular() {
								data, _ := os.ReadFile(filepath.Join(root, e.Name()))
								files[e.Name()] = string(data)
							}
						}
						return files
					}
					whole = catchupEdges(newInterleaveRig(t, false, fresh(r.rootA), fresh(r.rootB)).store)
				}
			}
			// The member-call spelling of an unresolved target depends on which
			// pass tried it last, in a serial run too.
			normal := func(edges []string) string {
				lines := strings.Split(strings.ReplaceAll(strings.Join(edges, "\n"), "unresolved::*.", "unresolved::"), "\n")
				sort.Strings(lines)
				return strings.Join(lines, "\n")
			}
			require.Equal(t, normal(whole), normal(out[0]), "serial: %s", strings.Join(script, "; "))
			require.Equal(t, normal(whole), normal(out[1]), "parked: %s", strings.Join(script, "; "))
		})
	}
}
