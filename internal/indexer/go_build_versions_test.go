//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// goVersionFiles is a repository whose functions have one version per operating
// system or per build tag. The parameter of each version has a name of its own.
func goVersionFiles() map[string]string {
	const other = "//go:build !darwin && !linux && !windows\n\n"
	const many = "//go:build one && two && three && four\n\n" // more tags than are tried
	files := map[string]string{
		"app/go.mod": "module example.org/app\n\ngo 1.24\n",
		// Lines 6 to 10 pass a field, line 11 a parameter.
		"app/use.go": `package app

type process struct{ pid int }

func (p process) Use(n int) int {
	birth(p.pid)
	tagged(p.pid)
	native(p.pid)
	open(p.pid)
	pair(p.pid)
	again := birth(n)
	return again + birth(p.pid+n)
}
`,
		"app/use_windows.go": "package app\n\nfunc OnWindows(p process) { birth(p.pid) }\n",
		"app/use_darwin.go":  "package app\n\nfunc OnDarwin(p process) { birth(p.pid) }\n",
		"app/use_special.go": "//go:build special\n\npackage app\n\nfunc Special(p process) { tagged(p.pid) }\n",

		"app/tagged_a.go": "//go:build special\n\npackage app\n\nfunc tagged(a int) {}\n",
		"app/tagged_b.go": "//go:build !special\n\npackage app\n\nfunc tagged(b int) {}\n",
		// The older form of a constraint.
		"app/native_a.go": "// +build ignore\n\npackage app\n\nfunc native(a int) {}\n",
		"app/native_b.go": "package app\n\nfunc native(b int) {}\n",
		// No build without tags has either, and none has both.
		"app/open_a.go":         "//go:build one\n\npackage app\n\nfunc open(a int) {}\n",
		"app/open_b.go":         "//go:build two\n\npackage app\n\nfunc open(b int) {}\n",
		"app/use_many_linux.go": many + "package app\n\nfunc ManyOnLinux(p process) { many(p.pid) }\n",
		"app/many_windows.go":   many + "package app\n\nfunc many(windows int) {}\n",
		"app/many_linux.go":     many + "package app\n\nfunc many(linux int) {}\n",
		// No constraint tells these two apart, so they are no versions.
		"app/pair_a.go": "package app\n\nfunc pair(a int) {}\n",
		"app/pair_b.go": "package app\n\nfunc pair(b int) {}\n",

		"app/cmd/main.go": "package main\n\nimport \"example.org/app/plat\"\n\ntype process struct{ pid int }\n\nfunc run(p process) {\n\tplat.Alive(p.pid)\n\tplat.Open(p.pid)\n}\n",
		"app/plat/one.go": "//go:build one\n\npackage plat\n\nfunc Open(a int) {}\n",
		"app/plat/two.go": "//go:build two\n\npackage plat\n\nfunc Open(b int) {}\n",
	}
	for _, system := range []string{"darwin", "linux", "windows", "other"} {
		constraint := ""
		if system == "other" {
			constraint = other
		}
		files["app/birth_"+system+".go"] = constraint + "package app\n\nfunc birth(" + system + " int) int { return " + system + " }\n"
		files["app/plat/alive_"+system+".go"] = constraint + "package plat\n\nfunc Alive(" + system + " int) {}\n"
	}
	return files
}

// thisSystem is the version of goVersionFiles that a build here has.
func thisSystem() string {
	switch runtime.GOOS {
	case "darwin", "linux", "windows":
		return runtime.GOOS
	}
	return "other"
}

// save writes a file and indexes it as the watcher does.
func (w *startWorkspace) save(name, content string) {
	w.t.Helper()
	changed, rel, _ := strings.Cut(name, "/")
	at := slices.IndexFunc(w.repos, func(repo config.RepoEntry) bool { return repo.Name == changed })
	path := filepath.Join(w.repos[at].Path, filepath.FromSlash(rel))
	bumpMtime(w.t, path, content)
	_, err := w.mi.IncrementalReindexRepo(changed, []string{path})
	require.NoError(w.t, err)
}

// A call goes to the version of a function that a build has together with the
// calling file, of several the one for this system. If neither tells, it stays
// open. An argument always goes where its call goes.
func TestGoCallsAndArgumentsReachTheVersionOfTheirBuild(t *testing.T) {
	links := newStartWorkspace(t, goVersionFiles()).links()
	require.Subset(t, links, goVersionLinks(thisSystem()))
	for _, link := range links {
		for _, name := range []string{"open", "Open"} {
			require.NotContains(t, link, "-> app/"+name)
			require.NotContains(t, link, "::"+name+"#param")
		}
	}
}

func goVersionLinks(here string) []string {
	var want []string
	link := func(from, source, to, param, at string) {
		want = append(want,
			fmt.Sprintf("%s -calls-> %s @%s", from, to, at),
			fmt.Sprintf("%s -arg_of-> %s#param:%s @%s", source, to, param, at))
	}
	const use, field = "app/use.go::process.Use", "app/use.go::process.pid"
	birth := "app/birth_" + here + ".go::birth"
	link(use, field, birth, here, "app/use.go:6")
	link(use, use+"#param:n", birth, here, "app/use.go:11")
	link(use, field, "app/tagged_b.go::tagged", "b", "app/use.go:7")
	link(use, field, "app/native_b.go::native", "b", "app/use.go:8")
	link("app/use_windows.go::OnWindows", field, "app/birth_windows.go::birth", "windows", "app/use_windows.go:3")
	link("app/use_darwin.go::OnDarwin", field, "app/birth_darwin.go::birth", "darwin", "app/use_darwin.go:3")
	link("app/use_special.go::Special", field, "app/tagged_a.go::tagged", "a", "app/use_special.go:5")
	link("app/use_many_linux.go::ManyOnLinux", field, "app/many_linux.go::many", "linux", "app/use_many_linux.go:5")
	link("app/cmd/main.go::run", "app/cmd/main.go::process.pid", "app/plat/alive_"+here+".go::Alive", here, "app/cmd/main.go:8")
	link(use, field, "app/pair_a.go::pair", "a", "app/use.go:10")
	return append(want,
		use+" -calls-> unresolved::open @app/use.go:9", field+" -arg_of-> unresolved::open @app/use.go:9")
}

// A save, a start with a changed file and an upgrade leave the same links as a
// new index of the same files.
func TestGoVersionsAgreeAfterSaveStartAndUpgrade(t *testing.T) {
	files, here := goVersionFiles(), thisSystem()
	type change struct{ file, content string }
	for name, changes := range map[string][]change{
		"calling file":         {{"app/use.go", files["app/use.go"] + "\nfunc again(n int) { birth(n) }\n"}},
		"calling package":      {{"app/cmd/main.go", files["app/cmd/main.go"] + "\nfunc again(n int) { plat.Alive(n) }\n"}},
		"version for here":     {{"app/birth_" + here + ".go", files["app/birth_"+here+".go"] + "\nfunc more() {}\n"}},
		"parameter renamed":    {{"app/tagged_b.go", "//go:build !special\n\npackage app\n\nfunc tagged(renamed int) {}\n"}},
		"tags swapped":         {{"app/tagged_b.go", strings.Replace(files["app/tagged_b.go"], "!special", "special", 1)}, {"app/tagged_a.go", strings.Replace(files["app/tagged_a.go"], "special", "!special", 1)}},
		"tag that helps":       {{"app/open_b.go", strings.Replace(files["app/open_b.go"], "two", "!one", 1)}},
		"tag of the caller":    {{"app/use.go", "//go:build special\n\n" + files["app/use.go"]}},
		"caller for a system":  {{"app/use.go", "//go:build windows\n\n" + files["app/use.go"]}},
		"one of two taken out": {{"app/pair_a.go", "package app\n"}},
		"version taken out":    {{"app/birth_" + here + ".go", "package app\n"}},
		"version replaced":     {{"app/native_b.go", "package app\n"}, {"app/native_a.go", "package app\n\nfunc native(a int) {}\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			after := maps.Clone(files)
			for _, c := range changes {
				after[c.file] = c.content
			}
			fresh := newStartWorkspace(t, after).links()

			saved := newStartWorkspace(t, files)
			for _, c := range changes {
				saved.save(c.file, c.content)
			}
			want := fresh
			if name == "version taken out" {
				// A changed function loses the variables that take its result until
				// their own files are saved (#2776).
				want = slices.DeleteFunc(slices.Clone(fresh), func(link string) bool { return strings.Contains(link, " -returns_to-> ") })
				require.Len(t, want, len(fresh)-1)
			}
			require.Equal(t, want, saved.links(), "save")
			saved.upgrade()
			require.Equal(t, fresh, saved.links(), "upgrade")

			started := newStartWorkspace(t, files)
			for _, c := range changes {
				started.restart(c.file, c.content, nil)
			}
			require.Equal(t, want, started.links(), "start")
		})
	}
}

// A deleted version leaves its calls and arguments to the one that takes its place.
func TestGoVersionFileDeleted(t *testing.T) {
	files := goVersionFiles()
	files["app/native_a.go"] = "package app\n\nfunc native(a int) {}\n"
	w := newStartWorkspace(t, files)
	path := filepath.Join(w.repos[0].Path, "native_a.go")
	require.NoError(t, os.Remove(path))
	_, err := w.mi.IncrementalReindexRepo("app", []string{path})
	require.NoError(t, err)
	delete(files, "app/native_a.go")
	require.Equal(t, newStartWorkspace(t, files).links(), w.links())
}

// A new version of a function, and the old one that leaves its system to it.
func TestGoVersionAddedForThisSystem(t *testing.T) {
	const use = "package app\n\ntype process struct{ pid int }\n\nfunc (p process) Use(n int) int {\n\tm := birth(p.pid)\n\ttwice(n, n)\n\treturn m + birth(n)\n}\n"
	before := map[string]string{
		"app/go.mod":   "module example.org/app\n\ngo 1.24\n",
		"app/use.go":   use,
		"app/birth.go": "package app\n\nfunc birth(all int) int { return all }\n\nfunc twice(a, b int) {}\n",
	}
	added, addedText := "app/birth_"+runtime.GOOS+".go", "package app\n\nfunc birth(here int) int { return here }\n\nfunc twice(c, d int) {}\n"
	rest := "//go:build !" + runtime.GOOS + "\n\npackage app\n\nfunc birth(all int) int { return all }\n\nfunc twice(a, b int) {}\n"
	after := maps.Clone(before)
	after[added], after["app/birth.go"] = addedText, rest
	fresh := newStartWorkspace(t, after).links()
	require.Contains(t, fresh, "app/use.go::process.pid -arg_of-> "+added+"::birth#param:here @app/use.go:6")

	for name, tc := range map[string]struct {
		order []string
		lost  string // the link of a new index that the saves lose
	}{
		"new file first": {order: []string{added, "app/birth.go"}},
		// A changed function loses the variables that take its result until their
		// own files are saved (#2776).
		"old file first": {[]string{"app/birth.go", added}, added + "::birth -returns_to-> app/use.go::process.Use#local:m@+2 @app/use.go:6"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newStartWorkspace(t, before)
			for _, file := range tc.order {
				w.save(file, after[file])
			}
			want := slices.Clone(fresh)
			if tc.lost != "" {
				require.Contains(t, want, tc.lost)
				want = slices.DeleteFunc(want, func(link string) bool { return link == tc.lost })
			}
			require.Equal(t, want, w.links())
		})
	}
}

// An index of an older version has calls and arguments that end at the version
// for another system. An upgrade links them anew.
func TestUpgradeDropsLinksToOtherGoVersions(t *testing.T) {
	w := newStartWorkspace(t, goVersionFiles())
	fresh := w.links()
	wrong := "darwin"
	if thisSystem() == wrong {
		wrong = "linux"
	}
	right, other := "app/birth_"+thisSystem()+".go::birth", "app/birth_"+wrong+".go::birth"
	var moved []graph.EdgeReindex
	for _, e := range w.store.AllEdges() {
		if e.FilePath != "app/use.go" || !strings.HasPrefix(e.To, right) {
			continue
		}
		old := e.To
		e.To = other
		if e.Kind == graph.EdgeArgOf {
			e.To += "#param:" + wrong
		}
		moved = append(moved, graph.EdgeReindex{Edge: e, OldTo: old})
	}
	require.Len(t, moved, 7)
	w.store.ReindexEdges(moved)
	require.NotEqual(t, fresh, w.links())
	w.upgrade()
	require.Equal(t, fresh, w.links())
}
