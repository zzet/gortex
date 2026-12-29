package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestContractLanguages_StartLineAfterBlankLines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		extract parser.Extractor
		file    string
		src     string
		start   map[string]int
		imports int
	}{
		{
			name:    "solidity",
			extract: NewSolidityExtractor(),
			file:    "Vault.sol",
			src: `pragma solidity ^0.8.0;

import "./Base.sol";


contract Vault {

    struct Entry {
        uint256 amount;
    }

    function deposit() public {
    }
}
`,
			start:   map[string]int{"Vault": 6, "Entry": 8, "deposit": 12},
			imports: 3,
		},
		{
			name:    "move",
			extract: NewMoveExtractor(),
			file:    "vault.move",
			src: `module app::vault {

    use sui::coin;


    public struct Entry has store {
        amount: u64,
    }

    public fun deposit() {
    }
}
`,
			start:   map[string]int{"vault": 1, "Entry": 6, "deposit": 10},
			imports: 3,
		},
		{
			name:    "cairo",
			extract: NewCairoExtractor(),
			file:    "vault.cairo",
			src: `// vault

use core::array;


struct Entry {
    amount: u128,
}

fn deposit() {
}
`,
			start:   map[string]int{"Entry": 6, "deposit": 10},
			imports: 3,
		},
		{
			name:    "noir",
			extract: NewNoirExtractor(),
			file:    "vault.nr",
			src: `// vault

use dep::std;


struct Entry {
    amount: Field,
}

fn deposit() {
}
`,
			start:   map[string]int{"Entry": 6, "deposit": 10},
			imports: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := tc.extract.Extract(tc.file, []byte(tc.src))
			require.NoError(t, err)

			start := map[string]int{}
			for _, n := range res.Nodes {
				if _, ok := tc.start[n.Name]; ok && n.Kind != graph.KindFile {
					start[n.Name] = n.StartLine
				}
			}
			assert.Equal(t, tc.start, start)

			var imports []int
			for _, e := range res.Edges {
				if e.Kind == graph.EdgeImports {
					imports = append(imports, e.Line)
				}
			}
			assert.Equal(t, []int{tc.imports}, imports)
		})
	}
}
