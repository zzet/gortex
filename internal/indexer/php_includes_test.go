//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

func checkPHPImports(t *testing.T, g graph.Reader, file string, want map[int]string) {
	t.Helper()
	got := map[int]string{}
	for _, e := range g.GetOutEdges(file) {
		if e.Kind != graph.EdgeImports {
			continue
		}
		assert.NotContains(t, got, e.Line)
		got[e.Line] = e.To
		assert.False(t, e.CrossRepo)
		if !strings.HasPrefix(e.To, "external::") && e.Meta["fqn"] == nil {
			assert.Equal(t, graph.OriginASTResolved, e.Origin, e.To)
		}
	}
	assert.Equal(t, want, got, file)
}

func TestPHPIncludesOnIndexAndSave(t *testing.T) {
	root := t.TempDir()
	const main = "src/main.php"
	const body = `<?php
use App\Foo;
require 'helper.php';
require_once __DIR__ . '/lib.php';
include './config';
include_once '../shared/util.php';
require 'pkg/one.php';
require 'dup.php';
include 'missing.php';
include './one.php';
`
	writeFileMk(t, filepath.Join(root, main), body)
	writeFileMk(t, filepath.Join(root, "types/foo.php"), "<?php namespace App; class Foo {}\n")
	for _, file := range []string{"src/helper.php", "helper.php", "src/lib.php", "src/config.php", "shared/util.php",
		"nested/pkg/one.php", "a/dup.php", "b/dup.php", "other/missing.php/decoy.php", "App/Foo.php", "new.php"} {
		writeFileMk(t, filepath.Join(root, file), "<?php\n")
	}
	idx, g := newSQLiteIndexer(t)
	_, err := idx.Index(root)
	require.NoError(t, err)
	want := map[int]string{
		2: "types/foo.php::Foo", 3: "src/helper.php", 4: "src/lib.php", 5: "src/config.php",
		6: "shared/util.php", 7: "nested/pkg/one.php", 8: "external::dup.php",
		9: "external::missing.php", 10: "external::./one.php",
	}
	checkPHPImports(t, g, main, want)

	saved := strings.Replace(body, "<?php\n", "<?php\n\nrequire 'new.php';\n", 1)
	writeFile(t, filepath.Join(root, main), saved)
	require.NoError(t, idx.IndexFile(filepath.Join(root, main)))
	moved := map[int]string{3: "new.php"}
	for line, target := range want {
		moved[line+2] = target
	}
	checkPHPImports(t, g, main, moved)
}

func TestPHPIncludeTargetChanges(t *testing.T) {
	root := t.TempDir()
	const main = "src/main.phtml"
	writeFileMk(t, filepath.Join(root, main), "<?php\nrequire 'late.php';\n")
	idx, g := newSQLiteIndexer(t)
	idx.SetRepoPrefix("repo")
	_, err := idx.Index(root)
	require.NoError(t, err)
	check := func(target string) {
		t.Helper()
		checkPHPImports(t, g, "repo/"+main, map[int]string{2: target})
	}
	const missing = "external::late.php"
	check(missing)
	// Save only the target. A second suffix makes the first one ambiguous.
	for _, step := range []struct {
		path   string
		remove bool
		want   string
	}{
		{"a/late.php", false, "repo/a/late.php"},
		{"b/late.php", false, missing},
		{"a/late.php", true, "repo/b/late.php"},
		{"b/late.php", true, missing},
		{"src/late.php", false, "repo/src/late.php"},
	} {
		file := filepath.Join(root, step.path)
		if step.remove {
			require.NoError(t, os.Remove(file))
		} else {
			writeFileMk(t, file, "<?php\n")
		}
		_, err := idx.IncrementalReindexPaths(root, []string{file})
		require.NoError(t, err)
		check(step.want)
	}
}

func TestPHPIncludesStayInTheirRepository(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	main := filepath.Join(a, "src/app.php")
	const body = "<?php\nrequire 'local.php';\nrequire 'foreign.php';\nrequire '../../b/foreign.php';\n"
	writeFileMk(t, main, body)
	writeFileMk(t, filepath.Join(a, "sub/local.php"), "<?php\n")
	writeFileMk(t, filepath.Join(b, "local.php"), "<?php\n")
	writeFileMk(t, filepath.Join(b, "foreign.php"), "<?php\n")
	mi, g := newConcreteMultiIndexer(t, config.RepoEntry{Name: "a", Path: a}, config.RepoEntry{Name: "b", Path: b})
	_, err := mi.IndexAll()
	require.NoError(t, err)
	want := map[int]string{2: "a/sub/local.php", 3: "external::foreign.php", 4: "external::../../b/foreign.php"}
	checkPHPImports(t, g, "a/src/app.php", want)
	writeFile(t, main, body+"require './missing.php';\n")
	_, err = mi.IncrementalReindexRepo("a", []string{main})
	require.NoError(t, err)
	want[5] = "external::./missing.php"
	checkPHPImports(t, g, "a/src/app.php", want)
}
