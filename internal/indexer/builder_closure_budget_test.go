package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/reconcile"
)

// --- fixtures (§4.1) -----------------------------------------------------

// closureBudgetDeclaredTree: hub calls leaves functions spread over leaves
// files. The edit changes the hub body only, so every leaf is declared context
// and no leaf is a dependent.
func closureBudgetDeclaredTree(leaves int, edited bool) map[string]string {
	tree := make(map[string]string, leaves+1)
	var hub strings.Builder
	hub.WriteString("package dedicated\n\nfunc Hub() {\n")
	for i := range leaves {
		name := fmt.Sprintf("Leaf%04d", i)
		tree[fmt.Sprintf("leaf%04d.go", i)] = fmt.Sprintf("package dedicated\n\nfunc %s() {\n}\n", name)
		hub.WriteString("\t" + name + "()\n")
	}
	if edited {
		hub.WriteString("\tLeaf0000()\n")
	}
	hub.WriteString("}\n")
	tree["hub.go"] = hub.String()
	return tree
}

// closureBudgetDependentTree: leaves files call Hub. The edit changes Hub's
// signature, so every leaf is a reverse dependent.
func closureBudgetDependentTree(leaves int, edited bool) map[string]string {
	tree := make(map[string]string, leaves+1)
	if edited {
		tree["hub.go"] = "package dedicated\n\nfunc Hub(x, y int) int { return x + y }\n"
	} else {
		tree["hub.go"] = "package dedicated\n\nfunc Hub(x int) int { return x }\n"
	}
	for i := range leaves {
		tree[fmt.Sprintf("leaf%04d.go", i)] = fmt.Sprintf(
			"package dedicated\n\nfunc Caller%04d() int { return Hub(%d) }\n", i, i)
	}
	return tree
}

// closureBudgetMixedTree: hub defines Hub and calls leaves context functions;
// leaves leaf files call Hub. leaf000 also calls Helper000 in hop000.go, which
// no seed references. The signature edit makes every leaf a dependent and
// every context file declared; hop000.go is the post-cut forward-hop witness.
func closureBudgetMixedTree(leaves int, edited bool) map[string]string {
	tree := make(map[string]string, leaves*2+2)
	var hub strings.Builder
	if edited {
		hub.WriteString("package dedicated\n\nfunc Hub(x, y int) int {\n")
	} else {
		hub.WriteString("package dedicated\n\nfunc Hub(x int) int {\n")
	}
	for i := range leaves {
		ctxName := fmt.Sprintf("Ctx%03d", i)
		tree[fmt.Sprintf("ctx%03d.go", i)] = fmt.Sprintf("package dedicated\n\nfunc %s() int { return %d }\n", ctxName, i)
		hub.WriteString("\t_ = " + ctxName + "()\n")
	}
	if edited {
		hub.WriteString("\treturn x + y\n}\n")
	} else {
		hub.WriteString("\treturn x\n}\n")
	}
	tree["hub.go"] = hub.String()
	tree["hop000.go"] = "package dedicated\n\nfunc Helper000() int { return 42 }\n"
	for i := range leaves {
		if i == 0 {
			tree["leaf000.go"] = "package dedicated\n\nfunc Leaf000() int { return Hub(1) + Helper000() }\n"
			continue
		}
		tree[fmt.Sprintf("leaf%03d.go", i)] = fmt.Sprintf(
			"package dedicated\n\nfunc Leaf%03d() int { return Hub(%d) }\n", i, i)
	}
	return tree
}

// closureBudgetDirtyTree: the declared tree plus a tsconfig.json manifest, so
// a dirty edit can take the sparse manifest route.
func closureBudgetDirtyTree(leaves int) map[string]string {
	tree := closureBudgetDeclaredTree(leaves, false)
	tree["go.mod"] = "module example.invalid/dirty\n\ngo 1.24\n"
	tree["tsconfig.json"] = "{}\n"
	return tree
}

// closureBudgetOverlapTree: leaves aNNN.go files call Hub; zzz.go defines
// Special and calls Hub; Hub calls Special. The signature edit makes zzz.go
// both a reverse dependent and a forward dependency; it sorts after the leaves
// aNNN.go files so it falls past the dependent cap.
func closureBudgetOverlapTree(leaves int, edited bool) map[string]string {
	tree := make(map[string]string, leaves+2)
	if edited {
		tree["hub.go"] = "package dedicated\n\nfunc Hub(x, y int) int { return x + y + Special() }\n"
	} else {
		tree["hub.go"] = "package dedicated\n\nfunc Hub(x int) int { return x + Special() }\n"
	}
	for i := range leaves {
		tree[fmt.Sprintf("a%03d.go", i)] = fmt.Sprintf(
			"package dedicated\n\nfunc ACaller%03d() int { return Hub(%d) }\n", i, i)
	}
	tree["zzz.go"] = "package dedicated\n\nfunc Special() int { return 7 }\n\nfunc ZzzCaller() int { return Hub(1) }\n"
	return tree
}

// closureBudgetManifestTree: a hub calling leaves, plus the caller's root
// manifests. The edit changes the hub body only.
func closureBudgetManifestTree(manifests []string, leaves int, edited bool) map[string]string {
	tree := closureBudgetDeclaredTree(leaves, edited)
	for _, name := range manifests {
		switch name {
		case "go.mod":
			tree[name] = "module example.invalid/manifests\n\ngo 1.24\n"
		case "package.json":
			tree[name] = "{\"name\":\"manifests\"}\n"
		case "package-lock.json":
			tree[name] = "{\"name\":\"manifests\",\"lockfileVersion\":3}\n"
		case "yarn.lock":
			tree[name] = "# yarn lockfile v1\n"
		case "pyproject.toml":
			tree[name] = "[project]\nname = \"manifests\"\n"
		case "requirements.txt":
			tree[name] = "requests==2.32.0\n"
		case "Cargo.toml":
			tree[name] = "[package]\nname = \"manifests\"\nversion = \"0.1.0\"\n"
		case "pom.xml":
			tree[name] = "<project><artifactId>manifests</artifactId></project>\n"
		case "composer.json":
			tree[name] = "{\"name\":\"example/manifests\"}\n"
		default:
			tree[name] = "{}\n"
		}
	}
	return tree
}

// closureBudgetRetainedDeclaredTree builds Go declared context (package
// dedicated) in two shapes for §4.12a / §4.12, using hub file a_0_hub.go
// ("a_0_hub.go" < "a_retained_contract_00.go" < "b_leaf_0000.go" < "go.mod"):
//   - base-served contracts (fixedRetained == 0): each b_leaf_NNNN.go emits
//     its own distinct env-var contract served at that same path by the base;
//   - fixed retained subset (fixedRetained > 0): fixedRetained files
//     a_retained_contract_NN.go each emit os.Getenv("RETAINED_CONTRACT_NN"),
//     and the base a_0_hub.go ALSO emits those same os.Getenv calls so the
//     base assigns each canonical KindContract node to a_0_hub.go. On
//     edited == true, a_0_hub.go removes those os.Getenv calls while keeping
//     its Go calls to RetainedContractNN() and LeafNNNN() intact.
func closureBudgetRetainedDeclaredTree(leaves, fixedRetained int, edited bool, tag string) map[string]string {
	tree := make(map[string]string, leaves+fixedRetained+1)
	var hub strings.Builder
	hub.WriteString("package dedicated\n\n")
	if !edited && fixedRetained > 0 {
		hub.WriteString("import \"os\"\n\n")
	}
	hub.WriteString("func Hub() string {\n")
	for i := range fixedRetained {
		envName := fmt.Sprintf("RETAINED_CONTRACT_%02d", i)
		fnName := fmt.Sprintf("RetainedContract%02d", i)
		tree[fmt.Sprintf("a_retained_contract_%02d.go", i)] = fmt.Sprintf(
			"package dedicated\n\nimport \"os\"\n\nfunc %s() string {\n\treturn os.Getenv(%q)\n}\n",
			fnName, envName)
		if !edited {
			fmt.Fprintf(&hub, "\t_ = os.Getenv(%q)\n", envName)
		}
		hub.WriteString("\t_ = " + fnName + "()\n")
	}
	for i := range leaves {
		envName := fmt.Sprintf("BASE_SERVED_LEAF_%04d", i)
		fnName := fmt.Sprintf("Leaf%04d", i)
		tree[fmt.Sprintf("b_leaf_%04d.go", i)] = fmt.Sprintf(
			"package dedicated\n\nimport \"os\"\n\nfunc %s() string {\n\treturn os.Getenv(%q)\n}\n",
			fnName, envName)
		hub.WriteString("\t_ = " + fnName + "()\n")
	}
	if edited {
		if tag != "" {
			fmt.Fprintf(&hub, "\t// %s\n", tag)
		}
		fmt.Fprintf(&hub, "\treturn %q\n", "edited:"+tag)
	} else {
		hub.WriteString("\treturn \"base\"\n")
	}
	hub.WriteString("}\n")
	tree["a_0_hub.go"] = hub.String()
	return tree
}

// closureBudgetFullDeclaredHopTree: go.mod plus package.json (two root
// manifests), one hub, three dependent leaves, and one leaf that also calls
// Helper in hop.go. With a declared class cap of 2 the manifest round exactly
// fills the class without a cut; the forward hop must discover hop.go and
// report the cut.
func closureBudgetFullDeclaredHopTree(edited bool) map[string]string {
	hub := "package dedicated\n\nfunc Hub(x int) int { return x }\n"
	if edited {
		hub = "package dedicated\n\nfunc Hub(x, y int) int { return x + y }\n"
	}
	return map[string]string{
		"go.mod":       "module example.invalid/fullhop\n\ngo 1.24\n",
		"package.json": "{\"name\":\"fullhop\"}\n",
		"hub.go":       hub,
		"hop.go":       "package dedicated\n\nfunc Helper() int { return 1 }\n",
		"leaf000.go":   "package dedicated\n\nfunc Leaf000() int { return Hub(1) + Helper() }\n",
		"leaf001.go":   "package dedicated\n\nfunc Leaf001() int { return Hub(2) }\n",
		"leaf002.go":   "package dedicated\n\nfunc Leaf002() int { return Hub(3) }\n",
	}
}

// --- §4.2 ----------------------------------------------------------------

func TestDeclaredContextOverOldFloorKeepsABodyCommitComplete(t *testing.T) {
	const leaves = 250
	fixture := newDeltaWriteSetFixture(t, closureBudgetDeclaredTree(leaves, false))
	fixture.builder.Config.AffectedByReresolveMax = 0
	fixture.builder.Config.DeclaredContextMax = 0

	generationID, report := fixture.advance(t, closureBudgetDeclaredTree(leaves, true))
	if report.ClosureTruncated || report.ClosureDependentsTruncated || report.ClosureDeclaredTruncated {
		t.Fatalf("expected complete closure, got truncated=%v dep=%v decl=%v (cap=%d declared_cap=%d)",
			report.ClosureTruncated, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated,
			report.ClosureCap, report.ClosureDeclaredCap)
	}
	if report.ClosureCap != 200 || report.ClosureCapSource != ClosureCapFromChangeSized {
		t.Fatalf("ClosureCap = (%d, %q), want (200, %q)", report.ClosureCap, report.ClosureCapSource, ClosureCapFromChangeSized)
	}
	if report.ClosureDeclaredCap != 1024 || report.ClosureDeclaredCapSource != declaredCapSourceDefault {
		t.Fatalf("ClosureDeclaredCap = (%d, %q), want (1024, %q)",
			report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceDefault)
	}
	if len(report.ClosureDependentPaths) != 0 {
		t.Fatalf("ClosureDependentPaths = %v, want empty", report.ClosureDependentPaths)
	}
	if len(report.ClosureDeclaredPaths) < leaves || !slices.Contains(report.ClosureDeclaredPaths, "go.mod") {
		t.Fatalf("ClosureDeclaredPaths len=%d (contains go.mod=%v), want >= %d and go.mod",
			len(report.ClosureDeclaredPaths), slices.Contains(report.ClosureDeclaredPaths, "go.mod"), leaves)
	}
	if report.ClosureFiles != len(report.ClosureDeclaredPaths)+len(report.ClosureDependentPaths) || report.ClosureFiles <= 200 {
		t.Fatalf("ClosureFiles = %d, want %d (> 200)",
			report.ClosureFiles, len(report.ClosureDeclaredPaths)+len(report.ClosureDependentPaths))
	}
	carried := deltaWriteSetPayloadPaths(t, fixture.builder.Store, fixture.request.RepoPrefix, generationID)
	wantCarried := []string{builderGraphPath(fixture.request.RepoPrefix, "hub.go")}
	if !slices.Equal(carried, wantCarried) {
		t.Fatalf("deltaWriteSetPayloadPaths = %v, want %v", carried, wantCarried)
	}
	if len(report.ContextRetainedPaths) != 0 {
		t.Fatalf("ContextRetainedPaths = %v, want empty", report.ContextRetainedPaths)
	}
	if truncatedClosureProducers(fixture.builder.Store.AtGeneration(generationID)) {
		t.Fatal("truncatedClosureProducers = true, want false")
	}
}

// --- §4.2a ---------------------------------------------------------------

func TestDeclaredContextMaxNeverCutsRootManifests(t *testing.T) {
	t.Run("manifest_floor_preserves_all_non_seed_manifests", func(t *testing.T) {
		manifests := []string{
			"go.mod", "package.json", "package-lock.json", "yarn.lock",
			"pyproject.toml", "requirements.txt", "Cargo.toml", "pom.xml", "composer.json",
		}
		fixture := newDeltaWriteSetFixture(t, closureBudgetManifestTree(manifests, 12, false))
		fixture.builder.Config.DeclaredContextMax = 2
		fixture.builder.Config.AffectedByReresolveMax = 5

		_, report := fixture.advance(t, closureBudgetManifestTree(manifests, 12, true))
		for _, m := range manifests {
			if !slices.Contains(report.ClosureDeclaredPaths, m) {
				t.Errorf("ClosureDeclaredPaths missing root manifest %q: %v", m, report.ClosureDeclaredPaths)
			}
		}
		if report.ClosureCap != 5 || report.ClosureCapSource != ClosureCapFromOperator {
			t.Fatalf("ClosureCap = (%d, %q), want (5, %q)", report.ClosureCap, report.ClosureCapSource, ClosureCapFromOperator)
		}
		if report.ClosureDeclaredCap != len(manifests) || report.ClosureDeclaredCapSource != declaredCapSourceManifestFloor {
			t.Fatalf("ClosureDeclaredCap = (%d, %q), want (%d, %q)",
				report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, len(manifests), declaredCapSourceManifestFloor)
		}
		if !report.ClosureDeclaredTruncated || !report.ClosureTruncated || report.ClosureDependentsTruncated {
			t.Fatalf("truncation flags = (truncated=%v dep=%v decl=%v), want (true, false, true)",
				report.ClosureTruncated, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
		}
		if report.ClosureFiles != len(manifests) {
			t.Fatalf("ClosureFiles = %d (%v), want %d (manifests only)", report.ClosureFiles, report.ClosurePaths, len(manifests))
		}
		for _, p := range report.ClosurePaths {
			if strings.HasPrefix(p, "leaf") {
				t.Errorf("non-manifest leaf %q admitted past manifest floor: %v", p, report.ClosurePaths)
			}
		}
	})

	t.Run("edited_manifest_seed_does_not_inflate_floor", func(t *testing.T) {
		manifests := []string{"go.mod", "package.json"}
		fixture := newDeltaWriteSetFixture(t, closureBudgetManifestTree(manifests, 4, false))
		fixture.builder.Config.AffectedByReresolveMax = 1
		fixture.builder.Config.DeclaredContextMax = 1

		edited := closureBudgetManifestTree(manifests, 4, true)
		edited["package.json"] = "{\"name\":\"manifests-edited\"}\n"
		_, report := fixture.advance(t, edited)
		if report.ClosureDeclaredCap != 1 || report.ClosureDeclaredCapSource != declaredCapSourceConfigured {
			t.Fatalf("ClosureDeclaredCap = (%d, %q), want (1, %q)",
				report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceConfigured)
		}
		if !slices.Equal(report.ClosureDeclaredPaths, []string{"go.mod"}) {
			t.Fatalf("ClosureDeclaredPaths = %v, want [go.mod]", report.ClosureDeclaredPaths)
		}
		if !report.ClosureDeclaredTruncated || !report.ClosureTruncated {
			t.Fatalf("expected declared truncation, got truncated=%v decl=%v",
				report.ClosureTruncated, report.ClosureDeclaredTruncated)
		}
	})
}

// --- §4.2b ---------------------------------------------------------------

func TestDeclaredFloorNeverTightensBelowDependentCap(t *testing.T) {
	fixture := newDeltaWriteSetFixture(t, closureBudgetDeclaredTree(10, false))
	fixture.builder.Config.AffectedByReresolveMax = 0
	fixture.builder.Config.DeclaredContextMax = 2

	generationID, report := fixture.advance(t, closureBudgetDeclaredTree(10, true))
	if report.ClosureTruncated || report.ClosureDeclaredTruncated || report.ClosureDependentsTruncated {
		t.Fatalf("expected complete build under M1 dependent floor, got truncated=%v dep=%v decl=%v",
			report.ClosureTruncated, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
	}
	if report.ClosureCap != 200 || report.ClosureCapSource != ClosureCapFromChangeSized {
		t.Fatalf("ClosureCap = (%d, %q), want (200, %q)", report.ClosureCap, report.ClosureCapSource, ClosureCapFromChangeSized)
	}
	if report.ClosureDeclaredCap != 200 || report.ClosureDeclaredCapSource != declaredCapSourceDependentFloor {
		t.Fatalf("ClosureDeclaredCap = (%d, %q), want (200, %q)",
			report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceDependentFloor)
	}
	if len(report.ClosureDeclaredPaths) < 10 {
		t.Fatalf("ClosureDeclaredPaths len = %d, want >= 10", len(report.ClosureDeclaredPaths))
	}
	if truncatedClosureProducers(fixture.builder.Store.AtGeneration(generationID)) {
		t.Fatal("truncatedClosureProducers = true, want false")
	}
}

// --- §4.3 ----------------------------------------------------------------

func TestCheckoutCommitDeclaredContextGetsOwnBudget(t *testing.T) {
	const leaves = 250
	f := newDeltaWriteSetFixture(t, closureBudgetDeclaredTree(leaves, false))
	f.builder.Config.AffectedByReresolveMax = 0
	f.builder.Config.DeclaredContextMax = 0

	deltaWriteSetWriteTree(t, f.request.RootPath, closureBudgetDeclaredTree(leaves, true))
	f.git("add", "-A")
	f.git("-c", "user.name=Delta Test", "-c", "user.email=delta@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "-qm", "one-file declared commit")
	targetTree := f.git("rev-parse", "HEAD^{tree}")

	for _, tc := range []struct {
		name       string
		ownerKind  string
		layerID    string
		checkoutID string
		baseGenID  int64
	}{
		{
			name:       "immutable_base",
			ownerKind:  checkoutLayerOwnerKind,
			layerID:    "checkout-declared-immutable",
			checkoutID: "checkout-declared-immutable",
			baseGenID:  f.baseID,
		},
		{
			name:       "legacy_no_base",
			ownerKind:  checkoutLayerOwnerKind,
			layerID:    "checkout-declared-legacy",
			checkoutID: "checkout-declared-legacy",
			baseGenID:  0,
		},
		{
			name:       "ref_view",
			ownerKind:  refViewOwnerKind,
			layerID:    "refview-declared-layer",
			checkoutID: "ref-view",
			baseGenID:  f.baseID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := f.request.Identity
			identity.OwnerKind = tc.ownerKind
			identity.LayerID = tc.layerID
			identity.CheckoutID = tc.checkoutID
			identity.BaseGenerationID = tc.baseGenID
			identity.LowerViewFingerprint = identity.TreeOID
			identity.ProvenanceCommitOID = ""

			id, report, err := f.builder.BuildCommitLayer(context.Background(), CommitLayerRequest{
				Identity:      identity,
				Base:          f.base,
				RepoDir:       f.request.RootPath,
				RootPath:      f.request.RootPath,
				BaseTreeOID:   identity.TreeOID,
				TargetTreeOID: targetTree,
				RepoPrefix:    f.request.RepoPrefix,
				WorkspaceID:   f.request.WorkspaceID,
				ProjectID:     f.request.ProjectID,
			})
			if err != nil {
				t.Fatalf("BuildCommitLayer: %v", err)
			}
			if report.ClosureCap != 200 || report.ClosureCapSource != ClosureCapFromDefault {
				t.Fatalf("ClosureCap = (%d, %q), want (200, %q)", report.ClosureCap, report.ClosureCapSource, ClosureCapFromDefault)
			}
			if report.ClosureDeclaredCap != 1024 || report.ClosureDeclaredCapSource != declaredCapSourceDefault {
				t.Fatalf("ClosureDeclaredCap = (%d, %q), want (1024, %q)",
					report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceDefault)
			}
			if len(report.ClosureDeclaredPaths) < leaves || report.ClosureFiles <= 200 {
				t.Fatalf("declared=%d closure=%d, want declared >= %d and closure > 200",
					len(report.ClosureDeclaredPaths), report.ClosureFiles, leaves)
			}
			if report.ClosureTruncated || report.ClosureDependentsTruncated || report.ClosureDeclaredTruncated {
				t.Fatalf("expected no truncation, got truncated=%v dep=%v decl=%v",
					report.ClosureTruncated, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
			}
			states, err := f.builder.Store.AtGeneration(id).ProducerStates()
			if err != nil {
				t.Fatalf("ProducerStates: %v", err)
			}
			for _, capability := range []graphview.CapabilityID{graphview.CapResolutionLocal, graphview.CapIncomingEdges} {
				found := false
				for _, state := range states {
					if state.Producer == string(capability) {
						found = true
						if state.State != store_sqlite.ProducerStateComplete {
							t.Fatalf("%s = %s (%q), want complete", capability, state.State, state.Reason)
						}
					}
				}
				if !found {
					t.Fatalf("omitted producer state for %s", capability)
				}
			}
		})
	}
}

// --- §4.4 ----------------------------------------------------------------

func TestDependentFanoutStillTruncatesAtDependentCap(t *testing.T) {
	const leaves = 250
	fixture := newDeltaWriteSetFixture(t, closureBudgetDependentTree(leaves, false))
	fixture.builder.Config.AffectedByReresolveMax = 0
	fixture.builder.Config.DeclaredContextMax = 0

	_, report := fixture.advance(t, closureBudgetDependentTree(leaves, true))
	if report.ClosureCap != 200 || report.ClosureCapSource != ClosureCapFromChangeSized {
		t.Fatalf("ClosureCap = (%d, %q), want (200, %q)", report.ClosureCap, report.ClosureCapSource, ClosureCapFromChangeSized)
	}
	if report.ClosureDeclaredCap != 1024 {
		t.Fatalf("ClosureDeclaredCap = %d, want 1024", report.ClosureDeclaredCap)
	}
	if !report.ClosureTruncated || !report.ClosureDependentsTruncated || report.ClosureDeclaredTruncated {
		t.Fatalf("truncation flags = (truncated=%v dep=%v decl=%v), want (true, true, false)",
			report.ClosureTruncated, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
	}
	if len(report.ClosureDependentPaths) != 200 {
		t.Fatalf("len(ClosureDependentPaths) = %d, want 200", len(report.ClosureDependentPaths))
	}
	if report.ClosureFiles <= report.ClosureCap {
		t.Fatalf("ClosureFiles = %d, want > ClosureCap (%d) because go.mod is declared",
			report.ClosureFiles, report.ClosureCap)
	}
	assertProducerState(t, report, string(graphview.CapResolutionLocal), store_sqlite.ProducerStateIncomplete, "dependent set")
	assertProducerState(t, report, string(graphview.CapResolutionLocal), store_sqlite.ProducerStateIncomplete, "200")
}

// --- §4.4a ---------------------------------------------------------------

func TestOperatorKnobStillCutsDependents(t *testing.T) {
	fixture := newDeltaWriteSetFixture(t, closureBudgetDependentTree(10, false))
	fixture.builder.Config.AffectedByReresolveMax = 5
	fixture.builder.Config.DeclaredContextMax = 0

	generationID, report := fixture.advance(t, closureBudgetDependentTree(10, true))
	if report.ClosureCap != 5 || report.ClosureCapSource != ClosureCapFromOperator {
		t.Fatalf("ClosureCap = (%d, %q), want (5, %q)", report.ClosureCap, report.ClosureCapSource, ClosureCapFromOperator)
	}
	if report.ClosureDeclaredCap != 5 || report.ClosureDeclaredCapSource != declaredCapSourceOperatorInherited {
		t.Fatalf("ClosureDeclaredCap = (%d, %q), want (5, %q)",
			report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceOperatorInherited)
	}
	if !report.ClosureTruncated || !report.ClosureDependentsTruncated {
		t.Fatalf("expected dependent truncation, got truncated=%v dep=%v", report.ClosureTruncated, report.ClosureDependentsTruncated)
	}
	if len(report.ClosureDependentPaths) != 5 {
		t.Fatalf("len(ClosureDependentPaths) = %d, want 5", len(report.ClosureDependentPaths))
	}
	assertProducerState(t, report, string(graphview.CapResolutionLocal), store_sqlite.ProducerStateIncomplete, "dependent set")
	assertProducerState(t, report, string(graphview.CapResolutionLocal), store_sqlite.ProducerStateIncomplete, "index.affected_by_reresolve_max")

	carried := deltaWriteSetPayloadPaths(t, fixture.builder.Store, fixture.request.RepoPrefix, generationID)
	for i := 5; i < 10; i++ {
		cutPath := builderGraphPath(fixture.request.RepoPrefix, fmt.Sprintf("leaf%04d.go", i))
		if slices.Contains(carried, cutPath) {
			t.Errorf("generation claimed cut dependent %q in payload: %v", cutPath, carried)
		}
	}
}

// --- §4.4b ---------------------------------------------------------------

func TestExplicitOldKnobCanDoubleTheTotalBound(t *testing.T) {
	fixture := newDeltaWriteSetFixture(t, closureBudgetMixedTree(10, false))
	fixture.builder.Config.AffectedByReresolveMax = 6
	fixture.builder.Config.DeclaredContextMax = 0

	_, report := fixture.advance(t, closureBudgetMixedTree(10, true))
	if report.ClosureCap != 6 || report.ClosureCapSource != ClosureCapFromOperator {
		t.Fatalf("ClosureCap = (%d, %q), want (6, %q)", report.ClosureCap, report.ClosureCapSource, ClosureCapFromOperator)
	}
	if report.ClosureDeclaredCap != 6 || report.ClosureDeclaredCapSource != declaredCapSourceOperatorInherited {
		t.Fatalf("ClosureDeclaredCap = (%d, %q), want (6, %q)",
			report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceOperatorInherited)
	}
	if report.ClosureFiles != 12 {
		t.Fatalf("ClosureFiles = %d (dep=%d decl=%d), want 12 (2*6)",
			report.ClosureFiles, len(report.ClosureDependentPaths), len(report.ClosureDeclaredPaths))
	}
	if !report.ClosureDependentsTruncated || !report.ClosureDeclaredTruncated || !report.ClosureTruncated {
		t.Fatalf("truncation flags = (truncated=%v dep=%v decl=%v), want all true",
			report.ClosureTruncated, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
	}
}

// --- §4.5 ----------------------------------------------------------------

func TestClosureBudgetsByPolicy(t *testing.T) {
	changes := func(n int) []LayerPathChange {
		out := make([]LayerPathChange, n)
		for i := range n {
			out[i] = LayerPathChange{Path: fmt.Sprintf("f%d.go", i), Kind: LayerPathModified}
		}
		return out
	}
	committed := func(n int) BuildRequest {
		return BuildRequest{
			Identity: GenerationIdentity{GenerationKind: DedicatedBaseGenerationKind, BaseGenerationID: 7},
			Changes:  changes(n),
		}
	}
	checkout := func(baseID int64, n int) BuildRequest {
		return BuildRequest{
			Identity: GenerationIdentity{
				OwnerKind:        checkoutLayerOwnerKind,
				CheckoutID:       "checkout",
				GenerationKind:   CommitLayerGenerationKind,
				BaseGenerationID: baseID,
			},
			Changes: changes(n),
		}
	}
	borrowedCheckout := func(baseID int64, physical, canonical int, reject bool) BuildRequest {
		req := checkout(baseID, physical)
		req.closureBudgetChanges = canonical
		req.rejectTruncatedClosure = reject
		return req
	}
	dirty := func(n int) BuildRequest {
		return BuildRequest{
			Identity: GenerationIdentity{
				OwnerKind:        checkoutLayerOwnerKind,
				CheckoutID:       "checkout",
				GenerationKind:   DirtyLayerGenerationKind,
				BaseGenerationID: 7,
			},
			Changes: changes(n),
		}
	}
	refCommit := func(n int) BuildRequest {
		return BuildRequest{
			Identity: GenerationIdentity{
				OwnerKind:        refViewOwnerKind,
				CheckoutID:       "ref",
				GenerationKind:   CommitLayerGenerationKind,
				BaseGenerationID: 7,
			},
			Changes: changes(n),
		}
	}
	rootDedicated := func(n int) BuildRequest {
		return BuildRequest{
			Identity: GenerationIdentity{GenerationKind: DedicatedBaseGenerationKind},
			Changes:  changes(n),
		}
	}

	cases := []struct {
		name           string
		knob           int
		configMax      int
		req            BuildRequest
		manifests      int
		wantDep        int
		wantDepSource  string
		wantDecl       int
		wantDeclSource string
	}{
		{"committed 1 file unset", 0, 0, committed(1), 0, 200, ClosureCapFromChangeSized, 1024, declaredCapSourceDefault},
		{"committed 1 file configured 4096", 0, 4096, committed(1), 0, 200, ClosureCapFromChangeSized, 4096, declaredCapSourceConfigured},
		{"committed 10 files sized 320", 0, 0, committed(10), 0, 320, ClosureCapFromChangeSized, 1024, declaredCapSourceDefault},
		{"committed 40 files sized 1280", 0, 0, committed(40), 0, 1280, ClosureCapFromChangeSized, 1280, declaredCapSourceDependentFloor},
		{"committed 40 files config 512 floored", 0, 512, committed(40), 0, 1280, ClosureCapFromChangeSized, 1280, declaredCapSourceDependentFloor},
		{"committed 40 files config 2048", 0, 2048, committed(40), 0, 1280, ClosureCapFromChangeSized, 2048, declaredCapSourceConfigured},
		{"committed 128 files sized 4096", 0, 0, committed(128), 0, 4096, ClosureCapFromChangeSized, 4096, declaredCapSourceDependentFloor},
		{"committed 40 files config 100000 clamped", 0, 100000, committed(40), 0, 1280, ClosureCapFromChangeSized, 4096, declaredCapSourceConfigured},
		{"committed 1 file knob 50", 50, 0, committed(1), 0, 50, ClosureCapFromOperator, 50, declaredCapSourceOperatorInherited},
		{"committed 1 file knob 500", 500, 0, committed(1), 0, 200, ClosureCapFromChangeSized, 500, declaredCapSourceOperatorInherited},
		{"committed 10 files knob 350", 350, 0, committed(10), 0, 320, ClosureCapFromChangeSized, 350, declaredCapSourceOperatorInherited},
		{"committed 1 file knob 2000", 2000, 0, committed(1), 0, 200, ClosureCapFromChangeSized, 1024, declaredCapSourceDefault},
		{"committed 40 files knob 100000", 100000, 0, committed(40), 0, 1280, ClosureCapFromChangeSized, 1280, declaredCapSourceDependentFloor},
		{"checkout base>0 1 file unset", 0, 0, checkout(7, 1), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
		{"checkout base>0 knob 200", 200, 0, checkout(7, 1), 0, 200, ClosureCapFromOperator, 200, declaredCapSourceOperatorInherited},
		{"checkout base>0 knob 2000", 2000, 0, checkout(7, 1), 0, 2000, ClosureCapFromOperator, 2000, declaredCapSourceOperatorInherited},
		{"checkout base>0 knob 100000", 100000, 0, checkout(7, 1), 0, 100000, ClosureCapFromOperator, 100000, declaredCapSourceOperatorInherited},
		{"checkout base>0 knob 100000 config 4096", 100000, 4096, checkout(7, 1), 0, 100000, ClosureCapFromOperator, 100000, declaredCapSourceDependentFloor},
		{"checkout legacy base=0 unset", 0, 0, checkout(0, 1), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
		{"dirty layer knob 17", 17, 0, dirty(1), 0, 17, ClosureCapFromOperator, 17, declaredCapSourceOperatorInherited},
		{"ref view commit unset", 0, 0, refCommit(1), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
		{"root dedicated base unset", 0, 0, rootDedicated(1), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
		{"checkout 1 file knob 5 config 2 9 manifests", 5, 2, checkout(7, 1), 9, 5, ClosureCapFromOperator, 9, declaredCapSourceManifestFloor},
		{"committed 1 file config 2 9 manifests", 0, 2, committed(1), 9, 200, ClosureCapFromChangeSized, 200, declaredCapSourceDependentFloor},
		{"committed 1 file knob 100000 config 4096", 100000, 4096, committed(1), 0, 200, ClosureCapFromChangeSized, 4096, declaredCapSourceConfigured},
		{"borrowed checkout 1 physical 40 canonical", 0, 0, borrowedCheckout(7, 1, 40, true), 0, 1280, ClosureCapFromChangeSized, 1280, declaredCapSourceDependentFloor},
		{"borrowed checkout 55 physical 187 canonical", 0, 0, borrowedCheckout(7, 55, 187, true), 0, 4096, ClosureCapFromChangeSized, 4096, declaredCapSourceDependentFloor},
		{"borrowed checkout 41 physical 1 canonical authoritative down", 0, 0, borrowedCheckout(7, 41, 1, true), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
		{"borrowed checkout 41 physical 0 canonical authoritative zero", 0, 0, borrowedCheckout(7, 41, 0, true), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
		{"borrowed checkout 1 physical 40 canonical knob 500", 500, 0, borrowedCheckout(7, 1, 40, true), 0, 500, ClosureCapFromOperator, 500, declaredCapSourceOperatorInherited},
		{"borrowed checkout 1 physical 40 canonical config 2048", 0, 2048, borrowedCheckout(7, 1, 40, true), 0, 1280, ClosureCapFromChangeSized, 2048, declaredCapSourceConfigured},
		{"borrowed checkout 1 physical 40 canonical config 512 floored", 0, 512, borrowedCheckout(7, 1, 40, true), 0, 1280, ClosureCapFromChangeSized, 1280, declaredCapSourceDependentFloor},
		{"non-borrowed checkout ignores canonical budget", 0, 0, borrowedCheckout(7, 1, 40, false), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
		{"legacy checkout ignores canonical budget", 0, 0, borrowedCheckout(0, 1, 40, true), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
		{"ref commit ignores canonical budget", 0, 0, func() BuildRequest {
			r := refCommit(1)
			r.closureBudgetChanges = 40
			r.rejectTruncatedClosure = true
			return r
		}(), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
		{"dirty layer ignores canonical budget", 0, 0, func() BuildRequest {
			r := dirty(1)
			r.closureBudgetChanges = 40
			r.rejectTruncatedClosure = true
			return r
		}(), 0, 200, ClosureCapFromDefault, 1024, declaredCapSourceDefault},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := &SparseGenerationBuilder{
				Config: config.IndexConfig{
					AffectedByReresolveMax: tc.knob,
					DeclaredContextMax:     tc.configMax,
				},
			}
			limit, depSource := b.builderClosureCap(tc.req)
			if limit != tc.wantDep || depSource != tc.wantDepSource {
				t.Fatalf("builderClosureCap = (%d, %q), want (%d, %q)", limit, depSource, tc.wantDep, tc.wantDepSource)
			}
			got := b.closureBudgets(limit, tc.manifests)
			if got.declared <= 0 {
				t.Fatalf("declared budget must always be positive, got %+v", got)
			}
			if got.dependents != tc.wantDep || got.declared != tc.wantDecl || got.declaredSource != tc.wantDeclSource {
				t.Fatalf("closureBudgets(%d, %d) = %+v, want dependents=%d declared=%d source=%q",
					limit, tc.manifests, got, tc.wantDep, tc.wantDecl, tc.wantDeclSource)
			}
		})
	}
}

// --- §4.6 ----------------------------------------------------------------

func TestClosureTruncationReasonNamesTheCutHalf(t *testing.T) {
	t.Run("legacy zero declared cap uses historical sentence", func(t *testing.T) {
		defaultReport := BuildReport{
			ClosureTruncated: true,
			ClosureCap:       200,
			ClosureCapSource: ClosureCapFromDefault,
		}
		wantDefault := "the affected closure was truncated at 200 files (cap from the built-in default cap); files past the cap were not re-resolved"
		if got := closureTruncationReason(defaultReport); got != wantDefault {
			t.Fatalf("default legacy reason = %q, want %q", got, wantDefault)
		}

		opReport := BuildReport{
			ClosureTruncated: true,
			ClosureCap:       50,
			ClosureCapSource: ClosureCapFromOperator,
		}
		wantOp := "the affected closure was truncated at 50 files (cap from index.affected_by_reresolve_max); files past the cap were not re-resolved"
		if got := closureTruncationReason(opReport); got != wantOp {
			t.Fatalf("operator legacy reason = %q, want %q", got, wantOp)
		}
	})

	t.Run("dependent only cut", func(t *testing.T) {
		got := closureTruncationReason(BuildReport{
			ClosureTruncated:           true,
			ClosureCap:                 200,
			ClosureCapSource:           ClosureCapFromChangeSized,
			ClosureDeclaredCap:         1024,
			ClosureDeclaredCapSource:   declaredCapSourceDefault,
			ClosureDependentsTruncated: true,
		})
		for _, want := range []string{"dependent set", "200", "the change-sized committed-base cap"} {
			if !strings.Contains(got, want) {
				t.Errorf("dependent-only reason %q missing %q", got, want)
			}
		}
		if strings.Contains(got, "declared context") {
			t.Errorf("dependent-only reason %q unexpectedly mentions declared context", got)
		}
	})

	t.Run("declared only cut default", func(t *testing.T) {
		got := closureTruncationReason(BuildReport{
			ClosureTruncated:         true,
			ClosureCap:               200,
			ClosureCapSource:         ClosureCapFromDefault,
			ClosureDeclaredCap:       1024,
			ClosureDeclaredCapSource: declaredCapSourceDefault,
			ClosureDeclaredTruncated: true,
		})
		for _, want := range []string{"declared context", "1024", "references into them", "the built-in declared-context default"} {
			if !strings.Contains(got, want) {
				t.Errorf("declared-only reason %q missing %q", got, want)
			}
		}
		if strings.Contains(got, "dependent set") {
			t.Errorf("declared-only reason %q unexpectedly mentions dependent set", got)
		}
	})

	t.Run("declared only cut operator inherited", func(t *testing.T) {
		got := closureTruncationReason(BuildReport{
			ClosureTruncated:         true,
			ClosureCap:               200,
			ClosureCapSource:         ClosureCapFromOperator,
			ClosureDeclaredCap:       200,
			ClosureDeclaredCapSource: declaredCapSourceOperatorInherited,
			ClosureDeclaredTruncated: true,
		})
		for _, want := range []string{"declared context", "200", "index.affected_by_reresolve_max (inherited as the declared ceiling)"} {
			if !strings.Contains(got, want) {
				t.Errorf("operator-inherited reason %q missing %q", got, want)
			}
		}
		if strings.Contains(got, "index.declared_context_max") {
			t.Errorf("operator-inherited reason %q unexpectedly mentions index.declared_context_max", got)
		}
	})

	t.Run("both classes cut", func(t *testing.T) {
		got := closureTruncationReason(BuildReport{
			ClosureTruncated:           true,
			ClosureCap:                 6,
			ClosureCapSource:           ClosureCapFromOperator,
			ClosureDeclaredCap:         6,
			ClosureDeclaredCapSource:   declaredCapSourceOperatorInherited,
			ClosureDependentsTruncated: true,
			ClosureDeclaredTruncated:   true,
		})
		for _, want := range []string{"dependent set", "declared context", "references into them", "files past the cap were not re-resolved"} {
			if !strings.Contains(got, want) {
				t.Errorf("both-cut reason %q missing %q", got, want)
			}
		}
	})

	t.Run("no class flag falls back to historical sentence", func(t *testing.T) {
		got := closureTruncationReason(BuildReport{
			ClosureTruncated:         true,
			ClosureCap:               200,
			ClosureCapSource:         ClosureCapFromDefault,
			ClosureDeclaredCap:       1024,
			ClosureDeclaredCapSource: declaredCapSourceDefault,
		})
		want := "the affected closure was truncated at 200 files (cap from the built-in default cap); files past the cap were not re-resolved"
		if got != want {
			t.Fatalf("flagless reason = %q, want historical %q", got, want)
		}
	})
}

// --- §4.6a ---------------------------------------------------------------

func assertClosureTruncationObservedFields(t *testing.T, fields map[string]any, wantCap int64, wantCapSource string, wantDeclaredCap int64, wantDeclaredSource string, wantDepTrunc, wantDeclTrunc bool) {
	t.Helper()
	for _, key := range []string{
		"closure", "dependents", "declared", "cap", "cap_source",
		"declared_cap", "declared_cap_source", "dependents_truncated", "declared_truncated",
	} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("truncation log missing key %q: %v", key, fields)
		}
	}
	if got, _ := fields["closure"].(int64); got != wantDeclaredCap {
		t.Errorf("closure = %v, want %d", fields["closure"], wantDeclaredCap)
	}
	if got, _ := fields["dependents"].(int64); got != 0 {
		t.Errorf("dependents = %v, want 0", fields["dependents"])
	}
	if got, _ := fields["declared"].(int64); got != wantDeclaredCap {
		t.Errorf("declared = %v, want %d", fields["declared"], wantDeclaredCap)
	}
	if got, _ := fields["cap"].(int64); got != wantCap {
		t.Errorf("cap = %v, want %d", fields["cap"], wantCap)
	}
	if got, _ := fields["cap_source"].(string); got != wantCapSource {
		t.Errorf("cap_source = %v, want %q", fields["cap_source"], wantCapSource)
	}
	if got, _ := fields["declared_cap"].(int64); got != wantDeclaredCap {
		t.Errorf("declared_cap = %v, want %d", fields["declared_cap"], wantDeclaredCap)
	}
	if got, _ := fields["declared_cap_source"].(string); got != wantDeclaredSource {
		t.Errorf("declared_cap_source = %v, want %q", fields["declared_cap_source"], wantDeclaredSource)
	}
	if got, _ := fields["dependents_truncated"].(bool); got != wantDepTrunc {
		t.Errorf("dependents_truncated = %v, want %v", fields["dependents_truncated"], wantDepTrunc)
	}
	if got, _ := fields["declared_truncated"].(bool); got != wantDeclTrunc {
		t.Errorf("declared_truncated = %v, want %v", fields["declared_truncated"], wantDeclTrunc)
	}
}

func TestLaneLogsReportDeclaredAndDependentTruncationFields(t *testing.T) {
	baseTree := closureBudgetDeclaredTree(30, false)
	baseTree["go.mod"] = "module example.invalid/lanelogs\n\ngo 1.24\n"
	editedTree := closureBudgetDeclaredTree(30, true)
	editedTree["go.mod"] = baseTree["go.mod"]

	t.Run("checkout_coordinator_commit_layer", func(t *testing.T) {
		f := newCoordinatorFixtureWithTree(t, baseTree)
		builderWriteTree(t, f.worktree, editedTree)
		builderGit(t, f.worktree, "add", "-A")
		builderGit(t, f.worktree, "commit", "-m", "declared cut commit")

		core, logs := observer.New(zapcore.WarnLevel)
		b := builderNewBuilder(f.store)
		b.Config.AffectedByReresolveMax = 5
		b.Config.DeclaredContextMax = 10
		c := f.coordinatorWithLogger(t, CheckoutCoordinatorConfig{Builder: b}, zap.New(core))
		if err := c.Close(); err != nil {
			t.Fatalf("stop coordinator loop: %v", err)
		}
		coordinatorReconcile(t, c)

		entries := logs.FilterMessage("checkout coordinator: commit layer closure truncated").All()
		if len(entries) != 1 {
			t.Fatalf("got %d checkout coordinator truncation log entries, want 1", len(entries))
		}
		assertClosureTruncationObservedFields(t, entries[0].ContextMap(), 5, ClosureCapFromOperator, 10, declaredCapSourceConfigured, false, true)
	})

	t.Run("ref_view_manager_build", func(t *testing.T) {
		builderIsolateGit(t)
		repo := builderTempDir(t, "refview-lanelog")
		builderGit(t, repo, "init", "--initial-branch=main")
		builderWriteTree(t, repo, baseTree)
		builderGit(t, repo, "add", "-A")
		builderGit(t, repo, "commit", "-m", "A")
		treeA := builderGit(t, repo, "rev-parse", "HEAD^{tree}")

		store := builderOpenStore(t, "refview-lanelog")
		builderIndex(t, store, repo)

		ctx := context.Background()
		now := time.Now().Unix()
		const (
			familyID   = "family-refview-lanelog"
			checkoutID = "checkout-refview-lanelog"
		)
		graphID := GraphIDFor(builderRepoPrefix)
		cat := store.Catalog()
		if err := cat.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
			FamilyID: familyID, CommonDirIdentity: filepath.Join(repo, ".git"),
			State: reconcile.FamilyStateReady, CreatedAt: now, LastSeen: now,
		}); err != nil {
			t.Fatalf("upsert family: %v", err)
		}
		if err := cat.AllocateCheckout(ctx, store_sqlite.Checkout{
			CheckoutID: checkoutID, Incarnation: "incarnation-refview-lanelog", FamilyID: familyID,
			RootPath: repo, GitDir: filepath.Join(repo, ".git"), AdminName: "@main",
			State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated,
			EffectiveMode: store_sqlite.CheckoutModeDedicated, HeadRef: "refs/heads/main",
			HeadTree: treeA, LastAccessible: now, LastSeen: now,
		}); err != nil {
			t.Fatalf("allocate checkout: %v", err)
		}
		if err := cat.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
			GraphID: graphID, OwnerCheckoutID: checkoutID, RepoPrefix: builderRepoPrefix,
			FamilyID: familyID, IsPrimaryBase: true, State: reconcile.GraphStateReady,
		}); err != nil {
			t.Fatalf("upsert dedicated graph: %v", err)
		}

		f := &refViewFixture{
			t: t, store: store, catalog: cat, repo: repo,
			familyID: familyID, graphID: graphID, checkoutID: checkoutID, treeA: treeA,
		}
		commit, _ := f.commitTree(editedTree, "declared cut ref view")
		f.setRef("refs/heads/declared-cut", commit)

		core, logs := observer.New(zapcore.WarnLevel)
		manager := f.managerTuned(t, nil, func(cfg *RefViewManagerConfig) {
			cfg.Logger = zap.New(core)
			cfg.Config.AffectedByReresolveMax = 5
			cfg.Config.DeclaredContextMax = 10
			cfg.Builder.Config = cfg.Config
		})
		res, err := manager.EnsureRefView(ctx, f.request("refs/heads/declared-cut"))
		if err != nil {
			t.Fatalf("EnsureRefView: %v", err)
		}
		if res.GenerationID <= 0 {
			t.Fatalf("EnsureRefView did not publish a generation: %+v", res)
		}

		entries := logs.FilterMessage("ref view manager: build closure truncated").All()
		if len(entries) != 1 {
			t.Fatalf("got %d ref view manager truncation log entries, want 1", len(entries))
		}
		assertClosureTruncationObservedFields(t, entries[0].ContextMap(), 5, ClosureCapFromOperator, 10, declaredCapSourceConfigured, false, true)
	})
}

// --- §4.7 ----------------------------------------------------------------

func TestDeclaredOnlyCutStillNarrowsProducers(t *testing.T) {
	fixture := newDeltaWriteSetFixture(t, closureBudgetDeclaredTree(10, false))
	fixture.builder.Config.DeclaredContextMax = 5
	fixture.builder.Config.AffectedByReresolveMax = 3

	generationID, report := fixture.advance(t, closureBudgetDeclaredTree(10, true))
	if !report.ClosureTruncated || !report.ClosureDeclaredTruncated || report.ClosureDependentsTruncated {
		t.Fatalf("truncation flags = (truncated=%v dep=%v decl=%v), want (true, false, true)",
			report.ClosureTruncated, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
	}
	if report.ClosureDeclaredCap != 5 || report.ClosureDeclaredCapSource != declaredCapSourceConfigured {
		t.Fatalf("ClosureDeclaredCap = (%d, %q), want (5, %q)",
			report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceConfigured)
	}
	if len(report.ClosureDeclaredPaths) != 5 {
		t.Fatalf("len(ClosureDeclaredPaths) = %d, want 5", len(report.ClosureDeclaredPaths))
	}
	if report.ClosureCap != 3 {
		t.Fatalf("ClosureCap = %d, want 3", report.ClosureCap)
	}
	for _, producer := range []string{
		string(graphview.CapResolutionLocal),
		string(graphview.CapIncomingEdges),
	} {
		assertProducerState(t, report, producer, store_sqlite.ProducerStateIncomplete, "declared context")
		assertProducerState(t, report, producer, store_sqlite.ProducerStateIncomplete, "5")
	}
	if !truncatedClosureProducers(fixture.builder.Store.AtGeneration(generationID)) {
		t.Fatal("truncatedClosureProducers = false, want true")
	}
	carried := deltaWriteSetPayloadPaths(t, fixture.builder.Store, fixture.request.RepoPrefix, generationID)
	wantCarried := []string{builderGraphPath(fixture.request.RepoPrefix, "hub.go")}
	if !slices.Equal(carried, wantCarried) {
		t.Fatalf("deltaWriteSetPayloadPaths = %v, want %v", carried, wantCarried)
	}
}

// --- §4.8 ----------------------------------------------------------------

func TestDeclaredHeavyDirtyParentChains(t *testing.T) {
	const leaves = 250
	f := newCoordinatorFixtureWithTree(t, closureBudgetDirtyTree(leaves))
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	first := coordinatorReconcile(t, c)
	parent := first.DirtyGenerationID
	if parent == 0 {
		parent = first.CommitGenerationID
	}

	// Edit hub body (declared-heavy) AND tsconfig.json (dependency manifest) so
	// BuildDirtyLayer takes the sparse closure route.
	builderWriteFile(t, f.worktree, "hub.go", closureBudgetDeclaredTree(leaves, true)["hub.go"])
	builderWriteFile(t, f.worktree, "tsconfig.json", "{\"compilerOptions\":{}}\n")

	core, logs := observer.New(zapcore.InfoLevel)
	c.builder.Logger = zap.New(core)
	dirty, report := buildDirtyOver(t, f, c, c.builder, parent, nil, true)
	if report.ClosureTruncated || report.ClosureDeclaredCap != 1024 || len(report.ClosureDeclaredPaths) < leaves {
		t.Fatalf("sparse dirty build truncated or misbudgeted: truncated=%v declared_cap=%d declared=%d",
			report.ClosureTruncated, report.ClosureDeclaredCap, len(report.ClosureDeclaredPaths))
	}
	if truncatedClosureProducers(f.store.AtGeneration(dirty)) {
		t.Fatal("truncatedClosureProducers(dirty) = true, want false")
	}

	phaseEntries := logs.FilterMessage("indexer: working-tree build phases").All()
	if len(phaseEntries) != 1 {
		t.Fatalf("got %d working-tree build phases log lines, want 1", len(phaseEntries))
	}
	fields := phaseEntries[0].ContextMap()
	for _, key := range []string{"closure", "dependents", "declared", "cap", "declared_cap", "declared_cap_source"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("working-tree build phases line missing %q: %v", key, fields)
		}
	}
	if got, _ := fields["cap"].(int64); got != 200 {
		t.Errorf("logged cap = %v, want 200", fields["cap"])
	}
	if got, _ := fields["declared_cap"].(int64); got != 1024 {
		t.Errorf("logged declared_cap = %v, want 1024", fields["declared_cap"])
	}
	if got, _ := fields["declared_cap_source"].(string); got != declaredCapSourceDefault {
		t.Errorf("logged declared_cap_source = %v, want %q", fields["declared_cap_source"], declaredCapSourceDefault)
	}

	// Add one small next edit on top while leaving hub.go and tsconfig.json
	// identical to the parent dirty generation.
	builderWriteFile(t, f.worktree, "extra.go", "package dedicated\n\nfunc Extra() int { return 1 }\n")
	ctx := context.Background()
	sample, err := c.sampler.Sample(ctx)
	if err != nil {
		t.Fatalf("sampler.Sample: %v", err)
	}
	route := f.route()
	route.DirtyGenerationID = dirty
	commitRow, found := f.generation(first.CommitGenerationID)
	if !found {
		t.Fatalf("commit generation %d not found", first.CommitGenerationID)
	}
	sel := c.selectDirtyParentDetail(ctx, route, commitRow, sample, maxDirtyChainDepth)
	if sel.Reason == dirtyChainFallbackClosureTruncatedParent {
		t.Fatalf("declared-heavy dirty parent was refused for closure truncation: %+v", sel)
	}
	if sel.Parent != dirty || sel.Reason != "" {
		t.Fatalf("selectDirtyParentDetail = (parent=%d reason=%q), want (parent=%d reason=\"\")",
			sel.Parent, sel.Reason, dirty)
	}
}

// --- §4.9 ----------------------------------------------------------------

func TestMixedDependentAndDeclaredBudgetsAreIndependent(t *testing.T) {
	fixture := newDeltaWriteSetFixture(t, closureBudgetMixedTree(10, false))
	fixture.builder.Config.AffectedByReresolveMax = 4
	fixture.builder.Config.DeclaredContextMax = 15

	_, report := fixture.advance(t, closureBudgetMixedTree(10, true))
	if report.ClosureCap != 4 || report.ClosureDeclaredCap != 15 || report.ClosureDeclaredCapSource != declaredCapSourceConfigured {
		t.Fatalf("caps = (dep=%d decl=%d/%q), want (4, 15/%q)",
			report.ClosureCap, report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceConfigured)
	}
	if !report.ClosureDependentsTruncated || report.ClosureDeclaredTruncated || !report.ClosureTruncated {
		t.Fatalf("truncation flags = (truncated=%v dep=%v decl=%v), want (true, true, false)",
			report.ClosureTruncated, report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
	}
	if len(report.ClosureDependentPaths) != 4 {
		t.Fatalf("len(ClosureDependentPaths) = %d, want 4", len(report.ClosureDependentPaths))
	}
	if len(report.ClosureDeclaredPaths) < 11 || !slices.Contains(report.ClosureDeclaredPaths, "hop000.go") {
		t.Fatalf("ClosureDeclaredPaths = %v, want >= 11 including hop000.go", report.ClosureDeclaredPaths)
	}
	if report.ClosureFiles <= report.ClosureCap {
		t.Fatalf("ClosureFiles = %d, want > ClosureCap (%d)", report.ClosureFiles, report.ClosureCap)
	}
}

// --- §4.9a ---------------------------------------------------------------

func TestForwardHopRunsWhenDeclaredClassIsFull(t *testing.T) {
	fixture := newDeltaWriteSetFixture(t, closureBudgetFullDeclaredHopTree(false))
	fixture.builder.Config.DeclaredContextMax = 1
	fixture.builder.Config.AffectedByReresolveMax = 1

	_, report := fixture.advance(t, closureBudgetFullDeclaredHopTree(true))
	if report.ClosureCap != 1 {
		t.Fatalf("ClosureCap = %d, want 1", report.ClosureCap)
	}
	if report.ClosureDeclaredCap != 2 || report.ClosureDeclaredCapSource != declaredCapSourceManifestFloor {
		t.Fatalf("ClosureDeclaredCap = (%d, %q), want (2, %q)",
			report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceManifestFloor)
	}
	if !report.ClosureDeclaredTruncated || !report.ClosureTruncated {
		t.Fatalf("expected forward hop to trigger declared truncation, got truncated=%v decl=%v",
			report.ClosureTruncated, report.ClosureDeclaredTruncated)
	}
	if slices.Contains(report.ClosureDeclaredPaths, "hop.go") {
		t.Fatalf("hop.go was unexpectedly admitted into full declared class: %v", report.ClosureDeclaredPaths)
	}
}

// --- §4.10 ---------------------------------------------------------------

func TestDependentClassificationIsSticky(t *testing.T) {
	fixture := newDeltaWriteSetFixture(t, closureBudgetOverlapTree(5, false))
	fixture.builder.Config.AffectedByReresolveMax = 5
	fixture.builder.Config.DeclaredContextMax = 20

	generationID, report := fixture.advance(t, closureBudgetOverlapTree(5, true))
	zzzGraphPath := builderGraphPath(fixture.request.RepoPrefix, "zzz.go")
	goModGraphPath := builderGraphPath(fixture.request.RepoPrefix, "go.mod")
	hubGraphPath := builderGraphPath(fixture.request.RepoPrefix, "hub.go")

	if len(report.ClosureDependentPaths) != 5 {
		t.Fatalf("len(ClosureDependentPaths) = %d (%v), want 5", len(report.ClosureDependentPaths), report.ClosureDependentPaths)
	}
	for i := range 5 {
		want := fmt.Sprintf("a%03d.go", i)
		if !slices.Contains(report.ClosureDependentPaths, want) {
			t.Errorf("ClosureDependentPaths missing %q: %v", want, report.ClosureDependentPaths)
		}
	}
	carried := deltaWriteSetPayloadPaths(t, fixture.builder.Store, fixture.request.RepoPrefix, generationID)
	if !slices.Contains(report.ContextPaths, goModGraphPath) {
		t.Fatalf("positive format witness failed: ContextPaths %v missing %q", report.ContextPaths, goModGraphPath)
	}
	if !slices.Contains(carried, hubGraphPath) {
		t.Fatalf("positive format witness failed: payload paths %v missing %q", carried, hubGraphPath)
	}
	if slices.Contains(report.ClosureDeclaredPaths, "zzz.go") {
		t.Fatalf("cut dependent zzz.go was reclassified into ClosureDeclaredPaths: %v", report.ClosureDeclaredPaths)
	}
	if slices.Contains(report.ContextPaths, zzzGraphPath) {
		t.Fatalf("cut dependent %q leaked into ContextPaths: %v", zzzGraphPath, report.ContextPaths)
	}
	if !report.ClosureDependentsTruncated || report.ClosureDeclaredTruncated {
		t.Fatalf("truncation flags = (dep=%v decl=%v), want (true, false)",
			report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
	}
	if slices.Contains(carried, zzzGraphPath) {
		t.Fatalf("cut dependent %q leaked into generation payload: %v", zzzGraphPath, carried)
	}
	if slices.Contains(report.ContextRetainedPaths, zzzGraphPath) {
		t.Fatalf("cut dependent %q leaked into ContextRetainedPaths: %v", zzzGraphPath, report.ContextRetainedPaths)
	}
	for _, producer := range []string{
		string(graphview.CapResolutionLocal),
		string(graphview.CapIncomingEdges),
	} {
		assertProducerState(t, report, producer, store_sqlite.ProducerStateIncomplete, "dependent set")
	}
}

// --- §4.11 ---------------------------------------------------------------

func TestDeclaredContextMaxIdentityInvariance(t *testing.T) {
	negCfg := config.Default().Index
	negCfg.DeclaredContextMax = -1
	if _, hash, err := snapshotDedicatedBaseConfig(negCfg, "repo", "ws", "pj"); err == nil || hash != "" {
		t.Fatalf("snapshotDedicatedBaseConfig accepted negative DeclaredContextMax: hash=%q err=%v", hash, err)
	}

	cfgZero := config.Default().Index
	cfgZero.DeclaredContextMax = 0
	cfgSet := config.Default().Index
	cfgSet.DeclaredContextMax = 2048

	ownedZero, hashZero, err := snapshotDedicatedBaseConfig(cfgZero, "repo", "ws", "pj")
	if err != nil {
		t.Fatalf("snapshotDedicatedBaseConfig(0): %v", err)
	}
	ownedSet, hashSet, err := snapshotDedicatedBaseConfig(cfgSet, "repo", "ws", "pj")
	if err != nil {
		t.Fatalf("snapshotDedicatedBaseConfig(2048): %v", err)
	}
	if hashZero != hashSet {
		t.Fatalf("dedicated-base ConfigHash changed across DeclaredContextMax (0 vs 2048): %q != %q", hashZero, hashSet)
	}
	if ownedZero.DeclaredContextMax != 0 || ownedSet.DeclaredContextMax != 2048 {
		t.Fatalf("owned snapshots lost DeclaredContextMax: zero=%d set=%d", ownedZero.DeclaredContextMax, ownedSet.DeclaredContextMax)
	}

	sections := dedicatedBaseConfigSections(config.Default())
	if checkoutConfigHash(hashZero, sections) != checkoutConfigHash(hashSet, sections) {
		t.Fatal("checkoutConfigHash changed across DeclaredContextMax (0 vs 2048)")
	}

	cohortZero := dependencyRevisionCohort()
	cohortZero.Config = cfgZero
	cohortSet := dependencyRevisionCohort()
	cohortSet.Config = cfgSet
	preZero, err := dependencyRevisionPreimage(cohortZero)
	if err != nil {
		t.Fatalf("dependencyRevisionPreimage(0): %v", err)
	}
	preSet, err := dependencyRevisionPreimage(cohortSet)
	if err != nil {
		t.Fatalf("dependencyRevisionPreimage(2048): %v", err)
	}
	if preZero != preSet {
		t.Fatal("dependencyRevisionPreimage changed across DeclaredContextMax (0 vs 2048)")
	}

	rawSet, err := json.Marshal(ownedSet)
	if err != nil {
		t.Fatalf("json.Marshal(ownedSet): %v", err)
	}
	if !strings.Contains(string(rawSet), `"declared_context_max":2048`) {
		t.Fatalf("raw owned IndexConfig JSON missing declared_context_max: %s", rawSet)
	}

	bZero := &SparseGenerationBuilder{Config: ownedZero}
	bSet := &SparseGenerationBuilder{Config: ownedSet}
	gotZero := bZero.closureBudgets(200, 0)
	gotSet := bSet.closureBudgets(200, 0)
	if gotZero.declared != 1024 || gotZero.declaredSource != declaredCapSourceDefault {
		t.Fatalf("zero closureBudgets = %+v, want 1024/default", gotZero)
	}
	if gotSet.declared != 2048 || gotSet.declaredSource != declaredCapSourceConfigured {
		t.Fatalf("set closureBudgets = %+v, want 2048/configured", gotSet)
	}
}

// --- §4.11b --------------------------------------------------------------

func TestNoSeedBuildPublishesDeclaredCap(t *testing.T) {
	f := newDeltaWriteSetFixture(t, closureBudgetDeclaredTree(4, false))
	f.builder.Config.AffectedByReresolveMax = 0
	f.builder.Config.DeclaredContextMax = 0

	identity := f.request.Identity
	identity.OwnerKind = checkoutLayerOwnerKind
	identity.LayerID = "no-seed-build-layer"
	identity.CheckoutID = "no-seed-checkout"
	identity.BaseGenerationID = f.baseID
	identity.LowerViewFingerprint = identity.TreeOID
	identity.ProvenanceCommitOID = ""

	// Identical BaseTreeOID and TargetTreeOID produces an empty change set,
	// driving affectedClosureContext's no-seed early return.
	_, report, err := f.builder.BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity:      identity,
		Base:          f.base,
		RepoDir:       f.request.RootPath,
		RootPath:      f.request.RootPath,
		BaseTreeOID:   identity.TreeOID,
		TargetTreeOID: identity.TreeOID,
		RepoPrefix:    f.request.RepoPrefix,
		WorkspaceID:   f.request.WorkspaceID,
		ProjectID:     f.request.ProjectID,
	})
	if err != nil {
		t.Fatalf("BuildCommitLayer(no seeds): %v", err)
	}
	if report.ClosureCap != 200 || report.ClosureCapSource == "" {
		t.Fatalf("ClosureCap = (%d, %q), want (200, non-empty)", report.ClosureCap, report.ClosureCapSource)
	}
	if report.ClosureDeclaredCap != 1024 || report.ClosureDeclaredCapSource != declaredCapSourceDefault {
		t.Fatalf("ClosureDeclaredCap = (%d, %q), want (1024, %q)",
			report.ClosureDeclaredCap, report.ClosureDeclaredCapSource, declaredCapSourceDefault)
	}
	if report.ClosureTruncated || report.ClosureDependentsTruncated || report.ClosureDeclaredTruncated {
		t.Fatalf("no-seed build reported truncation: %+v", report)
	}
}

// --- §4.12a --------------------------------------------------------------

func TestRetainedDeclaredContextWritesAreGated(t *testing.T) {
	runArm := func(t *testing.T, leaves, fixedRetained, declaredCap int) (int, []string, BuildReport) {
		t.Helper()
		tag := fmt.Sprintf("cap-%d", declaredCap)
		fixture := newDeltaWriteSetFixture(t, closureBudgetRetainedDeclaredTree(leaves, fixedRetained, false, ""))
		fixture.builder.Admissions = &Indexer{shadowAdmission: newShadowAdmissionBudget(defaultShadowProcessBudgetBytes, 1)}
		fixture.builder.Config.AffectedByReresolveMax = 2
		fixture.builder.Config.DeclaredContextMax = declaredCap

		generationID, report := fixture.advance(t, closureBudgetRetainedDeclaredTree(leaves, fixedRetained, true, tag))
		if report.Coalesced {
			t.Fatalf("cap %d unexpectedly coalesced", declaredCap)
		}
		persistedNodes := len(fixture.builder.Store.AtGeneration(generationID).AllNodes())
		carried := deltaWriteSetPayloadPaths(t, fixture.builder.Store, fixture.request.RepoPrefix, generationID)
		return persistedNodes, carried, report
	}

	t.Run("base_served_contracts_withheld", func(t *testing.T) {
		nodes4, carried4, report4 := runArm(t, 12, 0, 4)
		nodes14, carried14, report14 := runArm(t, 12, 0, 14)

		wantCarried := []string{builderGraphPath("private-dedicated", "a_0_hub.go")}
		for _, arm := range []struct {
			cap     int
			carried []string
			report  BuildReport
		}{
			{4, carried4, report4},
			{14, carried14, report14},
		} {
			if len(arm.report.ContextRetainedPaths) != 0 {
				t.Fatalf("cap %d ContextRetainedPaths = %v, want empty", arm.cap, arm.report.ContextRetainedPaths)
			}
			if !slices.Equal(arm.carried, wantCarried) {
				t.Fatalf("cap %d deltaWriteSetPayloadPaths = %v, want %v", arm.cap, arm.carried, wantCarried)
			}
		}
		if nodes4 != nodes14 {
			t.Fatalf("persisted AllNodes grew across base-served contract declared caps: cap4=%d cap14=%d", nodes4, nodes14)
		}
	})

	t.Run("fixed_retained_subset_bounded", func(t *testing.T) {
		nodes4, carried4, report4 := runArm(t, 10, 2, 4)
		nodes14, carried14, report14 := runArm(t, 10, 2, 14)

		wantCarried := []string{
			builderGraphPath("private-dedicated", "a_0_hub.go"),
			builderGraphPath("private-dedicated", "a_retained_contract_00.go"),
			builderGraphPath("private-dedicated", "a_retained_contract_01.go"),
		}
		slices.Sort(wantCarried)
		for _, arm := range []struct {
			cap     int
			carried []string
			report  BuildReport
		}{
			{4, carried4, report4},
			{14, carried14, report14},
		} {
			if len(arm.report.ContextRetainedPaths) != 2 {
				t.Fatalf("cap %d len(ContextRetainedPaths) = %d (%v), want 2",
					arm.cap, len(arm.report.ContextRetainedPaths), arm.report.ContextRetainedPaths)
			}
			if !slices.Equal(arm.carried, wantCarried) {
				t.Fatalf("cap %d deltaWriteSetPayloadPaths = %v, want %v", arm.cap, arm.carried, wantCarried)
			}
		}
		if nodes4 != nodes14 {
			t.Fatalf("persisted AllNodes grew across retained-subset caps: cap4=%d cap14=%d", nodes4, nodes14)
		}
	})
}

func TestCheckoutCommitRejectTruncatedClosureAbortsBeforeWrite(t *testing.T) {
	f := newDeltaWriteSetFixture(t, closureBudgetDependentTree(12, false))
	core, logs := observer.New(zapcore.DebugLevel)
	f.builder.Logger = zap.New(core)
	f.builder.Config.AffectedByReresolveMax = 4
	f.builder.Config.DeclaredContextMax = 0

	deltaWriteSetWriteTree(t, f.request.RootPath, closureBudgetDependentTree(12, true))
	f.git("add", "-A")
	f.git("-c", "user.name=Delta Test", "-c", "user.email=delta@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "-qm", "truncate commit")
	targetTree := f.git("rev-parse", "HEAD^{tree}")

	ctx := context.Background()
	beforeRows, err := f.builder.Store.Catalog().ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{GraphID: f.request.Identity.GraphID})
	if err != nil {
		t.Fatalf("ListViewGenerations before: %v", err)
	}
	identity := f.request.Identity
	identity.OwnerKind = checkoutLayerOwnerKind
	identity.LayerID = "reject-truncated-layer"
	identity.CheckoutID = "reject-truncated-checkout"
	identity.BaseGenerationID = f.baseID
	identity.LowerViewFingerprint = identity.TreeOID
	identity.ProvenanceCommitOID = ""

	// WALWriteMark covers the whole store, including planner statistics
	// scheduled by the fixture's base publication.
	idleCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := f.builder.Store.AwaitMaintenanceIdle(idleCtx); err != nil {
		t.Fatal(err)
	}
	beforeWAL := f.builder.Store.WALWriteMark()
	id, report, err := f.builder.BuildCommitLayer(ctx, CommitLayerRequest{
		closureBudgetChanges:   16,
		rejectTruncatedClosure: true,
		Identity:               identity,
		Base:                   f.base,
		RepoDir:                f.request.RootPath,
		RootPath:               f.request.RootPath,
		BaseTreeOID:            identity.TreeOID,
		TargetTreeOID:          targetTree,
		RepoPrefix:             f.request.RepoPrefix,
		WorkspaceID:            f.request.WorkspaceID,
		ProjectID:              f.request.ProjectID,
	})
	walDelta := store_sqlite.WALWrittenBetween(beforeWAL, f.builder.Store.WALWriteMark())
	if err != errClosureTruncated || id != 0 {
		t.Fatalf("BuildCommitLayer = (id=%d, err=%v), want (0, errClosureTruncated)", id, err)
	}
	if walDelta.Valid && (walDelta.Reset || walDelta.Frames != 0) {
		t.Fatalf("pre-write decline wrote WAL frames: %+v", walDelta)
	}
	if !report.ClosureTruncated || !report.ClosureDependentsTruncated || report.ClosureCap != 4 || report.ClosureCapSource != ClosureCapFromOperator {
		t.Fatalf("unexpected report on pre-write decline: %+v", report)
	}
	afterRows, err := f.builder.Store.Catalog().ListViewGenerations(ctx, store_sqlite.ViewGenerationFilter{GraphID: f.request.Identity.GraphID})
	if err != nil {
		t.Fatalf("ListViewGenerations after: %v", err)
	}
	if len(afterRows) != len(beforeRows) {
		t.Fatalf("pre-write decline allocated %d view_generations rows, want 0", len(afterRows)-len(beforeRows))
	}
	if logs.FilterLevelExact(zapcore.WarnLevel).Len() != 0 {
		t.Fatalf("pre-write decline emitted Warn logs: %v", logs.FilterLevelExact(zapcore.WarnLevel).All())
	}
	if logs.FilterMessage("indexer: sparse generation closure truncated (declined before write)").Len() != 1 {
		t.Fatalf("expected 1 Debug decline log, got %v", logs.All())
	}
}
