package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestCMakeApexV_StartLineAfterBlankLines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		extract parser.Extractor
		file    string
		src     string
		start   map[string]int
		imports []int
	}{
		{
			name:    "cmake",
			extract: NewCMakeExtractor(),
			file:    "CMakeLists.txt",
			src: `cmake_minimum_required(VERSION 3.20)

include(utils.cmake)


function(first arg)
endfunction()

macro(second)
endmacro()
`,
			start:   map[string]int{"first": 6, "second": 9},
			imports: []int{3},
		},
		{
			name:    "apex",
			extract: NewApexExtractor(),
			file:    "Vault.cls",
			src: `public class Vault {


    public Integer first() {
        return 1;
    }

    @AuraEnabled

    public static Integer second() {
        return 2;
    }
}
`,
			start: map[string]int{"Vault": 1, "first": 4, "second": 10},
		},
		{
			name:    "v",
			extract: NewVlangExtractor(),
			file:    "vault.v",
			src: `module vault

import os


struct Entry {
	amount int
}

fn deposit() {
}
`,
			start:   map[string]int{"Entry": 6, "deposit": 10},
			imports: []int{3},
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
			assert.Equal(t, tc.imports, imports)
		})
	}
}
