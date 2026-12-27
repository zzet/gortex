//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// Several files declare start, so only the import of the calling file tells which
// one a bare call means (#2855). A save must leave the links a new index makes.
func TestKotlinCallsFollowTheirImport(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"context/Start.kt":  "package lib.context\n\nfun start(a: Int) {}\n\nfun start(a: String) {}\n",
		"lazy/Start.kt":     "package lib.lazy\n\nfun start(a: Long) {}\n",
		"context/Global.kt": "package lib.context\n\nobject Global {\n    fun start() {}\n    fun stop() {}\n}\n",
		"lazy/Other.kt":     "package lib.lazy\n\nclass Other {\n    fun launch() {}\n    fun stop() {}\n\n    companion object {\n        fun create() {}\n    }\n}\n",
		"jvm/Platform.kt":   "package lib.mp\n\nfun platform() {}\n",
		"js/Platform.kt":    "package lib.mp\n\nfun platform() {}\n",
		"base/Base.kt":      "package base\n\nopen class Base {\n    fun start() {}\n}\n",
		"ext/A.kt":          "package ext\n\nclass A\n\nfun A.load() {}\n",
		"ext/B.kt":          "package ext\n\nclass B\n\nfun B.load() {}\n",
		"other/A.kt":        "package other\n\nimport ext.A\n\nfun A.load() {}\n",
		"app/Ext.kt":        "package app\n\nimport ext.A\nimport ext.load\n\nfun A.show() {\n    load()\n}\n",
		"app/Main.kt": "package app\n\nimport lib.context.start\nimport lib.lazy.start as startLazy\nimport lib.context.Global.stop\nimport lib.lazy.Other.Companion.create\n" +
			"import kotlinx.coroutines.launch\nimport lib.mp.platform\n\n" +
			"fun main() {\n    create()\n    start(1)\n    startLazy(1)\n    stop()\n    launch()\n    platform()\n    with(x) { start(1) }\n}\n",
		"app/Screen.kt": "package app\n\nimport base.Base\nimport lib.context.start\n\nclass Screen : Base() {\n    fun show() {\n        start()\n    }\n}\n",
	}
	for rel, text := range files {
		writeFileMk(t, filepath.Join(root, filepath.FromSlash(rel)), text)
	}
	repo := config.RepoEntry{Name: "repo", Path: root}
	mi, store := ambiguousCallIndexer(t, repo)
	save := func(rel, text string) {
		t.Helper()
		file := filepath.Join(root, filepath.FromSlash(rel))
		writeFile(t, file, text)
		_, err := mi.IncrementalReindexRepo("repo", []string{file})
		require.NoError(t, err)
	}
	check := func(start string) {
		t.Helper()
		got := callTargets(store, "repo/app/Main.kt::main")
		for line, want := range map[int]string{
			11: "repo/lazy/Other.kt::Other.create",
			12: start,
			13: "repo/lazy/Start.kt::start",
			14: "repo/context/Global.kt::Global.stop",
			15: "unresolved::", // kotlinx is not in the repository
			16: "unresolved::", // two files declare it in the imported package
			17: "unresolved::", // the lambda may run on a type that has a start
		} {
			if want == "unresolved::" {
				require.True(t, graph.IsUnresolvedTarget(got[line]), "line %d: %s", line, got[line])
			} else {
				require.Equal(t, want, got[line], "line %d", line)
			}
		}
		// The class inherits a start, which goes before the imported one.
		inherited := callTargets(store, "repo/app/Screen.kt::Screen.show")[8]
		require.True(t, graph.IsUnresolvedTarget(inherited), inherited)
		// The imported package declares load for two types.
		require.Equal(t, "repo/ext/A.kt::A.load", callTargets(store, "repo/app/Ext.kt::A.show")[7])
		_, fresh := ambiguousCallIndexer(t, repo)
		require.Equal(t, callRows(fresh), callRows(store))
	}
	check("repo/context/Start.kt::start")

	save("app/Main.kt", files["app/Main.kt"]+"\n// More.\n")
	check("repo/context/Start.kt::start")

	save("context/Start.kt", "package lib.context\n\nfun other() {}\n")
	check("unresolved::")
	save("context/Start.kt", "\n"+files["context/Start.kt"])
	check("repo/context/Start.kt::start")

	save("app/Main.kt", strings.Replace(files["app/Main.kt"], "import lib.context.start\n", "import lib.lazy.start\n", 1))
	check("repo/lazy/Start.kt::start")
}
