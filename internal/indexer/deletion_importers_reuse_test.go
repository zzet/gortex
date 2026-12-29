//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/goanalysis"
	"github.com/zzet/gortex/internal/semantic/tstypes"
)

func newPHPDeletionTestIndexer(t *testing.T, store graph.Store) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	reg.Register(languages.NewPHPExtractor())
	mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	mgr.RegisterProvider(tstypes.NewProvider(tstypes.PHPSpec(), zap.NewNop()))
	t.Cleanup(func() { _ = mgr.Close() })

	idx := New(store, reg, config.Default().Index, zap.NewNop())
	t.Cleanup(func() { idx.Close() })
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	idx.SetSemanticManager(mgr)
	return idx
}

func newGoDeletionTestIndexer(t *testing.T, store graph.Store) *Indexer {
	t.Helper()
	mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	mgr.RegisterProvider(goanalysis.NewProvider(goanalysis.ModeTypeCheck, false, zap.NewNop()))
	t.Cleanup(func() { _ = mgr.Close() })

	idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
	t.Cleanup(func() { idx.Close() })
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	idx.SetSemanticManager(mgr)
	return idx
}

func usageCallers(store graph.Store, targetID string) []string {
	eng := query.NewEngine(store)
	sg := eng.FindUsages(targetID)
	var out []string
	for _, e := range sg.Edges {
		if e != nil && e.To == targetID && e.Kind == graph.EdgeCalls {
			out = append(out, fmt.Sprintf("%s(%s)", e.From, e.Origin))
		}
	}
	slices.Sort(out)
	return out
}

func nameOnlyCount(store graph.Store, targetID string) int {
	node := store.GetNode(targetID)
	if node == nil {
		return 0
	}
	eng := query.NewEngine(store)
	sg := eng.FindUsages(targetID)
	return eng.FindNameOnlyCandidates(node, sg.Edges, query.QueryOptions{}).Total
}

func phpDeletionFixtureTree(helperPath, helperNS string, useHelper bool) map[string]string {
	tree := map[string]string{
		"App/Log/Logger.php":     "<?php\nnamespace App\\Log;\ninterface Logger { public function note(string $text): void; }\n",
		"App/Log/FileLogger.php": "<?php\nnamespace App\\Log;\nclass FileLogger implements Logger { public function note(string $text): void {} }\n",
		"App/Log/NullLogger.php": "<?php\nnamespace App\\Log;\nclass NullLogger implements Logger { public function note(string $text): void {} }\n",
		"App/Run/Quiet.php": `<?php
namespace App\Run;
use App\Log\Logger;
class Quiet {
    /** @var Logger */
    protected $log;
    public function run(): void { $this->log->note("x"); }
}
`,
	}
	if helperPath != "" {
		tree[helperPath] = fmt.Sprintf("<?php\nnamespace %s;\nclass Helper { public function tidy(string $text): string { return trim($text); } }\n", helperNS)
	}
	for i := range 2 {
		name := fmt.Sprintf("Runner%d", i)
		file := fmt.Sprintf("App/Run/%s.php", name)
		if useHelper {
			tree[file] = fmt.Sprintf(`<?php
namespace App\Run;
use App\Log\Logger;
use %s\Helper;
class %s {
    /** @var Logger */
    protected $log;
    private Helper $helper;
    public function __construct(Logger $log, Helper $helper) { $this->log = $log; $this->helper = $helper; }
    public function run(string $text): void { $this->log->note($this->helper->tidy($text)); }
}
`, helperNS, name)
		} else {
			tree[file] = fmt.Sprintf(`<?php
namespace App\Run;
use App\Log\Logger;
class %s {
    /** @var Logger */
    protected $log;
    public function __construct(Logger $log) { $this->log = $log; }
    public function run(string $text): void { $this->log->note($text); }
}
`, name)
		}
	}
	return tree
}

func goDeletionFixtureTree(mode string) map[string]string {
	tree := map[string]string{
		"go.mod":        "module example.com/shop\n\ngo 1.22\n",
		"store/keep.go": "package store\n\nfunc Keep() int { return 2 }\n",
	}
	switch mode {
	case "initial":
		tree["store/old.go"] = "package store\n\nfunc Old() int { return 1 }\n"
		tree["main.go"] = `package main

import (
	"fmt"
	"strings"

	"example.com/shop/store"
)

func main() {
	var b strings.Builder
	b.WriteString("x")
	fmt.Println(b.String(), store.Keep())
	fmt.Println(store.Old())
}
`
	case "deleted":
		tree["main.go"] = `package main

import (
	"fmt"
	"strings"

	"example.com/shop/store"
)

func main() {
	var b strings.Builder
	b.WriteString("x")
	fmt.Println(b.String(), store.Keep())
	fmt.Println(store.Keep())
}
`
	case "moved":
		tree["legacy/old.go"] = "package legacy\n\nfunc Old() int { return 1 }\n"
		tree["main.go"] = `package main

import (
	"fmt"
	"strings"

	"example.com/shop/legacy"
	"example.com/shop/store"
)

func main() {
	var b strings.Builder
	b.WriteString("x")
	fmt.Println(b.String(), store.Keep())
	fmt.Println(legacy.Old())
}
`
	default:
		panic("unknown mode: " + mode)
	}
	return tree
}

// TestDeletionImporterKeepsConfirmedLinksToUnchangedCode covers a file with one
// link into a deleted file and confirmed links into unchanged code, without
// editing the surviving caller.
func TestDeletionImporterKeepsConfirmedLinksToUnchangedCode(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")

	t.Run("php", func(t *testing.T) {
		builderIsolateGit(t)
		repo := builderTempDir(t, "php-single-delete")
		builderGit(t, repo, "init", "--initial-branch=main")
		builderWriteTree(t, repo, phpDeletionFixtureTree("App/Util/Helper.php", `App\Util`, true))

		store := builderOpenStore(t, "php-inc")
		idx := newPHPDeletionTestIndexer(t, store)
		_, err := idx.Index(repo)
		require.NoError(t, err)

		noteID := builderRepoPrefix + "/App/Log/Logger.php::Logger.note"
		require.Len(t, usageCallers(store, noteID), 3)

		require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
		_, err = idx.IncrementalReindexPaths(repo, []string{"App/Util/Helper.php"})
		require.NoError(t, err)

		clean := builderOpenStore(t, "php-clean")
		cleanIdx := newPHPDeletionTestIndexer(t, clean)
		_, err = cleanIdx.Index(repo)
		require.NoError(t, err)

		require.Equal(t, usageCallers(clean, noteID), usageCallers(store, noteID),
			"deleting Helper.php must not drop confirmed callers of Logger.note")
		require.Equal(t, 0, nameOnlyCount(store, noteID),
			"confirmed callers of Logger.note must not degrade to name_only_candidates")

		// Saving a surviving caller afterwards keeps its confirmed link too.
		_, err = idx.IncrementalReindexPaths(repo, []string{"App/Run/Runner0.php"})
		require.NoError(t, err)
		require.Equal(t, usageCallers(clean, noteID), usageCallers(store, noteID))
	})

	t.Run("go", func(t *testing.T) {
		builderIsolateGit(t)
		repo := builderTempDir(t, "go-single-delete")
		builderGit(t, repo, "init", "--initial-branch=main")
		builderWriteTree(t, repo, goDeletionFixtureTree("initial"))

		store := builderOpenStore(t, "go-inc")
		idx := newGoDeletionTestIndexer(t, store)
		_, err := idx.Index(repo)
		require.NoError(t, err)

		writeStringID := "ext::go:strings::Builder.WriteString"
		keepID := builderRepoPrefix + "/store/keep.go::Keep"
		wantWriteString := usageCallers(store, writeStringID)
		wantKeep := usageCallers(store, keepID)
		require.Equal(t, []string{builderRepoPrefix + "/main.go::main(lsp_resolved)"}, wantWriteString)
		require.Equal(t, []string{builderRepoPrefix + "/main.go::main(lsp_resolved)"}, wantKeep)

		require.NoError(t, os.Remove(filepath.Join(repo, "store/old.go")))
		_, err = idx.IncrementalReindexPaths(repo, []string{"store/old.go"})
		require.NoError(t, err)

		require.Equal(t, wantWriteString, usageCallers(store, writeStringID),
			"deleting store/old.go must keep main -> strings.Builder.WriteString")
		require.Equal(t, wantKeep, usageCallers(store, keepID),
			"deleting store/old.go must keep lsp_resolved on main -> store.Keep")
		require.Equal(t, 0, nameOnlyCount(store, writeStringID))
	})
}

func TestDeletionMoveAndBranchSwitchKeepCallersOfUnchangedCode(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")

	type batchOrder string
	const (
		orderBefore   batchOrder = "deletion_before"
		orderAfter    batchOrder = "deletion_after"
		orderTogether batchOrder = "together"
	)
	orders := []batchOrder{orderBefore, orderAfter, orderTogether}

	t.Run("php", func(t *testing.T) {
		noteID := builderRepoPrefix + "/App/Log/Logger.php::Logger.note"
		movedTidyID := builderRepoPrefix + "/App/Text/Helper.php::Helper.tidy"
		origTidyID := builderRepoPrefix + "/App/Util/Helper.php::Helper.tidy"

		// Build fresh whole-index expectations once per final tree shape.
		expectCallersForTree := func(name string, tree map[string]string, ids ...string) map[string][]string {
			builderIsolateGit(t)
			dir := builderTempDir(t, "php-clean-"+name)
			builderGit(t, dir, "init", "--initial-branch=main")
			builderWriteTree(t, dir, tree)
			clean := builderOpenStore(t, "php-clean-"+name)
			cleanIdx := newPHPDeletionTestIndexer(t, clean)
			_, err := cleanIdx.Index(dir)
			require.NoError(t, err)
			out := make(map[string][]string, len(ids))
			for _, id := range ids {
				out[id] = usageCallers(clean, id)
			}
			return out
		}

		initialTree := phpDeletionFixtureTree("App/Util/Helper.php", `App\Util`, true)
		deletedTree := phpDeletionFixtureTree("", "", false)
		movedTree := phpDeletionFixtureTree("App/Text/Helper.php", `App\Text`, true)

		wantDeleted := expectCallersForTree("deleted", deletedTree, noteID)
		wantMoved := expectCallersForTree("moved", movedTree, noteID, movedTidyID)
		wantInitial := expectCallersForTree("initial", initialTree, noteID, origTidyID)

		for _, order := range orders {
			t.Run("delete_"+string(order), func(t *testing.T) {
				builderIsolateGit(t)
				repo := builderTempDir(t, "php-del-"+string(order))
				builderGit(t, repo, "init", "--initial-branch=main")
				builderWriteTree(t, repo, initialTree)

				store := builderOpenStore(t, "php-del-"+string(order))
				idx := newPHPDeletionTestIndexer(t, store)
				_, err := idx.Index(repo)
				require.NoError(t, err)

				runners := []string{"App/Run/Runner0.php", "App/Run/Runner1.php"}
				switch order {
				case orderBefore:
					require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
					_, err = idx.IncrementalReindexPaths(repo, []string{"App/Util/Helper.php"})
					require.NoError(t, err)
					for _, r := range runners {
						builderWriteFile(t, repo, r, deletedTree[r])
					}
					_, err = idx.IncrementalReindexPaths(repo, runners)
					require.NoError(t, err)
				case orderAfter:
					for _, r := range runners {
						builderWriteFile(t, repo, r, deletedTree[r])
					}
					_, err = idx.IncrementalReindexPaths(repo, runners)
					require.NoError(t, err)
					require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
					_, err = idx.IncrementalReindexPaths(repo, []string{"App/Util/Helper.php"})
					require.NoError(t, err)
				case orderTogether:
					builderWriteTree(t, repo, deletedTree)
					_, err = idx.IncrementalReindexPaths(repo, append([]string{"App/Util/Helper.php"}, runners...))
					require.NoError(t, err)
				}

				require.Equal(t, wantDeleted[noteID], usageCallers(store, noteID))
				require.Equal(t, 0, nameOnlyCount(store, noteID))
			})

			t.Run("move_"+string(order), func(t *testing.T) {
				builderIsolateGit(t)
				repo := builderTempDir(t, "php-mv-"+string(order))
				builderGit(t, repo, "init", "--initial-branch=main")
				builderWriteTree(t, repo, initialTree)
				builderGit(t, repo, "add", ".")
				builderGit(t, repo, "commit", "-q", "-m", "initial")

				store := builderOpenStore(t, "php-mv-"+string(order))
				idx := newPHPDeletionTestIndexer(t, store)
				_, err := idx.Index(repo)
				require.NoError(t, err)

				require.NoError(t, os.MkdirAll(filepath.Join(repo, "App/Text"), 0o755))
				builderGit(t, repo, "mv", "App/Util/Helper.php", "App/Text/Helper.php")
				updated := []string{"App/Text/Helper.php", "App/Run/Runner0.php", "App/Run/Runner1.php"}
				switch order {
				case orderBefore:
					builderWriteFile(t, repo, "App/Text/Helper.php", movedTree["App/Text/Helper.php"])
					_, err = idx.IncrementalReindexPaths(repo, []string{"App/Util/Helper.php"})
					require.NoError(t, err)
					for _, r := range []string{"App/Run/Runner0.php", "App/Run/Runner1.php"} {
						builderWriteFile(t, repo, r, movedTree[r])
					}
					_, err = idx.IncrementalReindexPaths(repo, updated)
					require.NoError(t, err)
				case orderAfter:
					for _, p := range updated {
						builderWriteFile(t, repo, p, movedTree[p])
					}
					_, err = idx.IncrementalReindexPaths(repo, updated)
					require.NoError(t, err)
					_, err = idx.IncrementalReindexPaths(repo, []string{"App/Util/Helper.php"})
					require.NoError(t, err)
				case orderTogether:
					for _, p := range updated {
						builderWriteFile(t, repo, p, movedTree[p])
					}
					_, err = idx.IncrementalReindexPaths(repo, append([]string{"App/Util/Helper.php"}, updated...))
					require.NoError(t, err)
				}

				require.Equal(t, wantMoved[noteID], usageCallers(store, noteID))
				require.Equal(t, 0, nameOnlyCount(store, noteID))
				require.Equal(t, wantMoved[movedTidyID], usageCallers(store, movedTidyID))
			})
		}

		t.Run("branch_switch_and_back", func(t *testing.T) {
			builderIsolateGit(t)
			repo := builderTempDir(t, "php-branch")
			builderGit(t, repo, "init", "--initial-branch=main")
			builderWriteTree(t, repo, initialTree)
			builderGit(t, repo, "add", ".")
			builderGit(t, repo, "commit", "-q", "-m", "main")

			builderGit(t, repo, "checkout", "-q", "-b", "moved")
			require.NoError(t, os.MkdirAll(filepath.Join(repo, "App/Text"), 0o755))
			builderGit(t, repo, "mv", "App/Util/Helper.php", "App/Text/Helper.php")
			for _, p := range []string{"App/Text/Helper.php", "App/Run/Runner0.php", "App/Run/Runner1.php"} {
				builderWriteFile(t, repo, p, movedTree[p])
			}
			builderGit(t, repo, "add", "-A")
			builderGit(t, repo, "commit", "-q", "-m", "move Helper")
			builderGit(t, repo, "checkout", "-q", "main")

			store := builderOpenStore(t, "php-branch")
			idx := newPHPDeletionTestIndexer(t, store)
			_, err := idx.Index(repo)
			require.NoError(t, err)

			gw, err := NewGitWatcher(repo, idx, zap.NewNop())
			require.NoError(t, err)
			gw.debounce = 30 * time.Millisecond
			drained := make(chan int, 1)
			gw.drained = func(n int) {
				select {
				case drained <- n:
				default:
				}
			}
			require.NoError(t, gw.Start())
			t.Cleanup(func() { _ = gw.Stop() })

			builderGit(t, repo, "checkout", "-q", "moved")
			select {
			case <-drained:
			case <-time.After(5 * time.Second):
				t.Fatal("git watcher timed out on checkout moved")
			}
			require.Equal(t, wantMoved[noteID], usageCallers(store, noteID))
			require.Equal(t, 0, nameOnlyCount(store, noteID))
			require.Equal(t, wantMoved[movedTidyID], usageCallers(store, movedTidyID))

			builderGit(t, repo, "checkout", "-q", "main")
			select {
			case <-drained:
			case <-time.After(5 * time.Second):
				t.Fatal("git watcher timed out on checkout main")
			}
			require.Equal(t, wantInitial[noteID], usageCallers(store, noteID))
			require.Equal(t, 0, nameOnlyCount(store, noteID))
			require.Equal(t, wantInitial[origTidyID], usageCallers(store, origTidyID))
		})
	})

	t.Run("go", func(t *testing.T) {
		writeStringID := "ext::go:strings::Builder.WriteString"
		keepID := builderRepoPrefix + "/store/keep.go::Keep"
		movedOldID := builderRepoPrefix + "/legacy/old.go::Old"
		origOldID := builderRepoPrefix + "/store/old.go::Old"

		expectCallersForTree := func(name string, tree map[string]string, ids ...string) map[string][]string {
			builderIsolateGit(t)
			dir := builderTempDir(t, "go-clean-"+name)
			builderGit(t, dir, "init", "--initial-branch=main")
			builderWriteTree(t, dir, tree)
			clean := builderOpenStore(t, "go-clean-"+name)
			cleanIdx := newGoDeletionTestIndexer(t, clean)
			_, err := cleanIdx.Index(dir)
			require.NoError(t, err)
			out := make(map[string][]string, len(ids))
			for _, id := range ids {
				out[id] = usageCallers(clean, id)
			}
			return out
		}

		initialTree := goDeletionFixtureTree("initial")
		deletedTree := goDeletionFixtureTree("deleted")
		movedTree := goDeletionFixtureTree("moved")

		wantDeleted := expectCallersForTree("deleted", deletedTree, writeStringID, keepID)
		wantMoved := expectCallersForTree("moved", movedTree, writeStringID, keepID, movedOldID)
		wantInitial := expectCallersForTree("initial", initialTree, writeStringID, keepID, origOldID)

		// On a clean type-checked index, WriteString and Keep are lsp_resolved,
		// while incremental re-resolution of the new legacy.Old call resolves by AST;
		// compare caller identity on movedOldID and full caller+origin on unchanged targets.
		stripOrigin := func(callers []string) []string {
			out := make([]string, len(callers))
			for i, c := range callers {
				out[i], _, _ = strings.Cut(c, "(")
			}
			return out
		}

		for _, order := range orders {
			t.Run("delete_"+string(order), func(t *testing.T) {
				builderIsolateGit(t)
				repo := builderTempDir(t, "go-del-"+string(order))
				builderGit(t, repo, "init", "--initial-branch=main")
				builderWriteTree(t, repo, initialTree)

				store := builderOpenStore(t, "go-del-"+string(order))
				idx := newGoDeletionTestIndexer(t, store)
				_, err := idx.Index(repo)
				require.NoError(t, err)

				switch order {
				case orderBefore:
					require.NoError(t, os.Remove(filepath.Join(repo, "store/old.go")))
					_, err = idx.IncrementalReindexPaths(repo, []string{"store/old.go"})
					require.NoError(t, err)
					builderWriteFile(t, repo, "main.go", deletedTree["main.go"])
					_, err = idx.IncrementalReindexPaths(repo, []string{"main.go"})
					require.NoError(t, err)
				case orderAfter:
					builderWriteFile(t, repo, "main.go", deletedTree["main.go"])
					_, err = idx.IncrementalReindexPaths(repo, []string{"main.go"})
					require.NoError(t, err)
					require.NoError(t, os.Remove(filepath.Join(repo, "store/old.go")))
					_, err = idx.IncrementalReindexPaths(repo, []string{"store/old.go"})
					require.NoError(t, err)
				case orderTogether:
					builderWriteTree(t, repo, deletedTree)
					_, err = idx.IncrementalReindexPaths(repo, []string{"store/old.go", "main.go"})
					require.NoError(t, err)
				}

				require.Equal(t, wantDeleted[writeStringID], usageCallers(store, writeStringID))
				require.Equal(t, wantDeleted[keepID], usageCallers(store, keepID))
				require.Equal(t, 0, nameOnlyCount(store, writeStringID))
			})

			t.Run("move_"+string(order), func(t *testing.T) {
				builderIsolateGit(t)
				repo := builderTempDir(t, "go-mv-"+string(order))
				builderGit(t, repo, "init", "--initial-branch=main")
				builderWriteTree(t, repo, initialTree)
				builderGit(t, repo, "add", ".")
				builderGit(t, repo, "commit", "-q", "-m", "initial")

				store := builderOpenStore(t, "go-mv-"+string(order))
				idx := newGoDeletionTestIndexer(t, store)
				_, err := idx.Index(repo)
				require.NoError(t, err)

				require.NoError(t, os.MkdirAll(filepath.Join(repo, "legacy"), 0o755))
				builderGit(t, repo, "mv", "store/old.go", "legacy/old.go")
				switch order {
				case orderBefore:
					builderWriteFile(t, repo, "legacy/old.go", movedTree["legacy/old.go"])
					_, err = idx.IncrementalReindexPaths(repo, []string{"store/old.go"})
					require.NoError(t, err)
					builderWriteFile(t, repo, "main.go", movedTree["main.go"])
					_, err = idx.IncrementalReindexPaths(repo, []string{"legacy/old.go", "main.go"})
					require.NoError(t, err)
				case orderAfter:
					builderWriteFile(t, repo, "legacy/old.go", movedTree["legacy/old.go"])
					builderWriteFile(t, repo, "main.go", movedTree["main.go"])
					_, err = idx.IncrementalReindexPaths(repo, []string{"legacy/old.go", "main.go"})
					require.NoError(t, err)
					_, err = idx.IncrementalReindexPaths(repo, []string{"store/old.go"})
					require.NoError(t, err)
				case orderTogether:
					builderWriteFile(t, repo, "legacy/old.go", movedTree["legacy/old.go"])
					builderWriteFile(t, repo, "main.go", movedTree["main.go"])
					_, err = idx.IncrementalReindexPaths(repo, []string{"store/old.go", "legacy/old.go", "main.go"})
					require.NoError(t, err)
				}

				require.Equal(t, wantMoved[writeStringID], usageCallers(store, writeStringID))
				require.Equal(t, wantMoved[keepID], usageCallers(store, keepID))
				require.Equal(t, stripOrigin(wantMoved[movedOldID]), stripOrigin(usageCallers(store, movedOldID)))
			})
		}

		t.Run("branch_switch_and_back", func(t *testing.T) {
			builderIsolateGit(t)
			repo := builderTempDir(t, "go-branch")
			builderGit(t, repo, "init", "--initial-branch=main")
			builderWriteTree(t, repo, initialTree)
			builderGit(t, repo, "add", ".")
			builderGit(t, repo, "commit", "-q", "-m", "main")

			builderGit(t, repo, "checkout", "-q", "-b", "moved")
			require.NoError(t, os.MkdirAll(filepath.Join(repo, "legacy"), 0o755))
			builderGit(t, repo, "mv", "store/old.go", "legacy/old.go")
			builderWriteFile(t, repo, "legacy/old.go", movedTree["legacy/old.go"])
			builderWriteFile(t, repo, "main.go", movedTree["main.go"])
			builderGit(t, repo, "add", "-A")
			builderGit(t, repo, "commit", "-q", "-m", "move old to legacy")
			builderGit(t, repo, "checkout", "-q", "main")

			store := builderOpenStore(t, "go-branch")
			idx := newGoDeletionTestIndexer(t, store)
			_, err := idx.Index(repo)
			require.NoError(t, err)

			gw, err := NewGitWatcher(repo, idx, zap.NewNop())
			require.NoError(t, err)
			gw.debounce = 30 * time.Millisecond
			drained := make(chan int, 1)
			gw.drained = func(n int) {
				select {
				case drained <- n:
				default:
				}
			}
			require.NoError(t, gw.Start())
			t.Cleanup(func() { _ = gw.Stop() })

			builderGit(t, repo, "checkout", "-q", "moved")
			select {
			case <-drained:
			case <-time.After(5 * time.Second):
				t.Fatal("git watcher timed out on checkout moved")
			}
			require.Equal(t, wantMoved[writeStringID], usageCallers(store, writeStringID))
			require.Equal(t, wantMoved[keepID], usageCallers(store, keepID))
			require.Equal(t, stripOrigin(wantMoved[movedOldID]), stripOrigin(usageCallers(store, movedOldID)))

			builderGit(t, repo, "checkout", "-q", "main")
			select {
			case <-drained:
			case <-time.After(5 * time.Second):
				t.Fatal("git watcher timed out on checkout main")
			}
			require.Equal(t, wantInitial[writeStringID], usageCallers(store, writeStringID))
			require.Equal(t, wantInitial[keepID], usageCallers(store, keepID))
			require.Equal(t, stripOrigin(wantInitial[origOldID]), stripOrigin(usageCallers(store, origOldID)))
		})
	})
}

func freshPHPCallers(t *testing.T, repo, storeName string, ids ...string) map[string][]string {
	t.Helper()
	clean := builderOpenStore(t, storeName)
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err := cleanIdx.Index(repo)
	require.NoError(t, err)
	out := make(map[string][]string, len(ids))
	for _, id := range ids {
		out[id] = usageCallers(clean, id)
	}
	return out
}

func callEdgesOnLine(store graph.Store, from string, line int) []string {
	var out []string
	for _, edge := range store.GetOutEdges(from) {
		if edge != nil && edge.Kind == graph.EdgeCalls && edge.Line == line {
			out = append(out, edge.To+" "+string(edge.Origin))
		}
	}
	slices.Sort(out)
	return out
}

func sourceLineNumber(t *testing.T, repo, rel, needle string) int {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(repo, rel))
	require.NoError(t, err)
	for i, line := range strings.Split(string(body), "\n") {
		if strings.Contains(line, needle) {
			return i + 1
		}
	}
	t.Fatalf("%s does not contain %q", rel, needle)
	return 0
}

// TestDeletionImporterPoisonsSharedReuseKey guards the eviction-order hazard:
// helper->note and log->note share a reuse key, so deleting Helper.php poisons
// it. The importer is unchanged, so log->note can keep its link through its
// line. The result is compared with a fresh index of the same tree.
func TestDeletionImporterPoisonsSharedReuseKey(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-shared-key")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, map[string]string{
		"App/Log/Logger.php":     "<?php\nnamespace App\\Log;\ninterface Logger { public function note(string $text): void; public function flush(): void; }\n",
		"App/Log/FileLogger.php": "<?php\nnamespace App\\Log;\nclass FileLogger implements Logger { public function note(string $text): void {} public function flush(): void {} }\n",
		"App/Log/NullLogger.php": "<?php\nnamespace App\\Log;\nclass NullLogger implements Logger { public function note(string $text): void {} public function flush(): void {} }\n",
		"App/Util/Helper.php":    "<?php\nnamespace App\\Util;\nclass Helper { public function note(string $text): string { return trim($text); } }\n",
		"App/Run/Runner.php": `<?php
namespace App\Run;
use App\Log\Logger;
use App\Util\Helper;
class Runner {
    /** @var Logger */
    protected $log;
    /** @var Helper */
    private $helper;
    public function __construct(Logger $log, Helper $helper) { $this->log = $log; $this->helper = $helper; }
    public function run(string $text): void {
        $clean = $this->helper->note($text);
        $this->log->note($clean);
        $this->log->flush();
    }
    public function finish(): void {
        $this->log->note("done");
    }
}
`,
	})

	store := builderOpenStore(t, "php-shared")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	runID := builderRepoPrefix + "/App/Run/Runner.php::Runner.run"
	finishID := builderRepoPrefix + "/App/Run/Runner.php::Runner.finish"
	noteID := builderRepoPrefix + "/App/Log/Logger.php::Logger.note"
	flushID := builderRepoPrefix + "/App/Log/Logger.php::Logger.flush"
	helperNoteID := builderRepoPrefix + "/App/Util/Helper.php::Helper.note"
	require.Equal(t, []string{finishID + "(ast_resolved)", runID + "(ast_resolved)"}, usageCallers(store, noteID))
	require.Equal(t, []string{runID + "(ast_resolved)"}, usageCallers(store, flushID))
	require.NotEmpty(t, usageCallers(store, helperNoteID))

	require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"App/Util/Helper.php"})
	require.NoError(t, err)

	want := freshPHPCallers(t, repo, "php-shared-clean", noteID, flushID)
	require.Equal(t, want[noteID], usageCallers(store, noteID),
		"after Helper.php is deleted, Runner.run keeps the unchanged $this->log->note link a fresh index still records")
	require.Equal(t, want[flushID], usageCallers(store, flushID))
	require.Contains(t, usageCallers(store, noteID), finishID+"(ast_resolved)")
	require.Empty(t, usageCallers(store, helperNoteID))

	// Shifting lines in the same batch as a deletion must also refuse to carry
	// the surviving Logger::note target onto a remaining call of the same shape.
	repoShift := builderTempDir(t, "php-shared-key-shift")
	builderGit(t, repoShift, "init", "--initial-branch=main")
	builderWriteTree(t, repoShift, map[string]string{
		"App/Log/Logger.php":     "<?php\nnamespace App\\Log;\ninterface Logger { public function note(string $text): void; }\n",
		"App/Log/FileLogger.php": "<?php\nnamespace App\\Log;\nclass FileLogger implements Logger { public function note(string $text): void {} }\n",
		"App/Log/NullLogger.php": "<?php\nnamespace App\\Log;\nclass NullLogger implements Logger { public function note(string $text): void {} }\n",
		"App/Util/Helper.php":    "<?php\nnamespace App\\Util;\nclass Helper { public function note(string $text): string { return trim($text); } }\n",
		"App/Run/Runner.php": `<?php
namespace App\Run;
use App\Log\Logger;
use App\Util\Helper;
class Runner {
    /** @var Logger */
    protected $log;
    /** @var Helper */
    private $helper;
    public function __construct(Logger $log, Helper $helper) { $this->log = $log; $this->helper = $helper; }
    public function run(string $text): void {
        $clean = $this->helper->note($text);
        $this->log->note($clean);
    }
}
`,
	})
	storeShift := builderOpenStore(t, "php-shared-shift")
	idxShift := newPHPDeletionTestIndexer(t, storeShift)
	_, err = idxShift.Index(repoShift)
	require.NoError(t, err)

	require.NoError(t, os.Remove(filepath.Join(repoShift, "App/Util/Helper.php")))
	// Remove log->note and insert a line above helper->note so helper->note
	// lands on the exact relative line where log->note sat prior to the edit.
	builderWriteFile(t, repoShift, "App/Run/Runner.php", `<?php
namespace App\Run;
use App\Log\Logger;
use App\Util\Helper;
class Runner {
    /** @var Logger */
    protected $log;
    /** @var Helper */
    private $helper;
    public function __construct(Logger $log, Helper $helper) { $this->log = $log; $this->helper = $helper; }
    public function run(string $text): void {
        $prefix = trim($text);
        $this->helper->note($prefix);
    }
}
`)
	_, err = idxShift.IncrementalReindexPaths(repoShift, []string{"App/Util/Helper.php", "App/Run/Runner.php"})
	require.NoError(t, err)

	wantShift := freshPHPCallers(t, repoShift, "php-shared-shift-clean", noteID)
	require.Equal(t, wantShift[noteID], usageCallers(storeShift, noteID),
		"when lines shift in the deletion batch, the remaining helper->note call must match a fresh index rather than inherit the old log->note bind")
	for _, edge := range storeShift.GetOutEdges(runID) {
		if edge.Kind == graph.EdgeCalls && edge.To == noteID {
			require.NotEqual(t, graph.OriginASTResolved, edge.Origin,
				"a shifted helper->note call must not keep the confirmed Logger::note bind from the line it landed on")
		}
	}
}

// TestDeletionImporterPoisonsCallResolvedThroughDeletedType covers a call whose
// target survives but was resolved through a type declared in the deleted file.
func TestDeletionImporterPoisonsCallResolvedThroughDeletedType(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")

	t.Run("php", func(t *testing.T) {
		builderIsolateGit(t)
		repo := builderTempDir(t, "php-deleted-type")
		builderGit(t, repo, "init", "--initial-branch=main")
		builderWriteTree(t, repo, map[string]string{
			"App/Log/Logger.php": "<?php\nnamespace App\\Log;\ninterface Logger { public function note(string $text): void; }\n",
			"App/Log/Child.php":  "<?php\nnamespace App\\Log;\ninterface Child extends Logger {}\n",
			"App/Run/Runner.php": `<?php
namespace App\Run;
use App\Log\Child;
class Runner {
    /** @var Child */
    protected $log;
    public function run(string $text): void { $this->log->note($text); }
}
`,
		})
		store := builderOpenStore(t, "php-deleted-type")
		idx := newPHPDeletionTestIndexer(t, store)
		_, err := idx.Index(repo)
		require.NoError(t, err)

		noteID := builderRepoPrefix + "/App/Log/Logger.php::Logger.note"
		require.NotEmpty(t, usageCallers(store, noteID))

		require.NoError(t, os.Remove(filepath.Join(repo, "App/Log/Child.php")))
		_, err = idx.IncrementalReindexPaths(repo, []string{"App/Log/Child.php"})
		require.NoError(t, err)

		want := freshPHPCallers(t, repo, "php-deleted-type-clean", noteID)
		require.Equal(t, want[noteID], usageCallers(store, noteID),
			"deleting Child.php must not keep the Logger::note bind that was resolved through Child")
	})

	t.Run("go", func(t *testing.T) {
		builderIsolateGit(t)
		repo := builderTempDir(t, "go-deleted-alias")
		builderGit(t, repo, "init", "--initial-branch=main")
		builderWriteTree(t, repo, map[string]string{
			"go.mod":          "module example.com/shop\n\ngo 1.22\n",
			"store/logger.go": "package store\n\ntype Logger struct{}\n\nfunc (Logger) Note() {}\n",
			"store/alias.go":  "package store\n\ntype Child = Logger\n",
			"main.go": `package main

import "example.com/shop/store"

func main() {
	var c store.Child
	c.Note()
}
`,
		})
		store := builderOpenStore(t, "go-deleted-alias")
		idx := newGoDeletionTestIndexer(t, store)
		_, err := idx.Index(repo)
		require.NoError(t, err)

		noteID := builderRepoPrefix + "/store/logger.go::Logger.Note"
		require.Equal(t, []string{builderRepoPrefix + "/main.go::main(lsp_resolved)"}, usageCallers(store, noteID))

		require.NoError(t, os.Remove(filepath.Join(repo, "store/alias.go")))
		_, err = idx.IncrementalReindexPaths(repo, []string{"store/alias.go"})
		require.NoError(t, err)

		clean := builderOpenStore(t, "go-deleted-alias-clean")
		cleanIdx := newGoDeletionTestIndexer(t, clean)
		_, err = cleanIdx.Index(repo)
		require.NoError(t, err)
		require.Equal(t, usageCallers(clean, noteID), usageCallers(store, noteID),
			"deleting the Child alias must not keep the lsp_resolved Logger.Note bind")
	})
}

// TestDeletionImporterKeepsSameLineFanoutWhenMethodRepeats covers one line with
// two calls of the same method, one confirmed and one not. The unconfirmed
// call's fan-out must still be re-resolved, including speculative edges.
func TestDeletionImporterKeepsSameLineFanoutWhenMethodRepeats(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-same-line-note")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, map[string]string{
		"App/Log/Logger.php":     "<?php\nnamespace App\\Log;\ninterface Logger { public function note(string $text): void; public function flush(): void; }\n",
		"App/Log/FileLogger.php": "<?php\nnamespace App\\Log;\nclass FileLogger implements Logger { public function note(string $text): void {} public function flush(): void {} }\n",
		"App/Log/NullLogger.php": "<?php\nnamespace App\\Log;\nclass NullLogger implements Logger { public function note(string $text): void {} public function flush(): void {} }\n",
		"App/Util/Helper.php":    "<?php\nnamespace App\\Util;\nclass Helper { public function tidy(string $text): string { return trim($text); } }\n",
		"App/Run/Runner.php": `<?php
namespace App\Run;
use App\Log\Logger;
use App\Util\Helper;
class Runner {
    /** @var Logger */
    protected $log;
    protected $other;
    private Helper $helper;
    public function __construct(Logger $log, Helper $helper) { $this->log = $log; $this->helper = $helper; }
    public function run(): void {
        $this->log->note($this->other->note("x"));
        $this->log->flush();
        $this->helper->tidy("x");
    }
}
`,
	})
	store := builderOpenStore(t, "php-same-line")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"App/Util/Helper.php"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "php-same-line-clean")
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)

	runID := builderRepoPrefix + "/App/Run/Runner.php::Runner.run"
	line := sourceLineNumber(t, repo, "App/Run/Runner.php", `$this->log->note($this->other->note("x"));`)
	require.Equal(t, callEdgesOnLine(clean, runID, line), callEdgesOnLine(store, runID, line),
		"a line with two note calls must keep the same edges, speculative fan-out included, as a fresh index")
}

// TestDeletionImporterRestoresInterfaceCallFanout covers a confirmed
// interface call whose override siblings a fresh index still records.
// Re-reading the importer must not keep only the bound interface method.
func TestDeletionImporterRestoresInterfaceCallFanout(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-interface-fanout")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, map[string]string{
		"App/Log/Logger.php":     "<?php\nnamespace App\\Log;\ninterface Logger { public function flush(): void; }\n",
		"App/Log/FileLogger.php": "<?php\nnamespace App\\Log;\nclass FileLogger implements Logger { public function flush(): void {} }\n",
		"App/Log/NullLogger.php": "<?php\nnamespace App\\Log;\nclass NullLogger implements Logger { public function flush(): void {} }\n",
		"App/Util/Helper.php":    "<?php\nnamespace App\\Util;\nclass Helper { public function tidy(string $text): string { return trim($text); } }\n",
		"App/Run/Runner.php": `<?php
namespace App\Run;
use App\Log\Logger;
use App\Util\Helper;
class Runner {
    /** @var Logger */
    protected $log;
    private Helper $helper;
    public function __construct(Logger $log, Helper $helper) { $this->log = $log; $this->helper = $helper; }
    public function run(): void {
        $this->log->flush();
        $this->helper->tidy("x");
    }
}
`,
	})
	store := builderOpenStore(t, "php-interface-fanout")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"App/Util/Helper.php"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "php-interface-fanout-clean")
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)

	runID := builderRepoPrefix + "/App/Run/Runner.php::Runner.run"
	line := sourceLineNumber(t, repo, "App/Run/Runner.php", `$this->log->flush();`)
	require.Equal(t, callEdgesOnLine(clean, runID, line), callEdgesOnLine(store, runID, line),
		"a confirmed interface call must keep the same override edges a fresh index records")
}

func phpSameLineNoteTree(runner string) map[string]string {
	return map[string]string{
		"App/Log/Logger.php":     "<?php\nnamespace App\\Log;\ninterface Logger { public function note(string $text): void; public function flush(): void; }\n",
		"App/Log/FileLogger.php": "<?php\nnamespace App\\Log;\nclass FileLogger implements Logger { public function note(string $text): void {} public function flush(): void {} }\n",
		"App/Log/NullLogger.php": "<?php\nnamespace App\\Log;\nclass NullLogger implements Logger { public function note(string $text): void {} public function flush(): void {} }\n",
		"App/Util/Helper.php":    "<?php\nnamespace App\\Util;\nclass Helper { public function tidy(string $text): string { return trim($text); } }\n",
		"App/Run/Runner.php":     runner,
	}
}

const phpCommentShiftRunner = `<?php
namespace App\Run;
use App\Log\Logger;
use App\Util\Helper;
class Runner {
    /** @var Logger */
    protected $log;
    protected $other;
    private Helper $helper;
    public function __construct(Logger $log, Helper $helper) { $this->log = $log; $this->helper = $helper; }
    public function run(): void {
        $this->log->note("a");
        $this->log->note($this->other->note("x"));
        $this->log->flush();
        $this->helper->tidy("x");
    }
}
`

// TestDeletionImporterCommentShiftKeepsSameLineFanout inserts a blank line
// above a single note call and the two-call line under it. A `//` comment
// changes the semantic fingerprint, so it never reaches the line guard. A
// blank line keeps that fingerprint and moves the metadata fingerprint. Prior
// line numbers must not be read against the new source: the stale line of the
// two-call site then holds exactly one note call.
func TestDeletionImporterCommentShiftKeepsSameLineFanout(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-comment-shift")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, phpSameLineNoteTree(phpCommentShiftRunner))

	store := builderOpenStore(t, "php-comment-shift")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	shifted := strings.Replace(phpCommentShiftRunner, "        $this->log->note(\"a\");\n", "\n        $this->log->note(\"a\");\n", 1)
	require.NotEqual(t, phpCommentShiftRunner, shifted)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "App/Run/Runner.php"), []byte(shifted), 0o644))
	require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"App/Run/Runner.php", "App/Util/Helper.php"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "php-comment-shift-clean")
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)

	runID := builderRepoPrefix + "/App/Run/Runner.php::Runner.run"
	line := sourceLineNumber(t, repo, "App/Run/Runner.php", `$this->log->note($this->other->note("x"));`)
	require.Equal(t, callEdgesOnLine(clean, runID, line), callEdgesOnLine(store, runID, line),
		"a blank line inserted above two note calls must keep the fresh index edges on the shifted line")
}

// TestDeletionImporterDeferredCatchupKeepsConfirmedLinks drives the watcher
// receipt path, which defers resolution and dispatches PHP override fan-out
// in the catch-up.
func TestDeletionImporterDeferredCatchupKeepsConfirmedLinks(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-deferred-delete")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, phpDeletionFixtureTree("App/Util/Helper.php", `App\Util`, true))

	store := builderOpenStore(t, "php-deferred")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
	_, err = idx.incrementalWatcherPaths(repo, []string{"App/Util/Helper.php"}, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)

	clean := builderOpenStore(t, "php-deferred-clean")
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)

	noteID := builderRepoPrefix + "/App/Log/Logger.php::Logger.note"
	require.Equal(t, usageCallers(clean, noteID), usageCallers(store, noteID),
		"deferred catch-up must keep confirmed Logger.note callers after Helper.php is deleted")
}

// TestDeletionImporterSingleFileFallbackKeepsConfirmedLink reparses one
// deletion importer through the single-file fallback.
func TestDeletionImporterSingleFileFallbackKeepsConfirmedLink(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-fallback-delete")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, phpDeletionFixtureTree("App/Util/Helper.php", `App\Util`, true))

	store := builderOpenStore(t, "php-fallback")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	importers, keys, lines := idx.deletionImporterFiles([]string{"App/Util/Helper.php"}, nil)
	require.NotEmpty(t, importers)
	idx.deletionImporterKeys = keys
	idx.deletionImporterLines = lines
	idx.phpDeletionDispatchOnce = true
	t.Cleanup(func() {
		idx.deletionImporterKeys, idx.deletionImporterLines = nil, nil
		idx.phpDeletionDispatchOnce = false
		idx.phpDeletionDispatchFiles = nil
	})

	helper := filepath.Join(repo, "App/Util/Helper.php")
	require.NoError(t, os.Remove(helper))
	removed, _ := idx.EvictFile(helper)
	require.NotZero(t, removed)

	runner := filepath.Join(repo, "App/Run/Runner0.php")
	// As in a batch, which reads this file for no other reason.
	idx.forcedReparse = map[string]struct{}{runner: {}}
	t.Cleanup(func() { idx.forcedReparse = nil })
	graphPath := idx.prefixPath("App/Run/Runner0.php")
	prior := idx.graph.GetFileNodes(graphPath)
	plan := DerivedInvalidationPlan{}
	require.NoError(t, idx.reindexIncrementalFallback(incrementalFallback{
		filePath:    runner,
		graphPath:   graphPath,
		priorNodes:  prior,
		storedGraph: storedExtractionGraphFingerprints(prior),
	}, nil, &plan))
	idx.finishPHPDeletionDispatch()

	clean := builderOpenStore(t, "php-fallback-clean")
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)

	runID := builderRepoPrefix + "/App/Run/Runner0.php::Runner0.run"
	line := sourceLineNumber(t, repo, "App/Run/Runner0.php", `$this->log->note(`)
	require.Equal(t, callEdgesOnLine(clean, runID, line), callEdgesOnLine(store, runID, line),
		"single-file fallback must keep the fresh index edges of the surviving note call")
}

// TestPHPSaveWithoutDeletionKeepsConfirmedLinks saves a PHP caller when no
// file was deleted.
func TestPHPSaveWithoutDeletionKeepsConfirmedLinks(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-save-no-delete")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, phpDeletionFixtureTree("App/Util/Helper.php", `App\Util`, true))

	store := builderOpenStore(t, "php-save")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	noteID := builderRepoPrefix + "/App/Log/Logger.php::Logger.note"
	before := usageCallers(store, noteID)
	require.NotEmpty(t, before)

	path := filepath.Join(repo, "App/Run/Runner0.php")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append([]byte("// saved\n"), body...), 0o644))
	_, err = idx.IncrementalReindexPaths(repo, []string{"App/Run/Runner0.php"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "php-save-clean")
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)
	require.Equal(t, usageCallers(clean, noteID), usageCallers(store, noteID),
		"a PHP save with no deletion must keep confirmed Logger.note callers")
}

func newTSDeletionTestIndexer(t *testing.T, store graph.Store) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	mgr.RegisterProvider(tstypes.NewProvider(tstypes.TypeScriptSpec(), zap.NewNop()))
	t.Cleanup(func() { _ = mgr.Close() })

	idx := New(store, reg, config.Default().Index, zap.NewNop())
	t.Cleanup(func() { idx.Close() })
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	idx.SetSemanticManager(mgr)
	return idx
}

// TestDeletionImporterKeepsUnrelatedTypeScriptCall deletes one TypeScript
// module and checks that a surviving confirmed call still matches a fresh index.
func TestDeletionImporterKeepsUnrelatedTypeScriptCall(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "ts-single-delete")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, map[string]string{
		"keep.ts":   "export function keep(text: string): string { return text; }\n",
		"helper.ts": "export function tidy(text: string): string { return text.trim(); }\n",
		"main.ts": `import { keep } from "./keep";
import { tidy } from "./helper";
export function run(text: string): string {
  return keep(tidy(text));
}
`,
	})

	store := builderOpenStore(t, "ts-inc")
	idx := newTSDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	keepID := builderRepoPrefix + "/keep.ts::keep"
	runID := builderRepoPrefix + "/main.ts::run"
	before := callEdgeProvenance(store, runID, keepID)
	require.NotEmpty(t, before)

	require.NoError(t, os.Remove(filepath.Join(repo, "helper.ts")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"helper.ts"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "ts-clean")
	cleanIdx := newTSDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)
	require.Equal(t, usageCallers(clean, keepID), usageCallers(store, keepID),
		"deleting helper.ts must keep the surviving call to keep")
	require.Equal(t, callEdgeProvenance(clean, runID, keepID), callEdgeProvenance(store, runID, keepID),
		"deleting helper.ts must keep the surviving keep call's origin and confidence")
	require.Equal(t, before, callEdgeProvenance(store, runID, keepID))
}

func newRustDeletionTestIndexer(t *testing.T, store graph.Store) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	reg.Register(languages.NewRustExtractor())
	mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	mgr.RegisterProvider(tstypes.NewProvider(tstypes.RustSpec(), zap.NewNop()))
	t.Cleanup(func() { _ = mgr.Close() })

	idx := New(store, reg, config.Default().Index, zap.NewNop())
	t.Cleanup(func() { idx.Close() })
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	idx.SetSemanticManager(mgr)
	return idx
}

func rustDeletionFixtureTree() map[string]string {
	main := `use core_kit::layout::Layout;

struct App {
    tab: Tab,
}

#[derive(Clone, Copy)]
enum Tab {
    One,
    Two,
}

impl App {
    fn step(&mut self) {
        self.tab = self.tab.following();
    }

    fn draw(&self) {
        let _ = Layout::plain();
    }
}

impl Tab {
    fn following(self) -> Self {
        Tab::Two
    }
}

fn main() {
    let mut app = App { tab: Tab::One };
    app.step();
    app.draw();
}
`
	crateManifest := func(name string) string {
		return fmt.Sprintf("[package]\nname = %q\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\ncore_kit = { path = \"../core_kit\" }\n", name)
	}
	return map[string]string{
		"Cargo.toml":             "[workspace]\nmembers = [\"core_kit\", \"flex\", \"grid\"]\n",
		"core_kit/Cargo.toml":    "[package]\nname = \"core_kit\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"core_kit/src/lib.rs":    "pub mod layout;\n",
		"core_kit/src/layout.rs": "pub struct Layout;\n\nimpl Layout {\n    pub fn plain() -> Self {\n        Layout\n    }\n}\n",
		"flex/Cargo.toml":        crateManifest("flex"),
		"flex/src/main.rs":       main,
		"grid/Cargo.toml":        crateManifest("grid"),
		"grid/src/main.rs":       main,
	}
}

// TestDeletionImporterKeepsRustFieldCall deletes the layout module both
// programs use. self.tab.following() is unchanged, and Tab is declared in
// both crates, so a name-only re-resolve cannot put the call back.
func TestDeletionImporterKeepsRustFieldCall(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "rust-field-delete")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, rustDeletionFixtureTree())

	store := builderOpenStore(t, "rust-inc")
	idx := newRustDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	flexFollowing := builderRepoPrefix + "/flex/src/main.rs::Tab.following"
	gridFollowing := builderRepoPrefix + "/grid/src/main.rs::Tab.following"
	flexStep := builderRepoPrefix + "/flex/src/main.rs::App.step"
	gridStep := builderRepoPrefix + "/grid/src/main.rs::App.step"
	require.NotEmpty(t, usageCallers(store, flexFollowing), "fresh index must link flex App.step to Tab.following")
	require.NotEmpty(t, usageCallers(store, gridFollowing), "fresh index must link grid App.step to Tab.following")

	require.NoError(t, os.Remove(filepath.Join(repo, "core_kit/src/layout.rs")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"core_kit/src/layout.rs"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "rust-clean")
	cleanIdx := newRustDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)
	require.Equal(t, usageCallers(clean, flexFollowing), usageCallers(store, flexFollowing),
		"deleting layout.rs must keep flex App.step as a caller of Tab.following")
	require.Equal(t, usageCallers(clean, gridFollowing), usageCallers(store, gridFollowing),
		"deleting layout.rs must keep grid App.step as a caller of Tab.following")
	require.Equal(t, callEdgeProvenance(clean, flexStep, flexFollowing), callEdgeProvenance(store, flexStep, flexFollowing))
	require.Equal(t, callEdgeProvenance(clean, gridStep, gridFollowing), callEdgeProvenance(store, gridStep, gridFollowing))

	layout := rustDeletionFixtureTree()["core_kit/src/layout.rs"]
	require.NoError(t, os.WriteFile(filepath.Join(repo, "core_kit/src/layout.rs"), []byte(layout), 0o644))
	_, err = idx.IncrementalReindexPaths(repo, []string{"core_kit/src/layout.rs"})
	require.NoError(t, err)

	restored := builderOpenStore(t, "rust-restored")
	restoredIdx := newRustDeletionTestIndexer(t, restored)
	_, err = restoredIdx.Index(repo)
	require.NoError(t, err)
	require.Equal(t, usageCallers(restored, flexFollowing), usageCallers(store, flexFollowing),
		"restoring layout.rs must keep flex App.step as a caller of Tab.following")
	require.Equal(t, usageCallers(restored, gridFollowing), usageCallers(store, gridFollowing),
		"restoring layout.rs must keep grid App.step as a caller of Tab.following")
	require.Equal(t, callEdgeProvenance(restored, flexStep, flexFollowing), callEdgeProvenance(store, flexStep, flexFollowing))
	require.Equal(t, callEdgeProvenance(restored, gridStep, gridFollowing), callEdgeProvenance(store, gridStep, gridFollowing))
}

// TestDeletionImporterSameLineSameReceiverSharesConfirmedTarget pins the
// known limit: after a line shift drops the prior source, two calls of one
// method on one line with the same receiver type can share the one confirmed
// target.
func TestDeletionImporterSameLineSameReceiverSharesConfirmedTarget(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-same-recv-limit")
	builderGit(t, repo, "init", "--initial-branch=main")
	runner := `<?php
namespace App\Run;
use App\Log\Logger;
use App\Util\Helper;
class Runner {
    /** @var Logger */
    protected $log;
    /** @var Logger */
    protected $other;
    private Helper $helper;
    public function __construct(Logger $log, Logger $other, Helper $helper) {
        $this->log = $log;
        $this->other = $other;
        $this->helper = $helper;
    }
    public function run(): void {
        $this->log->note("a"); $this->other->note("b");
        $this->helper->tidy("x");
    }
}
`
	builderWriteTree(t, repo, phpSameLineNoteTree(runner))

	store := builderOpenStore(t, "php-same-recv")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	shifted := strings.Replace(runner, "        $this->log->note(\"a\"); $this->other->note(\"b\");\n", "        // shifted\n        $this->log->note(\"a\"); $this->other->note(\"b\");\n", 1)
	require.NotEqual(t, runner, shifted)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "App/Run/Runner.php"), []byte(shifted), 0o644))
	require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"App/Run/Runner.php", "App/Util/Helper.php"})
	require.NoError(t, err)

	runID := builderRepoPrefix + "/App/Run/Runner.php::Runner.run"
	line := sourceLineNumber(t, repo, "App/Run/Runner.php", `$this->log->note("a"); $this->other->note("b");`)
	clean := builderOpenStore(t, "php-same-recv-clean")
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)
	// Known limit: the line shift drops the prior source, and the two note
	// calls share a method name and receiver type. Pin the incremental
	// edges, and record that a fresh index still keeps both calls.
	// The edge key is caller, line, and target, so both note calls share one
	// Logger.note edge. Without the prior source, the fan-out follows the
	// confirmed property path. A fresh index still records the other call.
	require.Equal(t, []string{
		builderRepoPrefix + "/App/Log/FileLogger.php::FileLogger.note ast_inferred log",
		builderRepoPrefix + "/App/Log/Logger.php::Logger.note ast_resolved log",
		builderRepoPrefix + "/App/Log/NullLogger.php::NullLogger.note ast_inferred log",
	}, callEdgesOnLineWithPath(store, runID, line))
	// Which of the implementations carries the other call's path depends on
	// the order in which a fresh index sees the files, so only the targets and
	// their origins are pinned, and that the other call is still there.
	fresh := callEdgesOnLineWithPath(clean, runID, line)
	keepsOther := false
	targets := make([]string, 0, len(fresh))
	for _, row := range fresh {
		cut := strings.LastIndex(row, " ")
		targets = append(targets, row[:cut])
		keepsOther = keepsOther || row[cut+1:] == "other"
	}
	require.Equal(t, []string{
		builderRepoPrefix + "/App/Log/FileLogger.php::FileLogger.note ast_inferred",
		builderRepoPrefix + "/App/Log/Logger.php::Logger.note ast_resolved",
		builderRepoPrefix + "/App/Log/NullLogger.php::NullLogger.note ast_inferred",
	}, targets)
	require.True(t, keepsOther, "a fresh index still records the other call: %v", fresh)
}

func callEdgesOnLineWithPath(store graph.Store, from string, line int) []string {
	var out []string
	for _, edge := range store.GetOutEdges(from) {
		if edge != nil && edge.Kind == graph.EdgeCalls && edge.Line == line {
			out = append(out, edge.To+" "+string(edge.Origin)+" "+stringMeta(edge.Meta, "php_property_path"))
		}
	}
	slices.Sort(out)
	return out
}

// TestDeletionImporterPHPIncludeReadsDocblockPropertyType deletes the file
// that declares the docblock type of a property in a .inc importer. The PHP
// parser indexes .inc, so the surviving call must match a fresh index.
func TestDeletionImporterPHPIncludeReadsDocblockPropertyType(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-inc-docblock")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, map[string]string{
		"App/Log/Logger.php": "<?php\nnamespace App\\Log;\ninterface Logger { public function note(string $text): void; }\n",
		"App/Log/Child.php":  "<?php\nnamespace App\\Log;\ninterface Child extends Logger {}\n",
		"App/Run/Runner.inc": `<?php
namespace App\Run;
use App\Log\Child;
class Runner {
    /** @var Child */
    protected $log;
    public function run(string $text): void { $this->log->note($text); }
}
`,
	})
	store := builderOpenStore(t, "php-inc-docblock")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	noteID := builderRepoPrefix + "/App/Log/Logger.php::Logger.note"
	require.NotEmpty(t, usageCallers(store, noteID))

	require.NoError(t, os.Remove(filepath.Join(repo, "App/Log/Child.php")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"App/Log/Child.php"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "php-inc-docblock-clean")
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)
	require.Equal(t, usageCallers(clean, noteID), usageCallers(store, noteID),
		"deleting Child.php must drop the Logger::note bind that a .inc docblock resolved through Child")
	runID := builderRepoPrefix + "/App/Run/Runner.inc::Runner.run"
	require.Equal(t, callEdgesFrom(clean, runID), callEdgesFrom(store, runID))
}

// TestDeletionImporterNoPHPInheritanceMatchesFreshIndex deletes an imported
// file in a PHP tree where no class extends, implements, or uses anything.
func TestDeletionImporterNoPHPInheritanceMatchesFreshIndex(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "php-no-inherit")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, map[string]string{
		"App/Log/Logger.php":  "<?php\nnamespace App\\Log;\nclass Logger { public function note(string $text): void {} }\n",
		"App/Util/Helper.php": "<?php\nnamespace App\\Util;\nclass Helper { public function tidy(string $text): string { return trim($text); } }\n",
		"App/Run/Runner.php": `<?php
namespace App\Run;
use App\Log\Logger;
use App\Util\Helper;
class Runner {
    /** @var Logger */
    protected $log;
    private Helper $helper;
    public function __construct(Logger $log, Helper $helper) {
        $this->log = $log;
        $this->helper = $helper;
    }
    public function run(string $text): void {
        $this->log->note($this->helper->tidy($text));
        self::label();
    }
    public static function label(): string { return "run"; }
}
`,
	})
	store := builderOpenStore(t, "php-no-inherit")
	idx := newPHPDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	require.NoError(t, os.Remove(filepath.Join(repo, "App/Util/Helper.php")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"App/Util/Helper.php"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "php-no-inherit-clean")
	cleanIdx := newPHPDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)
	runID := builderRepoPrefix + "/App/Run/Runner.php::Runner.run"
	require.Equal(t, callEdgesFrom(clean, runID), callEdgesFrom(store, runID),
		"a PHP tree with no inheritance must match a fresh index after the imported file is deleted")
}

// TestDeletionImporterRustFieldTypeChangedInSameBatch changes the struct
// field type in the same batch that deletes an unrelated file. The unchanged
// impl's self.tab.following() call must follow the new field type.
func TestDeletionImporterRustFieldTypeChangedInSameBatch(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "rust-field-type-batch")
	builderGit(t, repo, "init", "--initial-branch=main")
	builderWriteTree(t, repo, rustFieldTypeBatchTree(false))

	store := builderOpenStore(t, "rust-field-type")
	idx := newRustDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	flexTab := builderRepoPrefix + "/flex/src/types.rs::Tab.following"
	flexStep := builderRepoPrefix + "/flex/src/main.rs::App.step"
	require.NotEmpty(t, usageCallers(store, flexTab), "fresh index must link flex App.step to Tab.following")

	require.NoError(t, os.WriteFile(filepath.Join(repo, "flex/src/types.rs"), []byte(rustFieldTypeBatchTree(true)["flex/src/types.rs"]), 0o644))
	require.NoError(t, os.Remove(filepath.Join(repo, "core_kit/src/layout.rs")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"flex/src/types.rs", "core_kit/src/layout.rs"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "rust-field-type-clean")
	cleanIdx := newRustDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)

	flexOther := builderRepoPrefix + "/flex/src/types.rs::Other.following"
	require.Equal(t, callEdgesFrom(clean, flexStep), callEdgesFrom(store, flexStep),
		"changing App.tab in the deletion batch must rebind flex self.tab.following()")
	require.Equal(t, usageCallers(clean, flexOther), usageCallers(store, flexOther))
	require.Equal(t, callEdgeProvenance(clean, flexStep, flexOther), callEdgeProvenance(store, flexStep, flexOther))
}

func rustFieldTypeBatchTree(changed bool) map[string]string {
	field := "Tab"
	if changed {
		field = "Other"
	}
	types := fmt.Sprintf(`pub struct App {
    pub tab: %s,
}

#[derive(Clone, Copy)]
pub enum Tab {
    One,
    Two,
}

impl Tab {
    pub fn following(self) -> Self {
        Tab::Two
    }
}

#[derive(Clone, Copy)]
pub enum Other {
    A,
    B,
}

impl Other {
    pub fn following(self) -> Self {
        Other::B
    }
}
`, field)
	main := `mod types;
use types::{App, Tab};
use core_kit::layout::Layout;

impl App {
    fn step(&mut self) {
        self.tab = self.tab.following();
    }

    fn draw(&self) {
        let _ = Layout::plain();
    }
}

fn main() {
    let mut app = App { tab: Tab::One };
    app.step();
    app.draw();
}
`
	return map[string]string{
		"Cargo.toml":             "[workspace]\nmembers = [\"core_kit\", \"flex\"]\n",
		"core_kit/Cargo.toml":    "[package]\nname = \"core_kit\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"core_kit/src/lib.rs":    "pub mod layout;\n",
		"core_kit/src/layout.rs": "pub struct Layout;\n\nimpl Layout {\n    pub fn plain() -> Self {\n        Layout\n    }\n}\n",
		"flex/Cargo.toml":        "[package]\nname = \"flex\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\ncore_kit = { path = \"../core_kit\" }\n",
		"flex/src/main.rs":       main,
		"flex/src/types.rs":      types,
	}
}

// TestDeletionImporterAddedDeclarationDoesNotRestoreLineReuse deletes a file
// the caller uses and, in the same batch, adds a method that may take over a
// confirmed call. The added declaration opens that call; line reuse must not
// bind the old target again.
func TestDeletionImporterAddedDeclarationDoesNotRestoreLineReuse(t *testing.T) {
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "0")
	builderIsolateGit(t)
	repo := builderTempDir(t, "go-added-decl-delete")
	builderGit(t, repo, "init", "--initial-branch=main")
	before := map[string]string{
		"go.mod":       "module example.com/p\n\ngo 1.22\n",
		"gone/gone.go": "package gone\n\nfunc Gone() int { return 1 }\n",
		"p.go": "package p\n\nimport \"example.com/p/gone\"\n\n" +
			"type Inner struct{}\n\nfunc (Inner) Close() error { return nil }\n\n" +
			"type Outer struct{ Inner }\n\n" +
			"func Use(w any) error {\n\t_ = gone.Gone()\n\treturn w.(Outer).Close()\n}\n",
	}
	builderWriteTree(t, repo, before)

	store := builderOpenStore(t, "go-added-decl")
	idx := newGoDeletionTestIndexer(t, store)
	_, err := idx.Index(repo)
	require.NoError(t, err)

	useID := builderRepoPrefix + "/p.go::Use"
	innerClose := builderRepoPrefix + "/p.go::Inner.Close"
	confirmed := false
	for _, edge := range callEdgesFrom(store, useID) {
		if strings.HasPrefix(edge, innerClose+" lsp_resolved ") {
			confirmed = true
		}
	}
	require.True(t, confirmed, "fresh index must confirm Use -> Inner.Close")

	after := "package p\n\nimport \"example.com/p/gone\"\n\n" +
		"type Inner struct{}\n\nfunc (Inner) Close() error { return nil }\n\n" +
		"type Outer struct{ Inner }\n\nfunc (Outer) Close() error { return nil }\n\n" +
		"func Use(w any) error {\n\t_ = gone.Gone()\n\treturn w.(Outer).Close()\n}\n"
	require.NoError(t, os.WriteFile(filepath.Join(repo, "p.go"), []byte(after), 0o644))
	require.NoError(t, os.Remove(filepath.Join(repo, "gone/gone.go")))
	_, err = idx.IncrementalReindexPaths(repo, []string{"p.go", "gone/gone.go"})
	require.NoError(t, err)

	clean := builderOpenStore(t, "go-added-decl-clean")
	cleanIdx := newGoDeletionTestIndexer(t, clean)
	_, err = cleanIdx.Index(repo)
	require.NoError(t, err)

	for _, edge := range callEdgesFrom(store, useID) {
		require.False(t, strings.HasPrefix(edge, innerClose+" lsp_resolved "),
			"line reuse must not restore the confirmed Inner.Close bind")
	}
	// A fresh index may confirm Outer.Close. The save is allowed to leave the
	// call open, but it must not put the old confirmed target back.
	for _, edge := range callEdgesFrom(clean, useID) {
		require.False(t, strings.HasPrefix(edge, innerClose+" lsp_resolved "),
			"a fresh index must not keep Inner.Close once Outer declares Close")
	}
}

func callEdgesFrom(store graph.Store, from string) []string {
	var out []string
	for _, edge := range store.GetOutEdges(from) {
		if edge != nil && edge.Kind == graph.EdgeCalls {
			out = append(out, fmt.Sprintf("%s %s %.2f %d", edge.To, edge.Origin, edge.Confidence, edge.Line))
		}
	}
	slices.Sort(out)
	return out
}

func callEdgeProvenance(store graph.Store, from, to string) []string {
	var out []string
	for _, edge := range store.GetOutEdges(from) {
		if edge != nil && edge.Kind == graph.EdgeCalls && edge.To == to {
			out = append(out, fmt.Sprintf("%s %.2f", edge.Origin, edge.Confidence))
		}
	}
	slices.Sort(out)
	return out
}
