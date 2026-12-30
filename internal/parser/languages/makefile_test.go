package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestMakefileExtractor_Basics(t *testing.T) {
	src := []byte(`include config.mk

CC := gcc
CFLAGS = -O2

all: build test

build:
	$(CC) $(CFLAGS) -o app main.c

test: build
	./app --test

define greet
echo hello
endef
`)
	e := NewMakefileExtractor()
	require.Equal(t, "makefile", e.Language())

	res, err := e.Extract("Makefile", src)
	require.NoError(t, err)

	var gotAll, gotBuild, gotCC, gotGreet bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "all":
			gotAll = true
		case "build":
			gotBuild = true
		case "CC":
			gotCC = true
		case "greet":
			gotGreet = true
		}
	}
	var gotImport bool
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::config.mk" {
			gotImport = true
		}
	}
	assert.True(t, gotAll)
	assert.True(t, gotBuild)
	assert.True(t, gotCC)
	assert.True(t, gotGreet)
	assert.True(t, gotImport)
}

func TestMakefileExtractor_IncludeFiles(t *testing.T) {
	src := []byte("include manifest.mk\n" +
		"include $(dir $(lastword $(MAKEFILE_LIST)))manifest.mk\n" +
		"include $(wildcard $(CACHE_ROOT)/**/*.d)\n" +
		"-include $(DEP) \\\n" +
		"  tail.mk # note: other.mk\n" +
		"sinclude $(ROOT)/rules.mk a.mk b.mk\n" +
		"include = x\n" +
		"include\tspaced.mk\t\n" +
		"include stars\\#1.mk\n" +
		"include inline.mk # other.mk\n" +
		"include crlf.mk\r\n" +
		"include one.mk \\\r\n  two.mk # x\r\n" +
		"include $(ROOT)/conf/$(ARCH).mk\n" +
		"include conf-$(ARCH).mk\n" +
		"DEP = a\n" +
		"include\n" +
		"CFLAGS = -O2\n")
	res, err := NewMakefileExtractor().Extract("Makefile", src)
	require.NoError(t, err)
	var got []string
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports {
			got = append(got, ed.To)
		}
	}
	assert.Equal(t, []string{
		"unresolved::import::manifest.mk",
		"unresolved::import::tail.mk",
		"unresolved::import::$(ROOT)/rules.mk",
		"unresolved::import::a.mk",
		"unresolved::import::b.mk",
		"unresolved::import::spaced.mk",
		"unresolved::import::stars#1.mk",
		"unresolved::import::inline.mk",
		"unresolved::import::crlf.mk",
		"unresolved::import::one.mk",
		"unresolved::import::two.mk",
		"unresolved::import::$(ROOT)/conf/$(ARCH).mk",
	}, got)
}

func TestMakefileExtractor_EmptyInput(t *testing.T) {
	res, err := NewMakefileExtractor().Extract("Makefile", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

func TestMakefileExtractor_RecipeCallEdges(t *testing.T) {
	src := []byte("build:\n\tgo build ./...\n\n" +
		"all: build test\n\t$(MAKE) lint\n\t@make build\n\n" +
		"test:\n\tgo test ./...\n\n" +
		"lint:\n\tgolangci-lint run\n")
	e := NewMakefileExtractor()
	result, err := e.Extract("Makefile", src)
	if err != nil {
		t.Fatal(err)
	}

	calls := map[string]bool{}
	for _, edge := range result.Edges {
		if edge.Kind == graph.EdgeCalls && edge.From == "Makefile::all" {
			calls[edge.To] = true
		}
	}
	for _, want := range []string{"Makefile::lint", "Makefile::build"} {
		if !calls[want] {
			t.Errorf("expected call edge all → %s, got %v", want, calls)
		}
	}

	// `golangci-lint run` shouldn't produce a call edge — it's an
	// external command, not a make target.
	for _, edge := range result.Edges {
		if edge.Kind == graph.EdgeCalls && edge.From == "Makefile::lint" {
			t.Errorf("unexpected call from lint: %v", edge)
		}
	}
}

func TestMakefileExtractor_MakeCallWithOptions(t *testing.T) {
	for cmd, linked := range map[string]bool{
		"$(MAKE) --no-print-directory build":     true,
		"$(MAKE) V=1 build":                      true,
		"${MAKE} -s CC=gcc FLAGS=\"-O2\" build":  true,
		"make -j4 build":                         true,
		"make -j 4 build":                        true,
		"$(MAKE) -C sub build":                   false,
		"$(MAKE) -sC sub build":                  false,
		"$(MAKE) --directory=sub build":          false,
		"make -f other.mk build":                 false,
		"make --file other.mk build":             false,
		"$(MAKE) FLAGS=\"-O2 build\" clean":      false,
		"$(MAKE) DEPS=$(filter-out build x) all": false,
		"$(MAKE) -s; build -f out":               false,
		"$(MAKE) -s| build":                      false,
		"$(MAKE) V=1&& build":                    false,
		"make-docs --fast build":                 false,
	} {
		src := "all:\n\t" + cmd + "\n\nbuild:\n\tgo build ./...\n"
		result, err := NewMakefileExtractor().Extract("Makefile", []byte(src))
		require.NoError(t, err)

		calls := edgesOfKind(result.Edges, graph.EdgeCalls)
		if !linked {
			assert.Empty(t, calls, cmd)
			continue
		}
		if assert.Len(t, calls, 1, cmd) {
			assert.Equal(t, "Makefile::all", calls[0].From, cmd)
			assert.Equal(t, "Makefile::build", calls[0].To, cmd)
		}
	}
}
