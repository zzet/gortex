package resolver

import (
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// buildGraphFromDartSources mirrors buildGraphFromSources for .dart inputs.
func buildGraphFromDartSources(t *testing.T, files map[string]string) graph.Store {
	t.Helper()
	g := graph.New()
	dart := languages.NewDartExtractor()
	for path, src := range files {
		// The indexer materializes a file node per source file; the resolver
		// maps an import edge target to a file through that node.
		g.AddNode(&graph.Node{
			ID:       path,
			Kind:     graph.KindFile,
			Name:     path,
			FilePath: path,
			Language: "dart",
		})
		r, err := dart.Extract(path, []byte(src))
		if err != nil {
			t.Fatalf("dart extract %s: %v", path, err)
		}
		for _, n := range r.Nodes {
			g.AddNode(n)
		}
		for _, e := range r.Edges {
			g.AddEdge(e)
		}
	}
	return g
}

// TestImportEvidence_ResolvesBareDartCalls pins import-evidence binding for
// Dart: `import '../core/util.dart'` puts the library's top-level names in
// scope, exactly like an ES module import, so a bare call must bind to the
// single importable candidate in the caller's imported files instead of
// falling through the Go-shaped locality cascade (which loses cross-package
// Dart calls that live in a sibling directory).
func TestImportEvidence_ResolvesBareDartCalls(t *testing.T) {
	cases := []struct {
		name     string
		files    map[string]string
		callerID string
		callLine int
		wantTo   string
		// forbidTo, when set, is a candidate the call must not bind to.
		forbidTo string
		// wantUnresolved requires the call to stay a placeholder.
		wantUnresolved bool
	}{
		{
			// The reported bug: callee in lib/core, caller in lib/screens,
			// joined by a relative import. The name is unique repo-wide and
			// the import edge lands on the callee's file, so the call must
			// bind. Before the fix it stayed `unresolved::*.titleWithoutArtist`.
			name: "cross-package bare call binds through the import",
			files: map[string]string{
				"lib/core/util.dart": `String titleWithoutArtist(String title, String artist) {
  if (artist.isEmpty) return title;
  return title.replaceAll(' - $artist', '');
}
`,
				"lib/screens/home.dart": `import '../core/util.dart';

class Home {
  String go(String t) {
    return titleWithoutArtist(t, 'a');
  }
}
`,
			},
			callerID: "lib/screens/home.dart::Home.go",
			callLine: 5,
			wantTo:   "lib/core/util.dart::titleWithoutArtist",
		},
		{
			// Same-file declarations keep winning: a helper defined in the
			// caller's own file shadows nothing, it simply is the target.
			name: "own-file definition still wins",
			files: map[string]string{
				"lib/core/util.dart": `String titleWithoutArtist(String title, String artist) => title;
`,
				"lib/screens/home.dart": `import '../core/util.dart';

String titleWithoutArtist(String title, String artist) => title;

class Home {
  String go(String t) {
    return titleWithoutArtist(t, 'a');
  }
}
`,
			},
			callerID: "lib/screens/home.dart::Home.go",
			callLine: 7,
			wantTo:   "lib/screens/home.dart::titleWithoutArtist",
		},
		{
			// Two imported libraries both define the name: the import
			// statement alone cannot arbitrate, so the call stays refused
			// exactly like the no-import case.
			name: "ambiguous imported candidates still refuse",
			files: map[string]string{
				"lib/a/one.dart": `String pick(String s) => s;
`,
				"lib/b/two.dart": `String pick(String s) => s;
`,
				"lib/screens/home.dart": `import '../a/one.dart';
import '../b/two.dart';

class Home {
  String go(String t) {
    return pick(t);
  }
}
`,
			},
			callerID:       "lib/screens/home.dart::Home.go",
			callLine:       6,
			wantUnresolved: true,
		},
		{
			// No import at all: importing a sibling is what makes a name
			// visible in Dart, so the call keeps today's refusal.
			name: "no import evidence refuses",
			files: map[string]string{
				"lib/core/util.dart": `String pick(String s) => s;
`,
				"lib/screens/home.dart": `class Home {
  String go(String t) {
    return pick(t);
  }
}
`,
			},
			callerID:       "lib/screens/home.dart::Home.go",
			callLine:       3,
			wantUnresolved: true,
		},
		{
			// The idiomatic Flutter form. `package:<name>/<rest>` names a
			// path under the package's lib/, so it must resolve against the
			// lib/ root rather than the caller's directory.
			name: "package import binds across lib/",
			files: map[string]string{
				"app/lib/core/util.dart": `String artistOf(String title) => title;
`,
				"app/lib/screens/home.dart": `import 'package:app/core/util.dart';

class Home {
  String go(String t) {
    return artistOf(t);
  }
}
`,
			},
			callerID: "app/lib/screens/home.dart::Home.go",
			callLine: 5,
			wantTo:   "app/lib/core/util.dart::artistOf",
		},
		{
			// A third-party package has no file in the index, so the name
			// stays out of scope instead of latching onto a same-named
			// in-repo symbol.
			name: "third-party package import refuses",
			files: map[string]string{
				"app/lib/core/util.dart": `String formatBytes(int n) => '$n';
`,
				"app/lib/screens/home.dart": `import 'package:intl/intl.dart';

class Home {
  String go(int n) {
    return formatBytes(n);
  }
}
`,
			},
			callerID:       "app/lib/screens/home.dart::Home.go",
			callLine:       5,
			wantUnresolved: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := buildGraphFromDartSources(t, tc.files)
			New(g).ResolveAll()

			got := callEdgeTo(g, tc.callerID, tc.callLine)
			if got == "" {
				t.Fatalf("no call edge from %s at line %d", tc.callerID, tc.callLine)
			}
			if tc.wantTo != "" && got != tc.wantTo {
				t.Errorf("call resolved to %q, want %q", got, tc.wantTo)
			}
			if tc.forbidTo != "" && got == tc.forbidTo {
				t.Errorf("call mis-resolved to forbidden candidate %q", tc.forbidTo)
			}
			if tc.wantUnresolved && !strings.HasPrefix(got, "unresolved::") {
				t.Errorf("call resolved to %q, expected it to stay unresolved", got)
			}
		})
	}
}
