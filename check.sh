#!/bin/bash
# Two methods of one name, in two classes of one file, exchange their parameters: which names does a save report as changed?
# Asked the same in three versions: the last release, the commit before the change and the change.
set -uo pipefail
new=$(git rev-parse HEAD^); before=$(git rev-parse HEAD^^)
W=$RUNNER_TEMP/w; mkdir -p "$W/tmp"; export TMPDIR=$W/tmp
cat > "$W/zz_exchanged_test.go" <<'GO'
package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
)

func TestZZExchangedParameters(t *testing.T) {
	class := func(name, parameters string) string {
		return "export class " + name + " {\n  close(" + parameters + "): void {}\n}\n"
	}
	for _, names := range [][2]string{{"Writer", "Reader"}, {"Reader", "Writer"}} {
		dir := t.TempDir()
		path := filepath.Join(dir, "types.ts")
		require.NoError(t, os.WriteFile(path, []byte(class(names[0], "force: boolean")+class(names[1], "")), 0o600))
		idx := New(builderOpenStore(t, names[0]), goTSRegistry(), config.Default().Index, zap.NewNop())
		idx.SetRepoPrefix("repo")
		_, err := idx.Index(dir)
		require.NoError(t, err)
		saves, changed := 0, []string{}
		idx.affectedByDeltaHook = func(_ string, keys []string) {
			saves++
			for _, key := range keys {
				changed = append(changed, stableSymbolKeyName(key))
			}
		}
		bumpMtime(t, path, class(names[0], "")+class(names[1], "force: boolean")+"export function added(): void {}\n")
		_, err = idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		idx.Close()
		fmt.Printf("EXCHANGED %s stands first: %d comparisons, changed names %q\n", names[0], saves, changed)
	}
}
GO
for v in v0.64.14 "$before" "$new"; do
  git worktree add -q --detach "$W/v" "$v" && cp "$W/zz_exchanged_test.go" "$W/v/internal/indexer/" && (cd "$W/v" && echo "== $(git log -1 --format='%h %s')" && go test -v -count=1 -run '^TestZZExchangedParameters$' ./internal/indexer 2>&1 | grep -v 'tree-sitter\|TOKEN_COUNT\|note:\|^ *|\|In file included\|^ *[0-9]* |' | grep -E "EXCHANGED|--- |^ok|^FAIL|panic|Error|rror:" | tail -40)
  git worktree remove --force "$W/v"
done
exit 0
