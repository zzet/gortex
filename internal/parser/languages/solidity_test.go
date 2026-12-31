package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestSolidityExtractor_ERC20Like(t *testing.T) {
	src := []byte(`// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

import "@openzeppelin/contracts/access/Ownable.sol";
import {IERC20} from "./IERC20.sol";

interface IFoo {
    function bar() external;
}

contract Token is Ownable {
    struct Holder { address who; uint256 amount; }
    enum State { Active, Paused }

    mapping(address => uint256) public balances;
    uint256 public totalSupply;

    event Transfer(address indexed from, address indexed to, uint256 value);

    modifier whenActive() {
        require(state == State.Active, "paused");
        _;
    }

    function mint(address to, uint256 amount) public whenActive {
        balances[to] += amount;
        totalSupply += amount;
        emit Transfer(address(0), to, amount);
    }

    function burn(uint256 amount) external {
        balances[msg.sender] -= amount;
        totalSupply -= amount;
    }
}
`)
	e := NewSolidityExtractor()
	require.Equal(t, "solidity", e.Language())

	res, err := e.Extract("Token.sol", src)
	require.NoError(t, err)

	var contracts, interfaces, structs, enums, methods, events, modifiers int
	for _, n := range res.Nodes {
		switch n.Kind {
		case graph.KindType:
			if n.Meta != nil {
				switch n.Meta["sol_kind"] {
				case "struct":
					structs++
				case "enum":
					enums++
				default:
					contracts++
				}
			}
		case graph.KindInterface:
			interfaces++
		case graph.KindMethod:
			if n.Meta != nil && n.Meta["sol_kind"] == "event" {
				events++
			} else if n.Meta != nil && n.Meta["sol_kind"] == "modifier" {
				modifiers++
			} else {
				methods++
			}
		}
	}

	assert.GreaterOrEqual(t, contracts, 1, "Token contract")
	assert.GreaterOrEqual(t, interfaces, 1, "IFoo interface")
	assert.GreaterOrEqual(t, structs, 1, "Holder")
	assert.GreaterOrEqual(t, enums, 1, "State")
	assert.GreaterOrEqual(t, methods, 2, "mint + burn (bar is in interface, also counts)")
	assert.GreaterOrEqual(t, events, 1)
	assert.GreaterOrEqual(t, modifiers, 1)

	imports := 0
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			imports++
		}
	}
	assert.GreaterOrEqual(t, imports, 2)
}

func TestSolidityExtractor_EmptyInput(t *testing.T) {
	res, err := NewSolidityExtractor().Extract("empty.sol", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestSolidityExtractor_NamesStartingLikeASizedType(t *testing.T) {
	src := []byte(`contract Vault {
    uint256 public interestRate;
    bytes32 public bytesRoot;

    function internalTransfer(uint256 amount) internal {}

    function pay(uint256 amount) public {
        internalTransfer(uint256(amount));
        uintToString(int8(1));
        bytesToHex(bytes32(bytesRoot));
    }
}
`)
	res, err := NewSolidityExtractor().Extract("Vault.sol", src)
	require.NoError(t, err)

	var variables, calls []string
	for _, n := range res.Nodes {
		if n.Kind == graph.KindVariable {
			variables = append(variables, n.Name)
		}
	}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls {
			calls = append(calls, e.To)
		}
	}
	assert.ElementsMatch(t, []string{"interestRate", "bytesRoot"}, variables)
	assert.ElementsMatch(t, []string{
		"unresolved::internalTransfer",
		"unresolved::uintToString",
		"unresolved::bytesToHex",
	}, calls)
}

func TestSolidityExtractor_KeywordsBeforeAParenthesisAreNoCalls(t *testing.T) {
	src := []byte(`contract Vault is Base, Guard {
    function get(uint256 id) public view override(Base, Guard) returns (uint256) {
        return min(id, type(uint256).max);
    }

    function pay(address to) public returns(bool) {
        try token.send(to) returns (bool ok) {
            return ok;
        } catch (bytes memory reason) {
            log(reason);
        }
    }
}
`)
	res, err := NewSolidityExtractor().Extract("Vault.sol", src)
	require.NoError(t, err)

	var calls []string
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls {
			calls = append(calls, e.To)
		}
	}
	assert.ElementsMatch(t, []string{"unresolved::min", "unresolved::send", "unresolved::log"}, calls)
}

func TestSolidityExtractor_CallNamesItsLibrary(t *testing.T) {
	src := []byte(`contract Vault {
    function run(bytes memory input) public {
        Memory.slice(input, 1);
        input.asSlice().trim(2);
        IERC20(token).transfer(to, 3);
        Types.Pool.settle(input);
        super.run(input);
        token.mint(to, 4);
        check(input);
    }
}
`)
	res, err := NewSolidityExtractor().Extract("Vault.sol", src)
	require.NoError(t, err)

	owners := map[string]any{}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls && e.Meta["receiver_name"] != nil {
			owners[e.To] = e.Meta["receiver_name"]
		}
	}
	assert.Equal(t, map[string]any{"unresolved::slice": "Memory"}, owners)
}
