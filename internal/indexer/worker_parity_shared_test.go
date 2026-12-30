package indexer

import (
	"os"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/crashpool"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A file has to give the same result whether the daemon or a worker process
// parses it, or turning workers on changes the index.
func TestExtractFile_WorkerGivesTheDaemonsResult(t *testing.T) {
	pool, err := crashpool.NewPool(crashpool.Config{Argv: []string{os.Args[0]}, Env: []string{crashWorkerEnv + "=1"}, Workers: 1})
	require.NoError(t, err)
	defer pool.Close()
	idx := newTestIndexer(graph.New())
	languages.RegisterAll(idx.registry)

	for name, src := range map[string]string{
		"a.go":    "package a\n\nimport \"fmt\"\n\nconst Limit = \"ten\"\n\n// Box holds a value.\ntype Box[T any] struct {\n\tV T `json:\"v\"`\n}\n\nfunc (b *Box[T]) Get(n int) (T, error) {\n\tfmt.Println(n)\n\treturn b.V, nil\n}\n\nfunc Name() string { return \"box\" }\n",
		"bad.go":  "package a\n\nfunc F() {\n\tx := \n}\n\nfunc G( {}\n",
		"a.py":    "import os\n\nLIMIT = \"ten\"\n\n@dec\nclass Box(Base):\n    size: int = 1\n\n    def get(self, n: int = 2) -> str:\n        return os.getenv(\"HOME\") + str(n)\n",
		"a.ts":    "import { b as c } from './b';\nexport const LIMIT = 'ten';\nexport interface Shape { size: number }\nexport class Box<T extends Shape> implements Shape {\n  size = 1;\n  get(n?: T): Promise<string> { return c(n); }\n}\n",
		"a.js":    "const b = require('./b');\nclass Box extends b.Base { get(n = 1) { return b.call(n); } }\nmodule.exports = { Box };\n",
		"A.java":  "package a;\nimport java.util.List;\n@Service\npublic class A<T> extends B implements C {\n  static final String LIMIT = \"ten\";\n  public List<T> get(int n) throws E { return run(n); }\n}\n",
		"a.cs":    "using System;\nnamespace A {\n  [Tag] public partial class Box<T> : Base where T : class {\n    const string Limit = \"ten\";\n    public int Size { get; set; }\n    public T Get(int n) { return Run(n); }\n  }\n}\n",
		"a.rs":    "use std::fmt;\nconst LIMIT: &str = \"ten\";\n#[derive(Debug)]\npub struct Box<T: Clone> { v: T }\nimpl<T: Clone> fmt::Display for Box<T> {\n  fn fmt(&self, f: &mut fmt::Formatter) -> fmt::Result { run(f) }\n}\n",
		"a.c":     "#include <stdio.h>\n#define LIMIT 10\nstruct box { int v; };\nstatic int get(struct box *b) { return printf(\"%d\", b->v); }\n",
		"a.cpp":   "#include <vector>\nnamespace a {\ntemplate <typename T> class Box : public Base {\n public:\n  virtual T get(int n = 1) const override { return run(n); }\n};\n}\n",
		"a.rb":    "require 'b'\nmodule A\n  LIMIT = 'ten'\n  class Box < Base\n    include C\n    attr_reader :size\n    def get(n = 1) = run(n)\n  end\nend\n",
		"a.php":   "<?php\nnamespace A;\nuse B\\C;\nclass Box extends C implements D {\n  const LIMIT = 'ten';\n  public function get(?int $n = 1): string { return $this->run($n); }\n}\n",
		"a.kt":    "package a\nimport b.C\ndata class Box<T : Any>(val v: T) : C() {\n  companion object { const val LIMIT = \"ten\" }\n  suspend fun get(n: Int = 1): T = run(n)\n}\n",
		"a.swift": "import Foundation\nprotocol P { func get() }\nstruct Box<T: P>: P {\n  let v: T\n  func get() { run(v) }\n}\n",
		"a.scala": "package a\nimport b.C\ncase class Box[T <: C](v: T) extends C with D {\n  def get(n: Int = 1): T = run(n)\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			lang, ok := idx.registry.DetectLanguage(name)
			require.True(t, ok)
			ext, ok := idx.registry.GetByLanguage(lang)
			require.True(t, ok)
			own, skipped, err := idx.extractFile(nil, nil, name, name, lang, ext, []byte(src))
			require.NoError(t, err)
			require.False(t, skipped)
			defer own.ReleaseTree()
			worker, skipped, err := idx.extractFile(pool, nil, name, name, lang, ext, []byte(src))
			require.NoError(t, err)
			require.False(t, skipped)
			defer worker.ReleaseTree()

			require.Greater(t, len(own.Nodes), 1)
			// Going through the fields means that a new one is compared too.
			for _, field := range reflect.VisibleFields(reflect.TypeFor[parser.ExtractionResult]()) {
				if field.Name == "Tree" {
					continue
				}
				want := reflect.ValueOf(own).Elem().FieldByIndex(field.Index).Interface()
				got := reflect.ValueOf(worker).Elem().FieldByIndex(field.Index).Interface()
				require.Equal(t, want, got, field.Name)
			}
			require.Equal(t, own.Tree != nil, worker.Tree != nil, "tree")
			if own.Tree != nil {
				require.Equal(t, own.Tree.Source(), worker.Tree.Source())
				require.Equal(t, own.Tree.ParseErrorLocations(), worker.Tree.ParseErrorLocations())
			}
		})
	}
}
