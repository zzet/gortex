//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const (
	sharedOwnersFile = "CODEOWNERS"
	sharedOwnerRules = "* @core dev@example.com\nOnly.py @solo\n"
)

func licensedJava(class string, moreMethods ...string) string {
	out := "// SPDX-License-Identifier: MIT\npackage app;\n\nclass " + class + " {\n"
	for _, method := range append([]string{"run"}, moreMethods...) {
		out += "    void " + method + "() {\n    }\n"
	}
	return out + "}\n"
}

func licensedPython(function string) string {
	return "# SPDX-License-Identifier: MIT\ndef " + function + "():\n    pass\n"
}

// ownersAndLicenses lists the license and owner nodes with every link of theirs.
func (r *annotationRepo) ownersAndLicenses() []string {
	var out []string
	for _, n := range r.store.AllNodes() {
		if n.Kind == graph.KindLicense || n.Kind == graph.KindTeam {
			out = append(out, fmt.Sprintf("node %s %s @%s:%d-%d %s %v", n.ID, n.Name, n.FilePath, n.StartLine, n.EndLine, n.Language, n.Meta))
		}
	}
	for _, e := range r.store.AllEdges() {
		if e.Kind == graph.EdgeOwns || e.Kind == graph.EdgeLicensedAs {
			out = append(out, fmt.Sprintf("%s %s -> %s @%s:%d", e.Kind, e.From, e.To, e.FilePath, e.Line))
		}
	}
	slices.Sort(out)
	return out
}

func (r *annotationRepo) requireFreshOwners(step string) {
	r.t.Helper()
	require.Equal(r.t, newAnnotationRepo(r.t, r.sqlite, r.files).ownersAndLicenses(), r.ownersAndLicenses(), step)
}

func TestSharedOwnerAndLicenseSurviveSaves(t *testing.T) {
	for _, sqlite := range []bool{false, true} {
		for _, single := range []bool{false, true} {
			t.Run(fmt.Sprintf("sqlite=%t/single=%t", sqlite, single), func(t *testing.T) {
				r := newAnnotationRepo(t, sqlite, map[string]string{
					sharedOwnersFile: sharedOwnerRules,
					"First.java":     licensedJava("First"),
					"Second.py":      licensedPython("second"),
					"Third.java":     licensedJava("Third"),
					"Only.py":        "def only():\n    pass\n",
				})
				// Four nodes (three owners, one license), three links per
				// licensed file and the one of Only.py.
				require.GreaterOrEqual(t, len(r.ownersAndLicenses()), 4+3*3+1)
				save := func(step, name, content string) {
					t.Helper()
					switch {
					case !single:
						r.saveBatch(map[string]string{name: content})
					case content == "":
						r.deleteSingle(name)
					default:
						r.saveSingle(name, content)
					}
					r.requireFreshOwners(step)
				}
				save("first", "First.java", r.files["First.java"]+"// note\n")
				save("first twice", "First.java", r.files["First.java"]+"// note\n")
				save("function added", "First.java", licensedJava("First", "more"))
				save("second", "Second.py", r.files["Second.py"]+"# note\n")
				save("third", "Third.java", r.files["Third.java"]+"// note\n")
				save("license dropped", "First.java", "package app;\n\nclass First {\n}\n")
				save("license back", "First.java", licensedJava("First"))
				moved := r.files["First.java"]
				if single {
					r.deleteSingle("First.java")
					r.saveSingle("Zeta.java", moved)
				} else {
					r.saveBatch(map[string]string{"First.java": "", "Zeta.java": moved})
				}
				r.requireFreshOwners("first renamed to the largest path")
				r.saveBatch(map[string]string{"Second.py": r.files["Second.py"] + "# more\n", "Third.java": "package app;\n\nclass Third {\n}\n"})
				r.requireFreshOwners("two files in one batch")
				save("second deleted", "Second.py", "")
				save("third deleted", "Third.java", "")
				save("last license dropped", "Zeta.java", "package app;\n\nclass First {\n}\n")
				for _, n := range r.store.AllNodes() {
					require.NotEqual(t, graph.KindLicense, n.Kind, n.ID)
				}
				require.NotNil(t, r.store.GetNode("repo/team::solo"))
				save("last file of an owner deleted", "Only.py", "")
				require.Nil(t, r.store.GetNode("repo/team::solo"))
				require.NotNil(t, r.store.GetNode("repo/team::core"))
			})
		}
	}
}

// Blame gives an owner known by email the links of what that person wrote. A
// save must not drop those of the other files.
func TestSharedOwnerKeepsAuthoredLinksOfOtherFiles(t *testing.T) {
	for _, tc := range []struct{ name, rules string }{
		{"owns-both", "*.java dev@example.com\n*.py dev@example.com\n"},
		{"owns-only-edited-file", "*.java dev@example.com\n"},
	} {
		for _, sqlite := range []bool{false, true} {
			for _, single := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/sqlite=%t/single=%t", tc.name, sqlite, single), func(t *testing.T) {
					r := newAnnotationRepo(t, sqlite, map[string]string{
						sharedOwnersFile: tc.rules,
						"First.java":     licensedJava("First"),
						"Second.py":      licensedPython("second"),
					})
					link := &graph.Edge{From: "repo/team::dev@example.com", To: "repo/Second.py::second", Kind: graph.EdgeAuthored, FilePath: "repo/Second.py", Line: 2}
					require.NotNil(t, r.store.GetNode(link.From))
					require.NotNil(t, r.store.GetNode(link.To))
					r.store.AddEdge(link)
					updated := licensedJava("First", "more")
					if single {
						r.saveSingle("First.java", updated)
					} else {
						r.saveBatch(map[string]string{"First.java": updated})
					}
					r.requireFreshOwners("saved")
					require.True(t, slices.ContainsFunc(r.store.GetOutEdges(link.From), func(e *graph.Edge) bool {
						return e.Kind == graph.EdgeAuthored && e.To == link.To
					}))
				})
			}
		}
	}
}

func TestSharedOwnerAndLicenseSurviveWorktreeEdits(t *testing.T) {
	f, _, l := mcpChainFixture(t, map[string]string{
		"go.mod":         "module example.com/fixture\n\ngo 1.24\n",
		sharedOwnersFile: "*.java @core\nOnly.java @solo\n",
		"a/First.java":   licensedJava("First"),
		"b/Second.java":  licensedJava("Second"),
		"c/Third.java":   licensedJava("Third"),
		"d/Only.java":    licensedJava("Only"),
	}, false)
	steps := []struct{ label, path, source string }{
		{"first", "a/First.java", licensedJava("First") + "// note\n"},
		{"function added", "a/First.java", licensedJava("First", "more")},
		{"license dropped", "a/First.java", "class First {\n}\n"},
		{"second", "b/Second.java", licensedJava("Second") + "// note\n"},
		{"first deleted", "a/First.java", ""},
		{"last file of an owner deleted", "d/Only.java", ""},
	}
	for _, step := range steps {
		out := mcpEdit(t, l, f, func() {
			if step.source == "" {
				require.NoError(t, os.Remove(filepath.Join(f.worktree, step.path)))
				return
			}
			builderWriteFile(t, f.worktree, step.path, step.source)
		})
		require.NotNil(t, LastEditDeltaReport(), step.label)
		view := chainMaterialize(t, f)
		links, solo := 0, false
		for _, n := range view.Reader.AllNodes() {
			if n.Kind == graph.KindTeam {
				links += len(view.Reader.GetOutEdges(n.ID))
				solo = solo || n.Name == "@solo"
			}
		}
		require.Positive(t, links, step.label)
		require.Equal(t, step.path != "d/Only.java", solo, step.label)
		var changed []string
		if step.source != "" {
			changed = []string{step.path}
		}
		kindParityCheck(t, "shared-owner/"+step.label, f.worktree, view.Reader,
			generationCovered(t, f.store, out.DirtyGenerationID), changed)
		view.Close()
	}
}
