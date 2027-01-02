package indexer

import (
	"sort"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
)

// importParityFixture is a repository whose import shapes are the ones the
// cascade resolves differently: a package-shaped specifier with two same-named
// directories, a Python one whose candidates straddle a top-level directory, a
// relative one, a bare JS/TS one with no entry point, a bare JS/TS one with two
// entry points, a monorepo barrel, and a C++ translation unit.
var importParityFixture = map[string]string{
	"go.mod": "module example.com/fixture\n\ngo 1.24\n",

	// A. A package-shaped Go specifier. `example.com/fixture/util` spells out
	// util/, and internal/util/ merely shares its last path component — but
	// the resolver has no rule that prefers one over the other, so both are
	// candidates and both have to be placed.
	"core.go": `package fixture

import "example.com/fixture/util"

func Compute() int { return util.Helper() }
`,
	"util/helper.go": `package util

func Helper() int { return 1 }
`,
	"internal/util/helper.go": `package util

func Other() int { return 2 }
`,

	// B. The same shape in Python, with one candidate directory at the
	// repository root. The root one is what a prefixed exact-directory probe
	// short-circuits on, hiding deep/pyutil/ — which is the directory the
	// resolver was measured to bind.
	"app/main.py": `import pyutil


def go():
    return pyutil.run()
`,
	"pyutil/__init__.py": `def run():
    return 1
`,
	"deep/pyutil/__init__.py": `def run():
    return 2
`,

	// C. JS/TS. A relative specifier with a binding, a side-effect-only
	// relative specifier, a bare specifier whose name matches an in-repo
	// directory holding NO entry point, and a bare specifier with two
	// candidate directories that both hold one.
	"web/app.ts": `import { log } from 'shared/b/logger';
import { auth } from './auth';
import './cfg';
import { parse } from 'graphql';

export function run() { return log() + auth() + parse(); }
`,
	"web/auth.ts":                   "export function auth() { return 1; }\n",
	"web/cfg.ts":                    "export const closureOnlyCfg = 1;\n",
	"web/feature/graphql/schema.ts": "export function parse() { return 2; }\n",
	"a/logger/index.ts":             "export function log() { return 1; }\n",
	"b/logger/index.ts":             "export function log() { return 2; }\n",

	// C2. The relative MISS. deep/ holds no `auth` module at all, so the
	// resolver's relative arm returns "" (resolveJSTSImportTarget,
	// jsts_imports.go:99-117) and resolveImport carries on to the cascade
	// with the raw `./auth` — where lastPathComponent is `auth`, bareJSTS is
	// false, and `consider` binds the first misc/auth/ candidate it reaches
	// (resolver.go:3906, :3766, :3815-3822). A closure that treats the join
	// as terminal places nothing here and DROPS whatever the resolver bound.
	// misc/auth/ carries a sibling beside its barrel so the placement has to
	// be the whole candidate directory, not the entry point alone.
	"deep/app.ts": `import { auth } from './auth';

export function boot() { return auth(); }
`,
	"misc/auth/index.ts": "export { auth } from './side';\n",
	"misc/auth/side.ts":  "export function auth() { return 7; }\n",

	// C3. The relative HIT onto a directory barrel, with a same-named
	// decoy directory elsewhere. The join answers, so the cascade is never
	// reached and `other/local/` must NOT be placed — this is the narrowing
	// the relative arm buys, and it has to survive the miss fall-through.
	"local/app.ts": `import { here } from './local';

export function boot() { return here(); }
`,
	"local/local/index.ts": "export { here } from './impl';\n",
	"local/local/impl.ts":  "export function here() { return 8; }\n",
	"other/local/index.ts": "export function here() { return 9; }\n",

	// C4. The relative miss the JOIN nevertheless reaches — a JS/TS importer
	// whose sibling carries a NON-JS/TS extension. probeJSTSFile
	// (jsts_imports.go:156-200) probes only jsTSImportExts, so `mixed/svc.py`
	// is invisible to it: resolveJSTSImportTarget returns "" and resolveImport
	// carries on to the cascade, where lastDirIndex["svc"] offers svcdir/svc/.
	// A closure that answers on the wider closureModuleProbes list (which
	// carries `.py` so that what resolveRelativeImports binds in its own later
	// pass is still PLACED) suppresses that cascade and drops the binding.
	"mixed/app.ts": `import './svc';

export function boot() { return 1; }
`,
	"mixed/svc.py":        "def svc():\n    return 1\n",
	"svcdir/svc/index.ts": "export { svc } from './side';\n",
	"svcdir/svc/side.ts":  "export function svc() { return 2; }\n",

	// C5. The same miss for the other half of the resolver's precondition:
	// a NON-JS/TS importer. resolveJSTSImportTarget rejects the caller
	// outright (jsts_imports.go:99-101), so the relative arm can never
	// terminate resolveImport for it and the cascade is always reached —
	// no matter how well the join itself probes. For ordinary Ruby require, the sibling is exactly
	// the join a language-blind arm would answer on.
	"rb/app.rb": "require './svc2'\n\ndef run\n  1\nend\n",
	// …and its JS/TS neighbour, which fails the OTHER half: the caller is
	// JS/TS but the probe set is not, so the join still cannot answer.
	"rb/app.ts": `import './svc2';

export function boot() { return 1; }
`,
	"rb/svc2.rb":            "def svc2\n  1\nend\n",
	"svcdir2/svc2/index.ts": "export { svc2 } from './side';\n",
	"svcdir2/svc2/side.ts":  "export function svc2() { return 3; }\n",

	// C6. The importer-language precondition ALONE, with the probe-set half
	// held constant: a non-JS/TS importer whose relative join lands squarely
	// on a JS/TS file. probeJSTSFile would answer for that stem — but
	// resolveJSTSImportTarget never runs it, because it rejects the caller
	// first (jsts_imports.go:99-101). So resolveImport still reaches the
	// cascade and binds a svcdir3/svc3/ candidate. Without C6 the language
	// precondition is unobservable: every other non-JS/TS importer in this
	// fixture joins onto a non-JS/TS sibling, which the probe set rejects on
	// its own.
	"rbjs/app.rb":           "require './svc3'\n\ndef run\n  1\nend\n",
	"rbjs/svc3.ts":          "export function svc3() { return 4; }\n",
	"svcdir3/svc3/index.ts": "export { svc3 } from './side';\n",
	"svcdir3/svc3/side.ts":  "export function svc3() { return 5; }\n",

	// C7. probeJSTSFile's single-file-component EARLY RETURN, isolated. A
	// `.vue`/`.svelte`/`.astro` stem is probed verbatim and the case returns
	// right there (jsts_imports.go:168-174) — the stem is never extended with
	// a module extension and never probed as a directory barrel. `sfc/W.vue`
	// does not exist, so resolveJSTSImportTarget returns "" and resolveImport
	// reaches the cascade with the raw `./W.vue`, whose last component names
	// wdir/W.vue/.
	//
	// `sfc/W.vue.ts` is the trap: an arm that fell THROUGH the SFC case into
	// the `stem + ext` loop would answer on it — a file probeJSTSFile never
	// looks at — and suppress that cascade. Placing it is still right, the
	// way every closureModuleProbes hit is.
	"sfc/app.ts": `import './W.vue';

export function boot() { return 1; }
`,
	"sfc/W.vue.ts":        "export function widget() { return 6; }\n",
	"wdir/W.vue/index.ts": "export { widget } from './side';\n",
	"wdir/W.vue/side.ts":  "export function widget() { return 7; }\n",

	// D. The monorepo shape the entry-point rule must not break: a bare
	// specifier naming a directory that does hold an entry point. The whole
	// directory joins, barrel and sibling alike.
	"mono/app.ts": `import { emit } from 'barrel';

export function boot() { return emit(); }
`,
	"packages/app/barrel/index.ts": "export { emit } from './write';\n",
	"packages/app/barrel/write.ts": "export function emit() { return 3; }\n",

	// E. A C++ translation unit: an angle include whose name matches two
	// in-repo directories, and a quoted include of a real sibling header the
	// generic cascade leaves external.
	"native/main.cpp": `#include <vecs>
#include "helper.h"

int main() { return 0; }
`,
	"native/helper.h":    "#pragma once\nint helper();\n",
	"native/vecs/impl.h": "#pragma once\nint impl();\n",
	"extra/vecs/other.h": "#pragma once\nint other();\n",

	// F. The QUALIFIED-NAME arm (resolver.go:3961-3972), which runs ahead of
	// the whole cascade and binds a node by its QualName with no directory
	// involved — across language families. The Kubernetes extractor stamps
	// `<kind>/<name>` as the resource node's qualified name
	// (parser/languages/kubernetes.go:89), so a bare TypeScript specifier
	// spelled `Service/logger` binds the YAML resource node in k8s/svc.yaml.
	// Measured: the indexed graph carries
	// `imports repo/qual/app.ts -> repo/k8s::Service::_default::logger`.
	//
	// Neither cascade key names k8s/: dirIndex has no `Service/logger`
	// directory, and lastDirIndex["logger"] offers a/logger and b/logger — the
	// decoys that make the case non-vacuous. A cascade-only closure therefore
	// DROPS the file the resolver actually bound, which is why the arm is
	// mirrored rather than declared a superset-only residual.
	"qual/app.ts": `import { ping } from 'Service/logger';

export function boot() { return ping(); }
`,
	"k8s/svc.yaml": `apiVersion: v1
kind: Service
metadata:
  name: logger
spec:
  ports:
    - port: 80
`,

	// G. The relative-import PASS (relative_imports.go), whose specifiers carry
	// no `./` prefix and therefore reach neither the relative join nor the
	// cascade. Three shapes at once — a C-family quoted include of a
	// same-directory header (resolveCInclude, :96-149), a Python relative import
	// the extractor has already joined onto its package (resolvePython, :60-68),
	// and a PHP literal `require __DIR__ . '/lib.php'` (resolvePhpInclude,
	// :320-…).
	//
	// The closure mirrors NONE of them, and these files are what measures why:
	// every one of these imports is still `external::…` in the indexed fixture,
	// because resolveImport stamped that target on the edge (resolver.go:4123)
	// before the pass could test for the `unresolved::import::` prefix its
	// C-family and PHP arms require. NO DROP is checked against whatever the
	// real pass did, so the day it binds one of these the differential says so.
	"csame/main.cpp": `#include "sibling.h"

int csame() { return 0; }
`,
	"csame/sibling.h": "#pragma once\nint sibling();\n",
	"pypkg/__init__.py": `def pkg():
    return 0
`,
	"pypkg/app.py": `from . import leaf


def go():
    return leaf.run()
`,
	"pypkg/leaf.py": `def run():
    return 1
`,
	"phpdir/app.php": `<?php
require_once __DIR__ . '/lib.php';
`,
	"phpdir/lib.php": `<?php
function libfn() { return 1; }
`,

	// H. The npm-manifest gate (declaresExternalNpmDep, resolver.go:4000),
	// applied at :3907 to skip the cascade outright for a bare specifier the
	// importer's package.json declares a registry dependency. The closure reads
	// no manifest, so it keeps placing the in-repo directory — a SUPERSET, the
	// direction the closure is allowed to err in, and the differential is what
	// states that it stays a superset rather than becoming a drop.
	"npmapp/package.json": `{
  "name": "npmapp",
  "dependencies": { "lodashish": "^4.0.0" }
}
`,
	"npmapp/app.ts": `import { chunk } from 'lodashish';

export function boot() { return chunk(); }
`,
	"vendored/lodashish/index.ts": "export function chunk() { return 1; }\n",
}

// importParityCase commits the tree, indexes it whole, and returns the store
// alongside a closure walk reading that store as its base layer and the
// committed working tree as its target content.
func importParityCase(t *testing.T, tree map[string]string) (*store_sqlite.Store, *closureWalk) {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, tree)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "A")

	store := builderOpenStore(t, "oracle")
	builderIndex(t, store, dir)

	target, err := source.NewFilesystemSource(dir)
	if err != nil {
		t.Fatalf("NewFilesystemSource: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })

	walk := &closureWalk{
		b:   builderNewBuilder(store),
		req: BuildRequest{Base: store, Target: target, RootPath: dir, RepoPrefix: builderRepoPrefix},
	}
	return store, walk
}

// importParityVocabulary runs every fixture file through the production
// extraction, so the specifiers and their importer attribution are exactly
// what collectIntroduced hands importedFiles.
func importParityVocabulary(t *testing.T, walk *closureWalk, tree map[string]string) *closureRefs {
	t.Helper()
	present := make(map[string]struct{}, len(tree))
	rels := make([]string, 0, len(tree))
	for rel := range tree {
		present[rel] = struct{}{}
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	semantic := newBuilderSemanticTarget(present)
	refs := &closureRefs{
		names:    map[string]closureNameUse{},
		imports:  map[string]map[string]struct{}{},
		defines:  map[string]struct{}{},
		semantic: &semantic,
	}
	for _, rel := range rels {
		walk.extractInto(rel, refs)
	}
	if len(refs.imports) == 0 {
		t.Fatalf("the fixture produced no import specifiers at all — the differential would be vacuous")
	}
	return refs
}

func assertImportPlacement(t *testing.T, walk *closureWalk, spec string, callers, want []string) {
	t.Helper()
	got := append([]string(nil), walk.importedFiles(spec, callers)...)
	sort.Strings(got)
	sorted := append([]string(nil), want...)
	sort.Strings(sorted)
	if strings.Join(got, "\n") != strings.Join(sorted, "\n") {
		t.Errorf("importedFiles(%q, %v) = %v, want %v", spec, callers, got, sorted)
	}
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
