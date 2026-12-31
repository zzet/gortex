//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// TestSolidityDeletedAndRestoredImport models OpenZeppelin's Bytes.sol, which
// more than a dozen files import and which declares names that Memory.sol and
// Arrays.sol declare too. When it goes and when it comes back, the unchanged
// files must have the links that a whole index of the same files gives them.
func TestSolidityDeletedAndRestoredImport(t *testing.T) {
	const bytesFile = "contracts/utils/Bytes.sol"
	files := map[string]string{
		"remappings.txt": "@openzeppelin/contracts/=contracts/\n",
		"contracts/utils/Arrays.sol": `library Arrays {
    function slice(uint256[] memory a, uint256 start) internal pure returns (uint256[] memory) {}
    function splice(uint256[] memory a, uint256 start) internal pure returns (uint256[] memory) {}
}
`,
		bytesFile: `library Bytes {
    function slice(bytes memory a, uint256 start) internal pure returns (bytes memory) {}
    function splice(bytes memory a, uint256 start) internal pure returns (bytes memory) {}
}
`,
		"contracts/utils/Memory.sol": `library Memory {
    function asSlice(bytes memory a) internal pure returns (Slice) {}
    function slice(Slice a, uint256 start) internal pure returns (Slice) {}
}
`,
		"test/utils/Memory.t.sol": `import {Bytes} from "@openzeppelin/contracts/utils/Bytes.sol";
import {Memory} from "@openzeppelin/contracts/utils/Memory.sol";

contract MemoryTest {
    using Bytes for *;
    using Memory for *;

    function testSlice(bytes memory input, uint256 offset) public pure {
        input.asSlice().slice(offset);
    }

    function testNamed(bytes memory input, uint256 offset) public pure {
        Bytes.slice(input, offset);
    }
}
`,
		// Both libraries are two imports away from these.
		"contracts/Base.sol": `import {Bytes} from "./utils/Bytes.sol";
import {Memory} from "./utils/Memory.sol";

contract Base {}
`,
		"contracts/Derived.sol": `import {Base} from "./Base.sol";

contract Derived is Base {
    function run(bytes memory input) public pure {
        input.asSlice().slice(1);
    }
}
`,
		"contracts/Leaf.sol": `import {Derived} from "./Derived.sol";

contract Leaf is Derived {
    function walk(bytes memory input) public pure {
        input.asSlice();
    }
}
`,
	}
	for i := range 2 * maxGuessedImporters {
		files[fmt.Sprintf("contracts/token/Token%d.sol", i)] = fmt.Sprintf(`import {Bytes} from "../utils/Bytes.sol";

contract Token%d {
    function cut(bytes memory input) public pure {
        input.splice(1);
    }
}
`, i)
	}
	write := func(t *testing.T, dir string, without string) {
		t.Helper()
		for name, content := range files {
			if name == without {
				continue
			}
			path := filepath.Join(dir, filepath.FromSlash(name))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			writeFile(t, path, content)
		}
	}
	links := func(g graph.Store) []string {
		var out []string
		for _, e := range g.AllEdges() {
			if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeImports {
				out = append(out, fmt.Sprintf("%s:%d %s -> %s (%s)", e.From, e.Line, e.Kind, e.To, e.Origin))
			}
		}
		sort.Strings(out)
		return out
	}
	fresh := func(t *testing.T, without string) []string {
		t.Helper()
		dir := t.TempDir()
		write(t, dir, without)
		idx, _ := newSQLiteIndexer(t)
		idx.SetRootPath(dir)
		_, err := idx.Index(dir)
		require.NoError(t, err)
		return links(idx.Graph())
	}
	const testSlice = "test/utils/Memory.t.sol::testSlice:9 calls -> "
	const derived = "contracts/Derived.sol::run:5 calls -> "
	const memorySlice = "contracts/utils/Memory.sol::slice (ast_inferred)"
	whole, without := fresh(t, ""), fresh(t, bytesFile)
	require.Contains(t, whole, "contracts/token/Token9.sol:1 imports -> "+bytesFile+" (ast_resolved)")
	require.Contains(t, whole, "test/utils/Memory.t.sol::testNamed:13 calls -> "+bytesFile+"::slice (ast_inferred)")
	require.Contains(t, whole, testSlice+"unresolved::slice ()", "both imported libraries declare slice")
	require.Contains(t, whole, derived+"unresolved::slice ()")
	require.Contains(t, without, testSlice+memorySlice)
	require.Contains(t, without, derived+memorySlice)

	dir := t.TempDir()
	write(t, dir, "")
	idx, _ := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	require.Equal(t, whole, links(idx.Graph()))

	// Without Base.sol, Derived.sol and Leaf.sol no longer reach the libraries.
	const baseFile = "contracts/Base.sol"
	for name, want := range map[string][]string{bytesFile: without, baseFile: fresh(t, baseFile)} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.Remove(path))
		_, err = idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		require.Equal(t, want, links(idx.Graph()), "after deleting %s", name)

		writeFile(t, path, files[name])
		_, err = idx.IncrementalReindexPaths(dir, []string{path})
		require.NoError(t, err)
		require.Equal(t, whole, links(idx.Graph()), "after restoring %s", name)
	}
}
