//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// `new Event()` runs the constructor of the class its file means by `Event`,
// not the one of another class with that name. An index and a save agree.
func TestPHPConstructorCallFollowsTheNamespace(t *testing.T) {
	files := map[string]string{
		"src/Log/Event.php":  "<?php\nnamespace App\\Log;\n\nclass Event\n{\n    public function __construct(string $value)\n    {\n    }\n}\n",
		"src/Shop/Event.php": "<?php\nnamespace App\\Shop;\n\nclass Event\n{\n    public function __construct(int $value)\n    {\n    }\n}\n",
		// Inherits its constructor from App\Shop\Event.
		"src/Shop/Sale.php": "<?php\nnamespace App\\Shop;\n\nclass Sale extends Event\n{\n}\n",
	}
	const (
		logCtor  = "src/Log/Event.php::Event.__construct"
		shopCtor = "src/Shop/Event.php::Event.__construct"
	)
	callers := []struct {
		name, header, expr string
		target             string // "" when the class is not in the project
	}{
		{"LogUser", "namespace App\\Run;\n\nuse App\\Log\\Event;", "new Event('x')", logCtor},
		{"ShopUser", "namespace App\\Run;\n\nuse App\\Shop\\Event;", "new Event(1)", shopCtor},
		{"AliasUser", "namespace App\\Run;\n\nuse App\\Shop\\Event as Purchase;", "new Purchase(1)", shopCtor},
		{"AbsoluteUser", "namespace App\\Run;", "new \\App\\Shop\\Event(1)", shopCtor},
		{"QualifiedUser", "namespace App\\Run;\n\nuse App\\Shop;", "new Shop\\Event(1)", shopCtor},
		{"SameNamespaceUser", "namespace App\\Shop;", "new Event(1)", shopCtor},
		{"ScriptUser", "", "new App\\Shop\\Event(1)", shopCtor},
		{"InheritUser", "namespace App\\Run;\n\nuse App\\Shop\\Sale;", "new Sale(1)", shopCtor},
		{"VendorUser", "namespace App\\Run;\n\nuse Vendor\\Lib\\Event;", "new Event(1)", ""},
		{"GlobalUser", "", "new Event(1)", ""},
	}
	source := func(header, name, expr string) string {
		return "<?php\n" + header + "\n\nclass " + name + "\n{\n    public function make(): void\n    {\n        " + expr + ";\n    }\n}\n"
	}
	for _, c := range callers {
		files["src/Run/"+c.name+".php"] = source(c.header, c.name, c.expr)
	}

	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range files {
				writeFileMk(t, filepath.Join(dir, name), body)
			}
			var idx *Indexer
			if backend == "sqlite" {
				idx, _ = newSQLiteIndexer(t)
			} else {
				reg := parser.NewRegistry()
				languages.RegisterAll(reg)
				idx = New(graph.New(), reg, config.Default().Index, zap.NewNop())
			}
			_, err := idx.Index(dir)
			require.NoError(t, err)

			check := func(when string) {
				t.Helper()
				for _, c := range callers {
					var calls []string
					for _, e := range idx.Graph().GetOutEdges("src/Run/" + c.name + ".php::" + c.name + ".make") {
						if e.Kind == graph.EdgeCalls {
							calls = append(calls, e.To)
						}
					}
					if !assert.Len(t, calls, 1, "%s, %s", c.name, when) {
						continue
					}
					if c.target == "" {
						assert.True(t, graph.IsUnresolvedTarget(calls[0]), "%s, %s: ends at %s", c.name, when, calls[0])
					} else {
						assert.Equal(t, c.target, calls[0], "%s, %s", c.name, when)
					}
				}
			}
			check("after the index")

			for _, c := range callers {
				path := filepath.Join(dir, "src/Run", c.name+".php")
				bumpMtime(t, path, source(c.header, c.name, c.expr)+"// saved\n")
				require.NoError(t, idx.IndexFile(path))
			}
			check("after saving the callers")

			ctor := filepath.Join(dir, "src/Shop/Event.php")
			bumpMtime(t, ctor, files["src/Shop/Event.php"]+"// saved\n")
			require.NoError(t, idx.IndexFile(ctor))
			check("after saving the class")
		})
	}
}
