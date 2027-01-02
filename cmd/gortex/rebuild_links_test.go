package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

var rebuildLinkFiles = map[string]string{
	"lib/go.mod":                        "module example.com/lib\n\ngo 1.22\n",
	"lib/store/store.go":                "package store\n\ntype Store struct{ Size int }\n\nfunc New() *Store { return &Store{} }\n\nfunc (s *Store) Lookup(k string) string { return k }\n\ntype Reader interface{ Lookup(k string) string }\n",
	"lib/store/more.go":                 "package store\n\nfunc Helper() int { return 1 }\n\nconst Limit = 3\n\nfunc Keep(s *Store) *Store { return s }\n\nvar Default = New()\n\ntype Kind string\n\nconst First Kind = \"first\"\n",
	"lib/other/o0.go":                   "package other\n\nfunc F0() {}\n",
	"lib/other/o1.go":                   "package other\n\nfunc F1() {}\n",
	"lib/api/api.go":                    "package api\n\nimport \"net/http\"\n\nfunc Users(w http.ResponseWriter, r *http.Request) {}\n\nfunc Routes() { http.HandleFunc(\"/v1/users\", Users) }\n",
	"lib/package.json":                  "{\"name\": \"@acme/lib\", \"version\": \"1.0.0\", \"main\": \"index.ts\"}\n",
	"lib/index.ts":                      "export { Base, make } from './src/base';\nexport interface Shape { area(): number }\nexport function direct(): number { return 1 }\n",
	"lib/src/base.ts":                   "export class Base { run(): number { return 1 } }\nexport function make(): Base { return new Base() }\nexport const LIMIT = 3;\n",
	"lib/java/com/acme/lib/Parent.java": "package com.acme.lib;\n\npublic class Parent {\n  public static int LIMIT = 3;\n  public int run() { return 1; }\n}\n",
	"lib/java/com/acme/lib/Port.java":   "package com.acme.lib;\n\npublic interface Port { int go(); }\n",
	"lib/acmelib/__init__.py":           "",
	"lib/acmelib/core.py":               "class PyBase:\n    def run(self):\n        return 1\n\n\ndef py_make():\n    return PyBase()\n",
	"lib/docs/guide.md":                 "# Guide\n\nText.\n",

	"app/go.mod":                     "module example.com/app\n\ngo 1.22\n\nrequire example.com/lib v0.0.0\n",
	"app/use/use.go":                 "package use\n\nimport \"example.com/lib/store\"\n\ntype Wrap struct{ s *store.Store }\n\nfunc Run() string {\n\ts := store.New()\n\t_ = store.Helper()\n\t_ = store.Limit\n\treturn s.Lookup(\"a\")\n}\n\nfunc Take(s *store.Store) string { return s.Lookup(\"b\") }\n\ntype Impl struct{}\n\nfunc (Impl) Lookup(k string) string { return k }\n\nvar _ store.Reader = Impl{}\n",
	"app/use/refs.go":                "package use\n\nimport (\n\t\"example.com/lib/other\"\n\t\"example.com/lib/store\"\n)\n\nfunc Refs() any {\n\tother.F1()\n\tf := store.Helper\n\t_ = f\n\t_ = store.Default\n\tvar k store.Kind = store.First\n\t_ = k\n\treturn &store.Store{Size: store.Limit}\n}\n\ntype Emb struct{ store.Store }\n\nfunc Gen(e Emb) { e.Lookup(\"c\"); go store.New(); defer other.F0() }\n",
	"app/use/flow.go":                "package use\n\nimport \"example.com/lib/store\"\n\nfunc Open() *store.Store { return store.New() }\n\nfunc Pass() string { return Take(store.New()) }\n\nfunc Both() (int, int) { return store.Helper(), store.Helper() }\n\nfunc Kept() *store.Store { return store.Keep(store.New()) }\n\nfunc Found() string {\n\ts := store.New()\n\tv := s.Lookup(\"d\")\n\treturn v\n}\n",
	"app/use/use_test.go":            "package use\n\nimport (\n\t\"testing\"\n\n\t\"example.com/lib/store\"\n)\n\nfunc TestHelper(t *testing.T) { store.Helper() }\n",
	"app/client/c.go":                "package client\n\nimport \"net/http\"\n\nfunc Fetch() { _, _ = http.Get(\"http://api/v1/users\") }\n",
	"app/package.json":               "{\"name\": \"@acme/app\", \"version\": \"1.0.0\", \"dependencies\": {\"@acme/lib\": \"1.0.0\"}}\n",
	"app/web/a.ts":                   "import { Base, make, Shape, direct } from '@acme/lib';\n\nexport class Child extends Base implements Shape {\n  area(): number { return make().run() + direct() }\n}\nexport function hold(b: Base): Base { return b }\nexport { direct } from '@acme/lib';\n",
	"app/java/com/acme/app/Kid.java": "package com.acme.app;\n\nimport com.acme.lib.Parent;\nimport com.acme.lib.Port;\n\npublic class Kid extends Parent implements Port {\n  public int go() { return Parent.LIMIT + new Parent().run(); }\n}\n",
	"app/py/m.py":                    "from acmelib.core import PyBase, py_make\n\n\nclass PyKid(PyBase):\n    def go(self):\n        return py_make().run()\n",
	"app/docs/readme.md":             "# Readme\n\nSee [guide](../../lib/docs/guide.md) and `py_make`.\n",
}

// A rebuild of one repository must not lose other repositories' links into it.
func TestRebuildKeepsLinksFromOtherRepositories(t *testing.T) {
	for _, mode := range []string{"warm", "request", "untrack", "killed", "renamed"} {
		t.Run(mode, func(t *testing.T) { rebuildLinks(t, mode) })
	}
}

func rebuildLinks(t *testing.T, mode string) {
	dir := t.TempDir()
	for rel, body := range rebuildLinkFiles {
		p := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	}
	cfg := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(fmt.Sprintf("repos:\n  - {path: %s, name: lib, workspace: w}\n  - {path: %s, name: app, workspace: w}\n", filepath.Join(dir, "lib"), filepath.Join(dir, "app"))), 0o600))
	configured, err := os.ReadFile(cfg)
	require.NoError(t, err)
	storePath := filepath.Join(dir, "store.db")

	read := func(g graph.Store) (links []string) {
		for _, e := range g.AllEdges() {
			links = append(links, fmt.Sprintf("%s -%s-> %s :%d", e.From, e.Kind, e.To, e.Line))
		}
		sort.Strings(links)
		return links
	}
	start := func(then func(*indexer.MultiIndexer, graph.Store)) []string {
		logger := zap.NewNop()
		store, err := store_sqlite.Open(storePath)
		require.NoError(t, err)
		defer store.Close()
		cm, err := config.NewConfigManager(cfg)
		require.NoError(t, err)
		reg := parser.NewRegistry()
		languages.RegisterAll(reg)
		idx := indexer.New(store, reg, config.Default().Index, logger)
		mi := indexer.NewMultiIndexer(store, reg, idx.Search(), cm, logger)
		state := &daemonState{graph: store, indexer: idx, multiIndexer: mi, configManager: cm}
		watcher, _ := warmupDaemonState(state, logger, func() {})
		if watcher != nil {
			defer func() { _ = watcher.Stop() }()
		}
		if then != nil {
			then(mi, store)
		}
		return read(store)
	}
	report := func(label string, want, got []string) {
		in := func(xs []string, x string) bool {
			i := sort.SearchStrings(xs, x)
			return i < len(xs) && xs[i] == x
		}
		for _, x := range want {
			if !in(got, x) {
				t.Errorf("%s: LOST %s", label, x)
			}
		}
		for _, x := range got {
			if !in(want, x) {
				t.Errorf("%s: NEW  %s", label, x)
			}
		}
	}
	cold := start(nil)
	report("nothing changed", cold, start(nil))
	switch mode {
	case "warm", "killed":
		at := time.Now().Add(time.Minute)
		for rel := range rebuildLinkFiles {
			if strings.HasPrefix(rel, "lib/") {
				require.NoError(t, os.Chtimes(filepath.Join(dir, rel), at, at))
			}
		}
		if mode == "killed" {
			// Once while the old rows are leaving, once while new ones arrive.
			killWarmupAt(t, storePath, cfg, "eviction")
			killWarmupAt(t, storePath, cfg, "edge_loop")
		}
		report("rebuilt", cold, start(nil))
	case "renamed":
		at := time.Now().Add(time.Minute)
		for rel, body := range rebuildLinkFiles {
			if strings.HasPrefix(rel, "lib/") {
				if rel == "lib/other/o0.go" {
					require.NoError(t, os.Rename(filepath.Join(dir, rel), filepath.Join(dir, "lib/other/zz.go")))
					continue
				}
				body = strings.NewReplacer("Helper", "Assist", "py_make", "py_build", "make()", "build()", "make }", "build }").Replace(body)
				require.NoError(t, os.WriteFile(filepath.Join(dir, rel), []byte(body), 0o600))
				require.NoError(t, os.Chtimes(filepath.Join(dir, rel), at, at))
			}
		}
		start(nil)
		// A call that changed after it.
		flow := filepath.Join(dir, "app/use/flow.go")
		body := strings.Replace(rebuildLinkFiles["app/use/flow.go"], "return store.New()", "return store.Keep(nil)", 1)
		require.NoError(t, os.WriteFile(flow, []byte(body), 0o600))
		require.NoError(t, os.Chtimes(flow, at, at))
		got := start(nil)
		for _, link := range []string{
			// Gone: unresolved, by name where the kind is looked up by name.
			"app/use/refs.go::Refs -references-> unresolved::Helper :10",
			"app/py/m.py::PyKid.go -calls-> unresolved::py_make :6",
			"app/py/m.py -imports-> unresolved::lib/acmelib/core.py::py_make :1",
			"app/web/a.ts::Child.area -calls-> unresolved::make :4",
			// Moved to another file.
			"app/use/refs.go -imports-> lib/other/o1.go :4",
			"app/use/refs.go::Gen -calls-> lib/other/zz.go::F0 :20",
			// Untouched.
			"app/use/refs.go::Gen -spawns-> lib/store/store.go::New :20",
			"app/py/m.py -imports-> lib/acmelib/core.py::PyBase :1",
		} {
			assert.Contains(t, got, link)
		}
		// The values of a call go with it, and wait with it while it is unresolved.
		dataflow := func(links []string) (bound []string) {
			for _, link := range links {
				from, _, _ := strings.Cut(link, " -")
				if (strings.Contains(link, " -value_flow-> ") || strings.Contains(link, " -arg_of-> ")) &&
					!strings.Contains(from, "unresolved::") && !strings.HasPrefix(from, "dep::") {
					bound = append(bound, link)
				}
			}
			return bound
		}
		flows := dataflow(got)
		both := "lib/store/more.go::Helper -value_flow-> app/use/flow.go::Both :9"
		assert.Contains(t, flows, "lib/store/more.go::Keep -value_flow-> app/use/flow.go::Open :5")
		assert.NotContains(t, flows, "lib/store/store.go::New -value_flow-> app/use/flow.go::Open :5")
		assert.NotContains(t, flows, both)
		report("restarted", flows, dataflow(start(nil)))
		stored := storePath
		storePath = filepath.Join(dir, "new.db")
		report("compared with a new index", dataflow(start(nil)), flows)
		storePath = stored
		more := filepath.Join(dir, "lib/store/more.go")
		require.NoError(t, os.WriteFile(more, []byte(rebuildLinkFiles["lib/store/more.go"]), 0o600))
		require.NoError(t, os.Chtimes(more, at.Add(time.Minute), at.Add(time.Minute)))
		assert.Contains(t, start(nil), both, "the function came back")
	case "request":
		report("rebuilt", cold, start(func(mi *indexer.MultiIndexer, g graph.Store) {
			_, err := mi.IndexRepoCtx(context.Background(), "lib")
			require.NoError(t, err)
		}))
	case "untrack":
		report("untracked and tracked", cold, start(func(mi *indexer.MultiIndexer, g graph.Store) {
			mi.UntrackRepo("lib")
			// Meanwhile the links are references by name.
			untracked := read(g)
			assert.Contains(t, untracked, "app/use/refs.go::Refs -references-> unresolved::Helper :10")
			assert.Contains(t, untracked, "app/web/a.ts::Child.area -calls-> unresolved::make :4")
			_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: filepath.Join(dir, "lib"), Name: "lib", Workspace: "w"})
			require.NoError(t, err)
		}))
	}
	if mode == "renamed" {
		return
	}
	require.NoError(t, os.WriteFile(cfg, configured, 0o600))
	report("restarted", cold, start(nil))
}

// A call that was changed while the daemon was down stays changed when the same
// startup also rebuilds the library it calls.
func TestStartupReadsAChangedCallWhileTheLibraryIsRebuilt(t *testing.T) {
	for _, order := range [][]string{{"lib", "app"}, {"app", "lib"}} {
		t.Run(strings.Join(order, " then "), func(t *testing.T) {
			dir := t.TempDir()
			write := func(rel, body string, at time.Time) {
				p := filepath.Join(dir, rel)
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
				require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
				require.NoError(t, os.Chtimes(p, at, at))
			}
			at := time.Now()
			for rel, body := range rebuildLinkFiles {
				write(rel, body, at)
			}
			const caller = "package use\n\nimport \"example.com/lib/store\"\n\nfunc Open() *store.Store { return store.New() }\n\nfunc Both() (int, int) { return store.Helper(), store.Helper() }\n"
			write("app/use/open.go", caller, at)
			const keep = "package store\n\nfunc Keep(s *Store) *Store { return s }\n"
			write("lib/store/keep.go", keep, at)
			cfg := "repos:\n"
			for _, repo := range order {
				cfg += fmt.Sprintf("  - {path: %s, name: %s, workspace: w}\n", filepath.Join(dir, repo), repo)
			}
			write("config.yaml", cfg, at)
			start := func(name string) (links []string) {
				store, err := store_sqlite.Open(filepath.Join(dir, name))
				require.NoError(t, err)
				defer store.Close()
				cm, err := config.NewConfigManager(filepath.Join(dir, "config.yaml"))
				require.NoError(t, err)
				reg := parser.NewRegistry()
				languages.RegisterAll(reg)
				idx := indexer.New(store, reg, config.Default().Index, zap.NewNop())
				mi := indexer.NewMultiIndexer(store, reg, idx.Search(), cm, zap.NewNop())
				watcher, _ := warmupDaemonState(&daemonState{graph: store, indexer: idx, multiIndexer: mi, configManager: cm}, zap.NewNop(), func() {})
				if watcher != nil {
					defer func() { _ = watcher.Stop() }()
				}
				for _, e := range store.AllEdges() {
					if (e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeValueFlow) && (e.From == "app/use/open.go::Open" || e.To == "app/use/open.go::Open" || e.From == "app/use/open.go::Both") {
						links = append(links, fmt.Sprintf("%s -%s-> %s :%d", e.From, e.Kind, e.To, e.Line))
					}
				}
				sort.Strings(links)
				return links
			}
			assert.Contains(t, start("store.db"), "app/use/open.go::Open -calls-> lib/store/store.go::New :5")

			later := at.Add(time.Minute)
			for rel, body := range rebuildLinkFiles {
				if strings.HasPrefix(rel, "lib/") {
					write(rel, body, later)
				}
			}
			write("lib/store/keep.go", keep, later)
			write("app/use/open.go", strings.Replace(caller, "store.New()", "store.Keep(nil)", 1), later)
			got := start("store.db")
			assert.Equal(t, start("new.db"), got)
			assert.Contains(t, got, "app/use/open.go::Open -calls-> lib/store/keep.go::Keep :5")
			assert.Equal(t, got, start("store.db"), "restarted")
		})
	}
}
