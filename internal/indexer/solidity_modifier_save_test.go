//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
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
			"contracts/access/extensions/AccessControlEnumerable.sol -[imports (ast_resolved)]-> contracts/access/AccessControl.sol",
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

func TestSolidityRemappedImportFreshAndSave(t *testing.T) {
	const bytesLib = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

library Bytes {
    function lastIndexOf(bytes memory buffer, bytes1 s) internal pure returns (uint256) {
        return buffer.length;
    }
}
`
	const wrongBytesLib = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

library WrongBytes {
    function lastIndexOf(bytes memory buffer, bytes1 s) internal pure returns (uint256) {
        return 0;
    }
}
`
	const customUtil = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

library CustomMath {
    function mulDivCustom(uint256 x, uint256 y) internal pure returns (uint256) {
        return x * y;
    }
}
`
	const bytesTest = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import {Bytes} from "@openzeppelin/contracts/utils/Bytes.sol";
import {CustomMath} from "@openzeppelin/contracts/custom/CustomMath.sol";

contract BytesTest {
    function testSymbolicLastIndexOf(bytes memory buf) public pure returns (uint256) {
        uint256 idx = Bytes.lastIndexOf(buf, bytes1(0));
        return CustomMath.mulDivCustom(idx, 2);
    }
}
`
	const remappingsTxt = `# OpenZeppelin-style remapping
@openzeppelin/contracts/=contracts/
`
	const foundryToml = `[profile.default]
src = "contracts"
remappings = [
  "@openzeppelin/=lib/wrong/",
  "@openzeppelin/contracts/custom/=custom/",
]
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

	writeRemappedFixture := func(t *testing.T, root string) (string, string) {
		t.Helper()
		bytesPath := filepath.Join(root, "contracts", "utils", "Bytes.sol")
		wrongPath := filepath.Join(root, "lib", "wrong", "contracts", "utils", "Bytes.sol")
		customPath := filepath.Join(root, "custom", "CustomMath.sol")
		testPath := filepath.Join(root, "test", "utils", "Bytes.t.sol")
		for _, p := range []string{bytesPath, wrongPath, customPath, testPath} {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		}
		writeFile(t, filepath.Join(root, "remappings.txt"), remappingsTxt)
		writeFile(t, filepath.Join(root, "foundry.toml"), foundryToml)
		writeFile(t, bytesPath, bytesLib)
		writeFile(t, wrongPath, wrongBytesLib)
		writeFile(t, customPath, customUtil)
		writeFile(t, testPath, bytesTest)
		return bytesPath, testPath
	}

	t.Run("multi_indexer_fresh_and_save", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "oz")
		bytesPath, testPath := writeRemappedFixture(t, repoDir)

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
			"oz/test/utils/Bytes.t.sol -[imports (ast_resolved)]-> oz/contracts/utils/Bytes.sol",
			"oz/test/utils/Bytes.t.sol -[imports (ast_resolved)]-> oz/custom/CustomMath.sol",
			"oz/test/utils/Bytes.t.sol::testSymbolicLastIndexOf -[calls (ast_inferred)]-> oz/contracts/utils/Bytes.sol::lastIndexOf",
			"oz/test/utils/Bytes.t.sol::testSymbolicLastIndexOf -[calls (ast_inferred)]-> oz/custom/CustomMath.sol::mulDivCustom",
		}
		require.Equal(t, want, collect(g), "fresh IndexAll")

		writeFile(t, bytesPath, bytesLib+"\n// saved\n")
		_, err = mi.IncrementalReindexRepo("oz", []string{bytesPath})
		require.NoError(t, err)
		require.Equal(t, want, collect(g), "after saving Bytes.sol")

		writeFile(t, testPath, bytesTest+"\n// saved\n")
		_, err = mi.IncrementalReindexRepo("oz", []string{testPath})
		require.NoError(t, err)
		require.Equal(t, want, collect(g), "after saving Bytes.t.sol")
	})

	t.Run("sqlite_indexer_fresh_and_save", func(t *testing.T) {
		dir := t.TempDir()
		bytesPath, testPath := writeRemappedFixture(t, dir)

		idx, _ := newSQLiteIndexer(t)
		idx.SetRootPath(dir)
		_, err := idx.Index(dir)
		require.NoError(t, err)

		want := []string{
			"test/utils/Bytes.t.sol -[imports (ast_resolved)]-> contracts/utils/Bytes.sol",
			"test/utils/Bytes.t.sol -[imports (ast_resolved)]-> custom/CustomMath.sol",
			"test/utils/Bytes.t.sol::testSymbolicLastIndexOf -[calls (ast_inferred)]-> contracts/utils/Bytes.sol::lastIndexOf",
			"test/utils/Bytes.t.sol::testSymbolicLastIndexOf -[calls (ast_inferred)]-> custom/CustomMath.sol::mulDivCustom",
		}
		require.Equal(t, want, collect(idx.Graph()), "fresh SQLite Index")

		writeFile(t, bytesPath, bytesLib+"\n// saved\n")
		_, err = idx.IncrementalReindexPaths(dir, []string{bytesPath})
		require.NoError(t, err)
		require.Equal(t, want, collect(idx.Graph()), "after saving Bytes.sol")

		writeFile(t, testPath, bytesTest+"\n// saved\n")
		_, err = idx.IncrementalReindexPaths(dir, []string{testPath})
		require.NoError(t, err)
		require.Equal(t, want, collect(idx.Graph()), "after saving Bytes.t.sol")
	})

	t.Run("unresolved_import_unique_fallback_fresh_and_save", func(t *testing.T) {
		const unmappedTest = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import {Bytes} from "unmapped/utils/Bytes.sol";

contract UnmappedBytesTest {
    function testSymbolicLastIndexOf(bytes memory buf) public pure returns (uint256) {
        return Bytes.lastIndexOf(buf, bytes1(0));
    }
}
`
		const isolatedTest = `// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

contract IsolatedTest {
    function testIsolated(bytes memory buf) public pure returns (uint256) {
        return Bytes.lastIndexOf(buf, bytes1(0));
    }
}
`
		repoDir := filepath.Join(t.TempDir(), "oz")
		bytesPath := filepath.Join(repoDir, "contracts", "utils", "Bytes.sol")
		testPath := filepath.Join(repoDir, "test", "utils", "Bytes.t.sol")
		isolatedPath := filepath.Join(repoDir, "test", "other", "Isolated.t.sol")
		for _, p := range []string{bytesPath, testPath, isolatedPath} {
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		}
		writeFile(t, bytesPath, bytesLib)
		writeFile(t, testPath, unmappedTest)
		writeFile(t, isolatedPath, isolatedTest)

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
			"oz/test/other/Isolated.t.sol::testIsolated -[calls ()]-> unresolved::lastIndexOf",
			"oz/test/utils/Bytes.t.sol -[imports ()]-> external::unmapped/utils/Bytes.sol",
			"oz/test/utils/Bytes.t.sol::testSymbolicLastIndexOf -[calls ()]-> oz/contracts/utils/Bytes.sol::lastIndexOf",
		}
		require.Equal(t, want, collect(g), "fresh IndexAll")

		writeFile(t, testPath, unmappedTest+"\n// saved\n")
		_, err = mi.IncrementalReindexRepo("oz", []string{testPath})
		require.NoError(t, err)
		require.Equal(t, want, collect(g), "after saving Bytes.t.sol")
	})
}

// A changed remapping config moves the imports below it, and with them the calls of every file that
// sees the library through one of those. After each step the links are those of a fresh index.
func TestSolidityRemappingChangeMovesLinks(t *testing.T) {
	const library = "pragma solidity ^0.8.20;\n\nlibrary Bytes {\n    function lastIndexOf(bytes memory b, bytes1 s) internal pure returns (uint256) {\n        return b.length;\n    }\n}\n"
	const alternate = "@openzeppelin/contracts/=lib/alternate/\n"
	user := func(name, specifier string) string {
		return "pragma solidity ^0.8.20;\n\nimport \"" + specifier + "\";\n\ncontract " + name + " {\n    function run" + name +
			"(bytes memory b) public pure returns (uint256) {\n        return Bytes.lastIndexOf(b, 0x00);\n    }\n}\n"
	}
	files := map[string]string{
		"remappings.txt":                "@openzeppelin/contracts/=contracts/\n",
		"contracts/utils/Bytes.sol":     library,
		"lib/alternate/utils/Bytes.sol": library,
		"test/Direct.sol":               user("Direct", "@openzeppelin/contracts/utils/Bytes.sol"),
		"test/Through.sol":              user("Through", "./Direct.sol"),
		"test/AThroughTwo.sol":          user("AThroughTwo", "./Through.sol"),
		"other/Fixed.sol":               user("Fixed", "../contracts/utils/Bytes.sol"),
		"sub/contracts/utils/Bytes.sol": library,
		"sub/src/Nested.sol":            user("Nested", "@openzeppelin/contracts/utils/Bytes.sol"),
	}
	many := maps.Clone(files)
	for i := range 2 * incrementalBatchFiles {
		name := fmt.Sprintf("Many%02d", i)
		many["test/many/"+name+".sol"] = user(name, "@openzeppelin/contracts/utils/Bytes.sol")
		many["a/"+name+"User.sol"] = user(name+"User", "../test/many/"+name+".sol")
	}
	foundry := func(target string) string {
		return "[profile.default]\nremappings = [\"@openzeppelin/contracts/=" + target + "/\"]\n"
	}
	type change struct {
		name  string
		write map[string]string // "" deletes the file
		scope []string          // what the pass is asked for, the written files by default
	}
	configs := []change{
		{name: "retarget", write: map[string]string{"remappings.txt": alternate}},
		{name: "retarget back", write: map[string]string{"remappings.txt": files["remappings.txt"]}},
		{name: "delete the config", write: map[string]string{"remappings.txt": ""}},
		{name: "foundry.toml", write: map[string]string{"foundry.toml": foundry("lib/alternate")}},
		{name: "foundry.toml retarget", write: map[string]string{"foundry.toml": foundry("contracts")}},
		{name: "remappings.txt wins", write: map[string]string{"remappings.txt": alternate}},
		{name: "nested config", write: map[string]string{"sub/remappings.txt": files["remappings.txt"]}},
		{name: "delete the nested config", write: map[string]string{"sub/remappings.txt": ""}},
		{name: "whole repository", write: map[string]string{"remappings.txt": files["remappings.txt"]}, scope: []string{""}},
		{name: "target that is missing", write: map[string]string{"remappings.txt": "@openzeppelin/contracts/=nowhere/\n"}},
		{name: "add the target", write: map[string]string{"nowhere/utils/Bytes.sol": library}},
		{name: "with a new target", write: map[string]string{"remappings.txt": "@openzeppelin/contracts/=later/\n", "later/utils/Bytes.sol": library}},
		{name: "without the old target", write: map[string]string{"remappings.txt": files["remappings.txt"], "later/utils/Bytes.sol": ""}},
		{name: "with the importer", write: map[string]string{"remappings.txt": alternate, "test/Direct.sol": files["test/Direct.sol"] + "\n// saved\n"}},
	}
	importerOnly := []change{
		{name: "importer only", write: map[string]string{"remappings.txt": alternate, "test/Direct.sol": files["test/Direct.sol"] + "\n// saved\n"}, scope: []string{"test/Direct.sol"}},
	}
	// Two mappings that change places leave the set of imported files as it was.
	sides := map[string]string{
		"remappings.txt": "@first/=left/\n@second/=right/\n",
		"src/Both.sol": "pragma solidity ^0.8.20;\n\nimport {Math as Left} from \"@first/Math.sol\";\nimport {Math as Right} from \"@second/Math.sol\";\n" +
			"\ncontract Both {\n    function both() public returns (uint256) {\n        return Left.half(1) + Right.half(2) + Math.half(3);\n    }\n}\n",
		"src/Guard.sol": "pragma solidity ^0.8.20;\n\nimport \"@first/Guarded.sol\";\n",
		"src/User.sol":  "pragma solidity ^0.8.20;\n\nimport \"./Both.sol\";\nimport \"./Guard.sol\";\n\ncontract User is Guarded {\n    function use() public guard returns (uint256) {\n        return Math.half(4);\n    }\n}\n",
	}
	for _, side := range []string{"left", "right"} {
		sides[side+"/Math.sol"] = "pragma solidity ^0.8.20;\n\nlibrary Math {\n    function half(uint256 x) internal pure returns (uint256) {\n        return x / 2;\n    }\n}\n"
		sides[side+"/Guarded.sol"] = "pragma solidity ^0.8.20;\n\nabstract contract Guarded {\n    modifier guard() {\n        _;\n    }\n}\n"
	}
	swaps := []change{
		{name: "swap", write: map[string]string{"remappings.txt": "@first/=right/\n@second/=left/\n"}},
		{name: "swap back below new lines", write: map[string]string{"remappings.txt": sides["remappings.txt"], "src/Both.sol": "// one\n// two\n" + sides["src/Both.sol"]}},
		{name: "only the second", write: map[string]string{"remappings.txt": "@second/=left/\n"}},
		{name: "only the first", write: map[string]string{"remappings.txt": "@first/=left/\n"}},
		{name: "swap the import lines", write: map[string]string{"src/Both.sol": strings.NewReplacer("@first/Math", "@second/Math", "@second/Math", "@first/Math").Replace(sides["src/Both.sol"])}},
	}
	// Files that declare the called name, but that the caller does not import. They
	// come and go below its import directory and beside it.
	function := func(owner, name string) string {
		return "pragma solidity ^0.8.20;\n\nabstract contract " + owner + " {\n    function " + name + "() internal {\n    }\n}\n"
	}
	namesakes := map[string]string{
		"lib/Used.sol":  function("Used", "used"),
		"lib/Other.sol": function("Other", "missing"),
		"src/User.sol":  "pragma solidity ^0.8.20;\n\nimport \"../lib/Used.sol\";\n\ncontract User is Used {\n    function run() public {\n        used();\n        missing();\n    }\n}\n",
	}
	comeAndGo := []change{
		{name: "add a second", write: map[string]string{"aaa/Other.sol": function("Other", "missing")}},
		{name: "delete the second", write: map[string]string{"aaa/Other.sol": ""}},
		{name: "add one beside the caller", write: map[string]string{"src/Other.sol": function("Other", "missing")}},
		{name: "delete the imported file", write: map[string]string{"lib/Used.sol": "", "src/Used.sol": function("Used", "used")}},
		{name: "restore it", write: map[string]string{"lib/Used.sol": namesakes["lib/Used.sol"], "aaa/Other.sol": function("Other", "missing"), "src/Other.sol": ""}},
	}
	links := func(g graph.Store) []string {
		var out []string
		for _, e := range g.AllEdges() {
			out = append(out, fmt.Sprintf("%s:%d -[%s (%s)]-> %s", e.From, e.Line, e.Kind, e.Origin, e.To))
		}
		sort.Strings(out)
		return out
	}
	put := func(t *testing.T, dir, rel, content string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if content == "" {
			require.NoError(t, os.Remove(path))
			return
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		writeFile(t, path, content)
	}
	type indexed struct {
		graph graph.Store
		save  func([]string) error
	}
	open := map[string]func(*testing.T, string) indexed{
		"indexer": func(t *testing.T, dir string) indexed {
			idx, _ := newSQLiteIndexer(t)
			idx.SetRootPath(dir)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			return indexed{idx.Graph(), func(paths []string) error {
				_, err := idx.IncrementalReindexPaths(dir, paths)
				return err
			}}
		},
		"multi indexer": func(t *testing.T, dir string) indexed {
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: dir, Name: "oz"}}}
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
			return indexed{g, func(paths []string) error {
				_, err := mi.IncrementalReindexRepo("oz", paths)
				return err
			}}
		},
	}
	for name, tc := range map[string]struct {
		files   map[string]string
		changes []change
	}{"configs": {files, configs}, "importer": {files, importerOnly}, "swap": {sides, swaps}, "namesakes": {namesakes, comeAndGo}, "several chunks": {many, configs[:2]}} {
		for kind, index := range open {
			t.Run(name+"/"+kind, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "oz")
				for rel, content := range tc.files {
					put(t, dir, rel, content)
				}
				saved := index(t, dir)
				for _, c := range tc.changes {
					scope := c.scope
					for rel, content := range c.write {
						put(t, dir, rel, content)
						if c.scope == nil {
							scope = append(scope, rel)
						}
					}
					var paths []string
					for _, rel := range scope {
						paths = append(paths, filepath.Join(dir, filepath.FromSlash(rel)))
					}
					require.NoError(t, saved.save(paths), c.name)
					fresh := links(index(t, dir).graph)
					got := links(saved.graph)
					if c.scope != nil && c.scope[0] != "" {
						// Only the saved file and those that see through it are read.
						only := func(l string) bool { return !strings.Contains(l, "Direct.sol") && !strings.Contains(l, "Through") }
						fresh, got = slices.DeleteFunc(fresh, only), slices.DeleteFunc(got, only)
					}
					require.Equal(t, fresh, got, c.name)
				}
			})
		}
	}
}
