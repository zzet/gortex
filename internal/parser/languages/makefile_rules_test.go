package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestMakefileExtractorRecordsEveryTargetOfARule(t *testing.T) {
	src := "all:\n\t$(MAKE) distclean\nclean distclean: tidy\n\t$(MAKE) tidy\n\ntidy:\n\techo tidy\n"
	res, err := NewMakefileExtractor().Extract("Makefile", []byte(src))
	require.NoError(t, err)

	lines := map[string][2]int{}
	for _, n := range nodesOfKind(res.Nodes, graph.KindFunction) {
		lines[n.Name] = [2]int{n.StartLine, n.EndLine}
	}
	assert.Equal(t, [2]int{3, 5}, lines["clean"])
	assert.Equal(t, [2]int{3, 5}, lines["distclean"])

	var calls []string
	for _, e := range edgesOfKind(res.Edges, graph.EdgeCalls) {
		calls = append(calls, e.From+" -> "+e.To)
	}
	// `all` calls distclean, and no longer takes over the shared recipe.
	assert.ElementsMatch(t, []string{
		"Makefile::all -> Makefile::distclean",
		"Makefile::clean -> Makefile::tidy",
		"Makefile::distclean -> Makefile::tidy",
	}, calls)
}

func TestMakefileExtractorReadsPrefixedVariables(t *testing.T) {
	src := "export CC := gcc\noverride CFLAGS += -g\nprivate X ?= 1\nexport override Y = 2\n"
	res, err := NewMakefileExtractor().Extract("Makefile", []byte(src))
	require.NoError(t, err)

	var vars []string
	for _, n := range nodesOfKind(res.Nodes, graph.KindVariable) {
		vars = append(vars, n.Name)
	}
	assert.ElementsMatch(t, []string{"CC", "CFLAGS", "X", "Y"}, vars)
}

func TestMakefileExtractorAddsNothingFromText(t *testing.T) {
	for name, src := range map[string]string{
		"a define body":                      "define usage\nRun one of these: build\nexport A = 1\nendef\n",
		"a continued line":                   "\techo \\\nfoo bar: baz\n\techo \\\nexport A=1\n",
		"a variable set for several targets": "a b: export CC = clang\n",
		"a directive":                        "vpath x.c src:lib\n",
	} {
		t.Run(name, func(t *testing.T) {
			res, err := NewMakefileExtractor().Extract("Makefile", []byte(src))
			require.NoError(t, err)

			for _, n := range res.Nodes {
				assert.Contains(t, []string{"Makefile", "usage"}, n.Name)
			}
		})
	}
}

func TestMakefileExtractorPrefixedVariableKeepsTheTarget(t *testing.T) {
	src := "export test = 1\nall:\noverride FOO = bar\n\t$(MAKE) test\ntest:\n\techo\n"
	res, err := NewMakefileExtractor().Extract("Makefile", []byte(src))
	require.NoError(t, err)

	var functions []string
	for _, n := range nodesOfKind(res.Nodes, graph.KindFunction) {
		functions = append(functions, n.Name)
	}
	assert.ElementsMatch(t, []string{"all", "test"}, functions)
	calls := edgesOfKind(res.Edges, graph.EdgeCalls)
	require.Len(t, calls, 1)
	assert.Equal(t, "Makefile::all", calls[0].From)
}

// A target that only a shared rule names is added with care: nothing that
// could be wrong comes with it.
func TestMakefileExtractorSharedRuleLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		src            string
		targets, calls []string
	}{
		"an override define is text": {
			src:     "override define T\nclean distclean:\nendef\n",
			targets: nil,
		},
		"a computed variable name is no rule": {
			src: "bin tests: $(FLAG) += -g\n",
		},
		"the recipe ends at the next unindented line": {
			src:     "clean distclean:\n\trm x\n%.o: %.c\n\t$(MAKE) prepare\nprepare:\n",
			targets: []string{"clean", "distclean", "prepare"},
		},
		"a variable keeps its name": {
			src:     "clean = rm -f\nclean distclean:\n\t$(MAKE) distclean\n",
			targets: []string{"distclean"},
		},
		"a conditional stays in the recipe": {
			src:     "all:\nall check:\nifdef CI\n\t$(MAKE) verify\nendif\nverify:\n",
			targets: []string{"all", "check", "verify"},
			// The recipe belongs to both, and no longer to the empty `all:`
			// rule alone.
			calls: []string{"Makefile::all -> Makefile::verify", "Makefile::check -> Makefile::verify"},
		},
		"a shell command is no call": {
			src:     "all:\n\tinstall -m 755 a b\n\t$(MAKE) uninstall\ninstall uninstall:\n",
			targets: []string{"all", "install", "uninstall"},
			calls:   []string{"Makefile::all -> Makefile::uninstall"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := NewMakefileExtractor().Extract("Makefile", []byte(tc.src))
			require.NoError(t, err)

			var targets, calls []string
			for _, n := range nodesOfKind(res.Nodes, graph.KindFunction) {
				if n.Name != "T" {
					targets = append(targets, n.Name)
				}
			}
			for _, e := range edgesOfKind(res.Edges, graph.EdgeCalls) {
				calls = append(calls, e.From+" -> "+e.To)
			}
			assert.ElementsMatch(t, tc.targets, targets)
			assert.ElementsMatch(t, tc.calls, calls)
		})
	}
}
