//go:build !gortex_indexer_sharded || gortex_indexer_shard1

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

// A Qt translation file ends in .ts but holds XML. The index and a later save
// both read it like any other XML file, and leave the TypeScript next to it
// alone (#2964).
func TestIndex_QtTranslationIsNotTypeScript(t *testing.T) {
	const translation = `<TS version="2.1" language="de">
<context>
    <name>AddressBookPage</name>
    <message>
        <source>Choose the address (e.g. %1) to send coins to</source>
        <translation>Wähle die Adresse</translation>
    </message>
</context>
</TS>
`
	dir := t.TempDir()
	qt, code := filepath.Join(dir, "app_de.ts"), filepath.Join(dir, "main.ts")
	writeFile(t, qt, translation)
	writeFile(t, code, "export function main() {}\n")
	writeFile(t, filepath.Join(dir, "plain.xml"), "<notes><note>one</note></notes>\n")

	g := graph.New()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Workers = 2
	idx := New(g, reg, cfg, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	check := func() {
		t.Helper()
		file, plain := g.GetNode("app_de.ts"), g.GetNode("plain.xml")
		require.NotNil(t, file)
		require.NotNil(t, plain)
		assert.Equal(t, plain.Language, file.Language)
		assert.NotEqual(t, "typescript", file.Language)
		assert.Empty(t, g.GetOutEdges("app_de.ts"))
		assert.NotNil(t, g.GetNode("main.ts::main"))
	}
	check()
	require.NoError(t, idx.IndexFile(qt))
	check()
}
