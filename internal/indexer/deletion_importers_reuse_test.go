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

// TestDeletionImporterPoisonsSharedReuseKey guards the eviction-order hazard:
// if a caller invokes an untyped method in the deleted file and a same-named
// untyped method on an unchanged interface in the same function, evicting the
// deleted file first must poison that function's shared reuseKey so the
// deleted call cannot falsely inherit the surviving interface method, while
// unrelated confirmed links in the same function and sibling methods survive.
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

	runToLogger, runToFlush := 0, 0
	for _, e := range store.GetOutEdges(runID) {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		if e.To == noteID {
			runToLogger++
		}
		if e.To == flushID {
			runToFlush++
		}
	}
	require.Equal(t, 0, runToLogger,
		"poisoning the shared note reuseKey in Runner.run prevents the deleted Helper::note call from falsely inheriting Logger::note")
	require.Equal(t, 1, runToFlush,
		"Runner.run keeps its unrelated confirmed call to Logger::flush")
	require.Equal(t, []string{finishID + "(ast_resolved)"}, usageCallers(store, noteID),
		"sibling method Runner.finish keeps its confirmed call to Logger::note")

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

	shiftedToLogger := 0
	for _, e := range storeShift.GetOutEdges(runID) {
		if e.Kind == graph.EdgeCalls && e.To == noteID {
			shiftedToLogger++
		}
	}
	require.Equal(t, 0, shiftedToLogger,
		"when lines shift in the deletion batch, a deleted helper->note call landing on log->note's old line must not inherit Logger::note")
}
