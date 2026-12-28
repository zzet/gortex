//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// The terminal selector is unchanged. A new async producer must change
// its target both in a live workspace and when a saved file is reopened.
func TestRustAsyncChainSave(t *testing.T) {
	const file = "app/src/lib.rs"
	const source = `pub struct Left;
impl Left {
    pub async fn make() -> Result<Self, ()> { Ok(Self) }
    pub fn read(&self) -> u8 { 1 }
}
pub struct Right;
impl Right {
    pub async fn make() -> Result<Self, ()> { Ok(Self) }
    pub fn read(&self) -> u8 { 2 }
}
async fn run() -> Result<u8, ()> { Ok(Left::make().await?.read()) }
`
	for _, how := range []string{"together", "while off"} {
		t.Run(how, func(t *testing.T) {
			files := unrelatedRustFiles()
			files[file] = source
			w := newStartWorkspace(t, files, languages.NewRustExtractor())
			check := func(owner string) {
				t.Helper()
				var targets []string
				for _, edge := range w.store.GetOutEdges(file + "::run") {
					if edge.Kind == graph.EdgeCalls && strings.HasSuffix(edge.To, ".read") {
						targets = append(targets, edge.To)
					}
				}
				require.Equal(t, []string{file + "::" + owner + ".read"}, targets)
			}
			check("Left")
			for _, owner := range []string{"Right", "Left"} {
				body := strings.Replace(source, "Left::make", owner+"::make", 1)
				files = w.saveRustSteps(t, files, []map[string]string{{file: body}}, how)
				check(owner)
			}
		})
	}
}
