//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

func TestSolidityInheritedModifierFreshAndSave(t *testing.T) {
	const accessControl = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

abstract contract AccessControl {
    modifier onlyRole(bytes32 role) {
        _checkRole(role);
        _;
    }

    function _checkRole(bytes32 role) internal view virtual {
        _checkRole(role, msg.sender);
    }

    function _checkRole(bytes32 role, address account) internal view virtual {}

    function grantRole(bytes32 role, address account) public virtual onlyRole(role) {}
}
`
	const extension = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import {AccessControl} from "../AccessControl.sol";

abstract contract AccessControlEnumerable is AccessControl {
    function revokeAll(bytes32 role) public onlyRole(role) {
        _checkRole(role);
    }
}
`
	const governance = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import {AccessControlEnumerable} from "../access/extensions/AccessControlEnumerable.sol";

contract Governor is AccessControlEnumerable {
    function execute(bytes32 role) public onlyRole(role) {
        _checkRole(role);
    }
}
`
	const unrelated = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

contract Unrelated {
    function run(bytes32 role) public onlyRole(role) {}
}
`
	collect := func(g graph.Store) []string {
		var out []string
		for _, e := range g.AllEdges() {
			if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeImports {
				out = append(out, fmt.Sprintf("%s -[%s (%s)]-> %s", e.From, e.Kind, e.Origin, e.To))
			}
		}
		sort.Strings(out)
		return out
	}

	writeFixture := func(t *testing.T, root string) string {
		t.Helper()
		acPath := filepath.Join(root, "contracts", "access", "AccessControl.sol")
		extPath := filepath.Join(root, "contracts", "access", "extensions", "AccessControlEnumerable.sol")
		govPath := filepath.Join(root, "contracts", "governance", "Governor.sol")
		unrelPath := filepath.Join(root, "contracts", "other", "Unrelated.sol")
		for _, p := range []string{extPath, govPath, unrelPath} {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		}
		writeFile(t, acPath, accessControl)
		writeFile(t, extPath, extension)
		writeFile(t, govPath, governance)
		writeFile(t, unrelPath, unrelated)
		return acPath
	}

	t.Run("multi_indexer_fresh_and_save", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "oz")
		acPath := writeFixture(t, repoDir)

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repoDir, Name: "oz"}}}
		gc.SetConfigPath(cfgPath)
		require.NoError(t, gc.Save())
		cm, err := config.NewConfigManager(cfgPath)
		require.NoError(t, err)

		reg := parser.NewRegistry()
		reg.Register(languages.NewSolidityExtractor())
		g := graph.New()
		mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
		_, err = mi.IndexAll()
		require.NoError(t, err)

		want := []string{
			"oz/contracts/access/AccessControl.sol::grantRole -[calls (ast_resolved)]-> oz/contracts/access/AccessControl.sol::onlyRole",
			"oz/contracts/access/AccessControl.sol::onlyRole -[calls (ast_resolved)]-> oz/contracts/access/AccessControl.sol::_checkRole",
			"oz/contracts/access/extensions/AccessControlEnumerable.sol -[imports (ast_resolved)]-> oz/contracts/access/AccessControl.sol",
			"oz/contracts/access/extensions/AccessControlEnumerable.sol::revokeAll -[calls (ast_inferred)]-> oz/contracts/access/AccessControl.sol::_checkRole",
			"oz/contracts/access/extensions/AccessControlEnumerable.sol::revokeAll -[calls (ast_inferred)]-> oz/contracts/access/AccessControl.sol::onlyRole",
			"oz/contracts/governance/Governor.sol -[imports (ast_resolved)]-> oz/contracts/access/extensions/AccessControlEnumerable.sol",
			"oz/contracts/governance/Governor.sol::execute -[calls (ast_inferred)]-> oz/contracts/access/AccessControl.sol::_checkRole",
			"oz/contracts/governance/Governor.sol::execute -[calls (ast_inferred)]-> oz/contracts/access/AccessControl.sol::onlyRole",
			"oz/contracts/other/Unrelated.sol::run -[calls ()]-> unresolved::onlyRole",
		}
		require.Equal(t, want, collect(g), "fresh IndexAll")

		writeFile(t, acPath, accessControl+"\n// saved\n")
		_, err = mi.IncrementalReindexRepo("oz", []string{acPath})
		require.NoError(t, err)
		require.Equal(t, want, collect(g), "after saving AccessControl.sol")
	})

	t.Run("sqlite_indexer_fresh_and_save", func(t *testing.T) {
		dir := t.TempDir()
		acPath := writeFixture(t, dir)

		idx, _ := newSQLiteIndexer(t)
		idx.SetRootPath(dir)
		_, err := idx.Index(dir)
		require.NoError(t, err)

		want := []string{
			"contracts/access/AccessControl.sol::grantRole -[calls (ast_resolved)]-> contracts/access/AccessControl.sol::onlyRole",
			"contracts/access/AccessControl.sol::onlyRole -[calls (ast_resolved)]-> contracts/access/AccessControl.sol::_checkRole",
			"contracts/access/extensions/AccessControlEnumerable.sol -[imports (ast_resolved)]-> contracts/access/AccessControl.sol",
			"contracts/access/extensions/AccessControlEnumerable.sol::revokeAll -[calls (ast_inferred)]-> contracts/access/AccessControl.sol::_checkRole",
			"contracts/access/extensions/AccessControlEnumerable.sol::revokeAll -[calls (ast_inferred)]-> contracts/access/AccessControl.sol::onlyRole",
			"contracts/governance/Governor.sol -[imports (ast_resolved)]-> contracts/access/extensions/AccessControlEnumerable.sol",
			"contracts/governance/Governor.sol::execute -[calls (ast_inferred)]-> contracts/access/AccessControl.sol::_checkRole",
			"contracts/governance/Governor.sol::execute -[calls (ast_inferred)]-> contracts/access/AccessControl.sol::onlyRole",
			"contracts/other/Unrelated.sol::run -[calls ()]-> unresolved::onlyRole",
		}
		require.Equal(t, want, collect(idx.Graph()), "fresh SQLite Index")

		writeFile(t, acPath, accessControl+"\n// saved\n")
		_, err = idx.IncrementalReindexPaths(dir, []string{acPath})
		require.NoError(t, err)
		require.Equal(t, want, collect(idx.Graph()), "after saving AccessControl.sol")
	})

	t.Run("sqlite_indexer_imported_file_added_later", func(t *testing.T) {
		dir := t.TempDir()
		acPath := filepath.Join(dir, "contracts", "access", "AccessControl.sol")
		extPath := filepath.Join(dir, "contracts", "access", "extensions", "AccessControlEnumerable.sol")
		govPath := filepath.Join(dir, "contracts", "governance", "Governor.sol")
		unrelPath := filepath.Join(dir, "contracts", "other", "Unrelated.sol")
		for _, p := range []string{extPath, govPath, unrelPath} {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		}
		writeFile(t, extPath, extension)
		writeFile(t, govPath, governance)
		writeFile(t, unrelPath, unrelated)

		idx, _ := newSQLiteIndexer(t)
		idx.SetRootPath(dir)
		_, err := idx.Index(dir)
		require.NoError(t, err)

		// Before AccessControl.sol exists, ext's import is stored as external::
		// and all calls to onlyRole/_checkRole stay unresolved.
		require.Contains(t, collect(idx.Graph()),
			"contracts/access/extensions/AccessControlEnumerable.sol -[imports ()]-> external::../AccessControl.sol")

		// Add AccessControl.sol afterwards without touching importers.
		writeFile(t, acPath, accessControl)
		_, err = idx.IncrementalReindexPaths(dir, []string{acPath})
		require.NoError(t, err)

		want := []string{
			"contracts/access/AccessControl.sol::grantRole -[calls (ast_resolved)]-> contracts/access/AccessControl.sol::onlyRole",
			"contracts/access/AccessControl.sol::onlyRole -[calls (ast_resolved)]-> contracts/access/AccessControl.sol::_checkRole",
			"contracts/access/extensions/AccessControlEnumerable.sol -[imports ()]-> external::../AccessControl.sol",
			"contracts/access/extensions/AccessControlEnumerable.sol::revokeAll -[calls (ast_inferred)]-> contracts/access/AccessControl.sol::_checkRole",
			"contracts/access/extensions/AccessControlEnumerable.sol::revokeAll -[calls (ast_inferred)]-> contracts/access/AccessControl.sol::onlyRole",
			"contracts/governance/Governor.sol -[imports (ast_resolved)]-> contracts/access/extensions/AccessControlEnumerable.sol",
			"contracts/governance/Governor.sol::execute -[calls (ast_inferred)]-> contracts/access/AccessControl.sol::_checkRole",
			"contracts/governance/Governor.sol::execute -[calls (ast_inferred)]-> contracts/access/AccessControl.sol::onlyRole",
			"contracts/other/Unrelated.sol::run -[calls ()]-> unresolved::onlyRole",
		}
		require.Equal(t, want, collect(idx.Graph()), "after adding AccessControl.sol")
	})
}
