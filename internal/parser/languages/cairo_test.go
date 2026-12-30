package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestCairoExtractor_Basics(t *testing.T) {
	src := []byte(`use starknet::ContractAddress;
use core::array::ArrayTrait;

mod storage {
    struct Balance {
        amount: u256,
    }
}

trait Greeter {
    fn greet(self: @Balance) -> felt252;
}

#[external]
fn transfer(to: ContractAddress, amount: u256) {
    // ...
}
`)
	e := NewCairoExtractor()
	require.Equal(t, "cairo", e.Language())

	res, err := e.Extract("token.cairo", src)
	require.NoError(t, err)

	var gotStorage, gotBalance, gotGreeter, gotTransfer bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "storage":
			gotStorage = true
		case "Balance":
			gotBalance = true
		case "Greeter":
			gotGreeter = true
		case "transfer":
			gotTransfer = true
		}
	}
	var gotImport bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::starknet::ContractAddress" {
			gotImport = true
		}
	}
	assert.True(t, gotStorage)
	assert.True(t, gotBalance)
	assert.True(t, gotGreeter)
	assert.True(t, gotTransfer)
	assert.True(t, gotImport)
}

func TestCairoExtractor_EmptyInput(t *testing.T) {
	res, err := NewCairoExtractor().Extract("e.cairo", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestCairoExtractor_GroupedUseImportsEachName(t *testing.T) {
	src := []byte("use starknet::ContractAddress;\n" +
		"use core::hash::{HashStateTrait, HashStateExTrait as Ex};\n" +
		"use snforge_std::{\n" +
		"    // the spy\n" +
		"    EventSpyAssertionsTrait, /* inline */ EventSpyQueue as EventSpy,\n" +
		"    cheatcodes::{start_cheat, stop_cheat::{Self, one}},\n" +
		"};\n" +
		"    use core::array::*;\n" +
		"use core::{Self as c, option::Option};\n" +
		"use a::{self, b};\r\n" +
		"use a::b::{self as m};\r\n" +
		"use dangling::{open, \n")
	res, err := NewCairoExtractor().Extract("a.cairo", src)
	require.NoError(t, err)
	type imp struct {
		to   string
		line int
	}
	var got []imp
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			got = append(got, imp{ed.To, ed.Line})
		}
	}
	p := "unresolved::import::"
	assert.Equal(t, []imp{
		{p + "starknet::ContractAddress", 1},
		{p + "core::hash::HashStateTrait", 2},
		{p + "core::hash::HashStateExTrait", 2},
		{p + "snforge_std::EventSpyAssertionsTrait", 3},
		{p + "snforge_std::EventSpyQueue", 3},
		{p + "snforge_std::cheatcodes::start_cheat", 3},
		{p + "snforge_std::cheatcodes::stop_cheat", 3},
		{p + "snforge_std::cheatcodes::stop_cheat::one", 3},
		{p + "core::array", 8},
		{p + "core", 9},
		{p + "core::option::Option", 9},
		{p + "a", 10},
		{p + "a::b", 10},
		{p + "a::b", 11},
		{p + "dangling::open", 12},
	}, got)
}
