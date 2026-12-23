package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// Two classes declare format, so only the receiver's declared type tells which
// one a call reaches (#2811).
func TestKotlinScopedReceiversResolveToDeclaredType(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"java/shop/PriceFormatter.java": "package shop;\npublic class PriceFormatter { public String format(int cents) { return \"\"; } }\n",
		"java/shop/DateFormatter.java":  "package shop;\npublic class DateFormatter { public String format(int day) { return \"\"; } }\n",
		"kotlin/shop/Property.kt": "package shop\n\nclass Property(private val prices: PriceFormatter) {\n" +
			"    fun print(cents: Int): String = prices.format(cents)\n}\n",
		"kotlin/shop/Parameter.kt": "package shop\n\nfun printPrice(formatter: PriceFormatter, cents: Int): String = formatter.format(cents)\n" +
			"\nfun printDate(formatter: DateFormatter, day: Int): String = formatter.format(day)\n",
		"kotlin/shop/Extension.kt": "package shop\n\nfun PriceFormatter.printExtension(cents: Int): String = format(cents)\n",
	}
	for rel, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, content)
	}

	g := graph.New()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Workers = 2
	_, err := New(g, reg, cfg, zap.NewNop()).Index(dir)
	require.NoError(t, err)

	got := map[string]string{}
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeCalls && filepath.Ext(e.FilePath) == ".kt" {
			require.Equal(t, graph.OriginASTResolved, e.Origin, "%s -> %s", e.From, e.To)
			got[e.From] = e.To
		}
	}
	require.Equal(t, map[string]string{
		"kotlin/shop/Property.kt::Property.print":                 "java/shop/PriceFormatter.java::PriceFormatter.format",
		"kotlin/shop/Extension.kt::PriceFormatter.printExtension": "java/shop/PriceFormatter.java::PriceFormatter.format",
		"kotlin/shop/Parameter.kt::printPrice":                    "java/shop/PriceFormatter.java::PriceFormatter.format",
		"kotlin/shop/Parameter.kt::printDate":                     "java/shop/DateFormatter.java::DateFormatter.format",
	}, got)
}
