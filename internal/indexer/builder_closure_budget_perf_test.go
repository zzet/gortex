//go:build performance

package indexer

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/platform"
)

type closurePerfSample struct {
	generationID   int64
	report         BuildReport
	passDuration   time.Duration
	cpuMs          float64
	persistedNodes int
	storeCounters  store_sqlite.GenerationWriteCounters
	storeMeasured  bool
	walBytes       int64
	sqliteWriteMs  float64
	sqliteReadMs   float64
}

func measureClosurePerfAdvance(t *testing.T, label string, fixture deltaWriteSetFixture, tree map[string]string) closurePerfSample {
	t.Helper()
	waitBefore := fixture.builder.storeWaitMark()
	walBefore := fixture.builder.Store.WALWriteMark()
	cpuBefore := platform.MarkProcessCPU()

	generationID, report := fixture.advance(t, tree)

	cpuUsed, _ := platform.MarkProcessCPU().Since(cpuBefore)
	split := fixture.builder.storeWaitMark().Split(waitBefore)
	storeCounters, measured := fixture.builder.Store.TakeGenerationWriteCounters(generationID)
	walDelta := store_sqlite.WALWrittenBetween(walBefore, fixture.builder.Store.WALWriteMark())
	walBytes := split.VFS.WALBytes()
	if walBytes == 0 && walDelta.Valid && !walDelta.Reset {
		walBytes = walDelta.Bytes
	}
	sqliteWriteMs := float64((split.VFS.WriterWALWriteTime + split.VFS.WriterMainWriteTime).Microseconds()) / 1000
	sqliteReadMs := float64(split.ReadTxn.Microseconds()) / 1000
	cpuMs := float64(cpuUsed.Microseconds()) / 1000
	passDuration := report.Duration - report.PlanningDuration
	if passDuration < 0 {
		passDuration = report.Duration
	}
	persistedNodes := len(fixture.builder.Store.AtGeneration(generationID).AllNodes())

	if report.Coalesced {
		t.Fatalf("%s unexpectedly coalesced; each measured arm must build a distinct TargetTreeOID", label)
	}

	cpuNote := ""
	if cpuMs > 0 {
		cpuNote = fmt.Sprintf(" cpu_ms=%.2f", cpuMs)
	}
	t.Logf("%s: pass=%s raw=%s indexed=%d ctx_paths=%d retained=%d withdrawn_nodes=%d all_nodes=%d "+
		"in_memory=%v dep_cap=%d(%s) decl_cap=%d(%s) store_window=%v row_changes=%d bulk_nodes=%d bulk_edges=%d "+
		"wal_bytes=%d sqlite_write_ms=%.2f sqlite_read_ms=%.2f%s",
		label, passDuration, report.Duration, len(report.IndexedPaths), len(report.ContextPaths),
		len(report.ContextRetainedPaths), report.ContextWithdrawnNodes, persistedNodes,
		report.ContextHeldInMemory, report.ClosureCap, report.ClosureCapSource,
		report.ClosureDeclaredCap, report.ClosureDeclaredCapSource,
		storeCounters.WindowOpened, storeCounters.StatementRowChanges, storeCounters.BulkNodeRows, storeCounters.BulkEdgeRows,
		walBytes, sqliteWriteMs, sqliteReadMs, cpuNote)

	return closurePerfSample{
		generationID:   generationID,
		report:         report,
		passDuration:   passDuration,
		cpuMs:          cpuMs,
		persistedNodes: persistedNodes,
		storeCounters:  storeCounters,
		storeMeasured:  measured,
		walBytes:       walBytes,
		sqliteWriteMs:  sqliteWriteMs,
		sqliteReadMs:   sqliteReadMs,
	}
}

func closureBudgetPerfDeclaredGoTree(leaves int, edited bool, tag string) map[string]string {
	tree := make(map[string]string, leaves+1)
	var hub strings.Builder
	hub.WriteString("package dedicated\n\nfunc Hub() int {\n")
	for i := range leaves {
		name := fmt.Sprintf("Leaf%04d", i)
		tree[fmt.Sprintf("leaf%04d.go", i)] = fmt.Sprintf("package dedicated\n\nfunc %s() int { return %d }\n", name, i)
		hub.WriteString("\t_ = " + name + "()\n")
	}
	if edited {
		if tag != "" {
			fmt.Fprintf(&hub, "\t// %s\n", tag)
		}
		fmt.Fprintf(&hub, "\t_ = %q\n\treturn 1\n", tag)
	} else {
		hub.WriteString("\treturn 0\n")
	}
	hub.WriteString("}\n")
	tree["hub.go"] = hub.String()
	return tree
}

func closureBudgetPerfJSBarrelTree(leaves int, edited bool, tag string) map[string]string {
	tree := make(map[string]string, leaves+1)
	var barrel strings.Builder
	for i := range leaves {
		name := fmt.Sprintf("mod%04d", i)
		tree[fmt.Sprintf("barrel/m%04d.js", i)] = fmt.Sprintf("export function %s() { return %d; }\n", name, i)
		fmt.Fprintf(&barrel, "export { %s } from \"./m%04d.js\";\n", name, i)
	}
	if edited {
		fmt.Fprintf(&barrel, "export function barrelEntry() {\n  // %s\n  return %q;\n}\n", tag, tag)
	} else {
		barrel.WriteString("export function barrelEntry() {\n  return \"base\";\n}\n")
	}
	tree["barrel/index.js"] = barrel.String()
	return tree
}

func closureBudgetLargeChangePerfBaselineTree(hubs int, edited bool) map[string]string {
	dependents := hubs*32 - 1
	tree := make(map[string]string, hubs+dependents)
	for h := range hubs {
		if edited {
			tree[fmt.Sprintf("hub%03d.go", h)] = fmt.Sprintf(
				"package dedicated\n\nfunc Hub%03d(x, y int) int { return x + y }\n", h)
		} else {
			tree[fmt.Sprintf("hub%03d.go", h)] = fmt.Sprintf(
				"package dedicated\n\nfunc Hub%03d(x int) int { return x }\n", h)
		}
	}
	for d := range dependents {
		h := d / 32
		tree[fmt.Sprintf("dep%04d.go", d)] = fmt.Sprintf(
			"package dedicated\n\nfunc Dep%04d() int { return Hub%03d(1) }\n", d, h)
	}
	return tree
}

// closureBudgetLargeChangePerfTree changes every hub signature, so 32 leaf
// callers per hub become dependents, and hubs call 4,095 distinct declared
// context leaf files in total (127 hubs x 32 + 1 hub x 31 for hubs == 128;
// generally hubs*32 - 1 leaves). With 128 hubs plus go.mod this gives the
// exact 4,096-dependent + 4,096-declared (4,095 leaves + go.mod, zero
// truncation) large-change shape measured in §4.12 (in-memory on >= 16 GiB
// hosts under the host-memory-aware 2 GiB daemon shadow budget, and
// store-direct on <= 8 GiB hosts at the 1 GiB floor).
func closureBudgetLargeChangePerfTree(hubs int, edited bool) map[string]string {
	dependents := hubs * 32
	declaredLeaves := hubs*32 - 1
	tree := make(map[string]string, hubs+dependents+declaredLeaves)
	for i := range declaredLeaves {
		tree[fmt.Sprintf("decl%04d.go", i)] = fmt.Sprintf(
			"package dedicated\n\nfunc Decl%04d() int { return %d }\n", i, i)
	}
	for h := range hubs {
		var sb strings.Builder
		if edited {
			fmt.Fprintf(&sb, "package dedicated\n\nfunc Hub%03d(x, y int) int {\n", h)
		} else {
			fmt.Fprintf(&sb, "package dedicated\n\nfunc Hub%03d(x int) int {\n", h)
		}
		start := h * 32
		end := min(start+32, declaredLeaves)
		for i := start; i < end; i++ {
			fmt.Fprintf(&sb, "\t_ = Decl%04d()\n", i)
		}
		if edited {
			sb.WriteString("\treturn x + y\n}\n")
		} else {
			sb.WriteString("\treturn x\n}\n")
		}
		tree[fmt.Sprintf("hub%03d.go", h)] = sb.String()
	}
	for d := range dependents {
		h := d / 32
		tree[fmt.Sprintf("dep%04d.go", d)] = fmt.Sprintf(
			"package dedicated\n\nfunc Dep%04d() int { return Hub%03d(1) }\n", d, h)
	}
	return tree
}

func checkDurationRatio(t *testing.T, label string, got, base time.Duration, mult float64) {
	t.Helper()
	if base <= 0 {
		return
	}
	limit := time.Duration(math.Ceil(float64(base) * mult))
	if got > limit {
		t.Errorf("%s passDuration %s exceeds %.2fx baseline %s (limit %s)", label, got, mult, base, limit)
	}
}

func checkFloatRatio(t *testing.T, label, metric string, got, base, mult float64) {
	t.Helper()
	if base <= 0 {
		return
	}
	limit := base * mult
	if got > limit {
		t.Errorf("%s %s=%.2f exceeds %.2fx baseline %.2f (limit %.2f)", label, metric, got, mult, base, limit)
	}
}

func checkInt64Ratio(t *testing.T, label, metric string, got, base int64, mult float64) {
	t.Helper()
	if base <= 0 {
		return
	}
	limit := int64(math.Ceil(float64(base) * mult))
	if got > limit {
		t.Errorf("%s %s=%d exceeds %.2fx baseline %d (limit %d)", label, metric, got, mult, base, limit)
	}
}

func assertStoreDirectNonVacuous(t *testing.T, label string, s closurePerfSample) {
	t.Helper()
	if s.report.ContextHeldInMemory {
		t.Fatalf("%s ContextHeldInMemory = true, want false (store-direct)", label)
	}
	if s.report.ContextWithdrawnNodes <= 0 {
		t.Fatalf("%s ContextWithdrawnNodes = %d, want > 0", label, s.report.ContextWithdrawnNodes)
	}
	if !s.storeMeasured || !s.storeCounters.WindowOpened || s.storeCounters.StatementRowChanges <= 0 {
		t.Fatalf("%s store counters not measured/non-zero: measured=%v counters=%+v", label, s.storeMeasured, s.storeCounters)
	}
	if s.walBytes <= 0 {
		t.Fatalf("%s walBytes = %d, want > 0", label, s.walBytes)
	}
}

func checkOneFileInMemoryGates(t *testing.T, shape string, s200, s1024, s4096 closurePerfSample) {
	t.Helper()
	for _, arm := range []struct {
		cap int
		s   closurePerfSample
	}{{200, s200}, {1024, s1024}, {4096, s4096}} {
		if !arm.s.report.ContextHeldInMemory {
			t.Fatalf("%s in-memory cap=%d ran store-direct (ContextHeldInMemory=false)", shape, arm.cap)
		}
	}
	if s4096.report.ClosureDeclaredCap != 4096 || s4096.report.ClosureDeclaredTruncated {
		t.Fatalf("%s in-memory cap=4096 declared_cap=%d truncated=%v, want 4096/false",
			shape, s4096.report.ClosureDeclaredCap, s4096.report.ClosureDeclaredTruncated)
	}
	if len(s4096.report.ClosureDeclaredPaths) != 4096 {
		t.Fatalf("%s in-memory cap=4096 declared paths = %d, want 4096", shape, len(s4096.report.ClosureDeclaredPaths))
	}
	if maxIndexed := 4096 + 1 + s4096.report.ClosureCap; len(s4096.report.IndexedPaths) > maxIndexed {
		t.Fatalf("%s in-memory cap=4096 IndexedPaths = %d, want <= %d", shape, len(s4096.report.IndexedPaths), maxIndexed)
	}
	if s4096.report.SourceBytes <= 0 {
		t.Fatalf("%s in-memory cap=4096 SourceBytes = %d, want > 0", shape, s4096.report.SourceBytes)
	}
	checkDurationRatio(t, shape+" inmem 1024 vs 200", s1024.passDuration, s200.passDuration, 8)
	if s1024.passDuration > 5*time.Second {
		t.Errorf("%s inmem 1024 passDuration %s exceeds 5s reference-host budget", shape, s1024.passDuration)
	}
	checkDurationRatio(t, shape+" inmem 4096 vs 1024", s4096.passDuration, s1024.passDuration, 6)
	checkFloatRatio(t, shape+" inmem 1024 vs 200", "cpuMs", s1024.cpuMs, s200.cpuMs, 8)
	checkFloatRatio(t, shape+" inmem 4096 vs 1024", "cpuMs", s4096.cpuMs, s1024.cpuMs, 6)
}

func checkOneFileStoreDirectGates(t *testing.T, shape string, s200, s1024, s4096 closurePerfSample) {
	t.Helper()
	assertStoreDirectNonVacuous(t, shape+" direct 200", s200)
	assertStoreDirectNonVacuous(t, shape+" direct 1024", s1024)
	assertStoreDirectNonVacuous(t, shape+" direct 4096", s4096)

	for _, pair := range []struct {
		name string
		hi   closurePerfSample
		lo   closurePerfSample
		mult float64
	}{
		{shape + " direct 1024 vs 200", s1024, s200, 8},
		{shape + " direct 4096 vs 1024", s4096, s1024, 6},
	} {
		checkDurationRatio(t, pair.name, pair.hi.passDuration, pair.lo.passDuration, pair.mult)
		checkInt64Ratio(t, pair.name, "withdrawn_files", int64(len(pair.hi.report.ContextPaths)), int64(len(pair.lo.report.ContextPaths)), pair.mult)
		checkInt64Ratio(t, pair.name, "withdrawn_nodes", int64(pair.hi.report.ContextWithdrawnNodes), int64(pair.lo.report.ContextWithdrawnNodes), pair.mult)
		checkInt64Ratio(t, pair.name, "StatementRowChanges", pair.hi.storeCounters.StatementRowChanges, pair.lo.storeCounters.StatementRowChanges, pair.mult)
		checkInt64Ratio(t, pair.name, "walBytes", pair.hi.walBytes, pair.lo.walBytes, pair.mult)
		checkFloatRatio(t, pair.name, "sqliteWriteMs", pair.hi.sqliteWriteMs, pair.lo.sqliteWriteMs, pair.mult)
		checkFloatRatio(t, pair.name, "sqliteReadMs", pair.hi.sqliteReadMs, pair.lo.sqliteReadMs, pair.mult)
		checkFloatRatio(t, pair.name, "cpuMs", pair.hi.cpuMs, pair.lo.cpuMs, pair.mult)
	}
}

func newPerfDeltaWriteSetFixture(t testing.TB, tree map[string]string) deltaWriteSetFixture {
	t.Helper()
	fixture := newDeltaWriteSetFixture(t, tree)
	if err := fixture.builder.Store.EnsureRowCounters(context.Background()); err != nil {
		t.Fatalf("EnsureRowCounters: %v", err)
	}
	return fixture
}

func TestPerformanceDeclaredContextReadCorpusRoutes(t *testing.T) {
	// Disable the 30-second background lazy-index timer so SQLite trigger and
	// index maintenance cannot switch state between compared arms mid-test.
	// newPerfDeltaWriteSetFixture seeds row-counter triggers explicitly before
	// measuring so every arm runs in the steady-state store configuration.
	t.Setenv("GORTEX_SQLITE_LAZY_INDEXES", "off")

	var goDirect1024 closurePerfSample

	t.Run("go_hub", func(t *testing.T) {
		const leaves = 4095
		fixture := newPerfDeltaWriteSetFixture(t, closureBudgetPerfDeclaredGoTree(leaves, false, ""))
		fixture.builder.Config.AffectedByReresolveMax = 0

		fixture.builder.Admissions = &Indexer{shadowAdmission: newShadowAdmissionBudget(defaultShadowProcessBudgetBytes, 1)}
		runInMem := func(cap int) closurePerfSample {
			fixture.builder.Config.DeclaredContextMax = cap
			return measureClosurePerfAdvance(t, fmt.Sprintf("go_hub/inmem/%d", cap),
				fixture, closureBudgetPerfDeclaredGoTree(leaves, true, fmt.Sprintf("go-inmem-%d", cap)))
		}
		in200 := runInMem(200)
		in1024 := runInMem(1024)
		in4096 := runInMem(4096)
		checkOneFileInMemoryGates(t, "go_hub", in200, in1024, in4096)

		fixture.builder.Admissions = &Indexer{shadowAdmission: newShadowAdmissionBudget(0, 0)}
		runDirect := func(cap int) closurePerfSample {
			fixture.builder.Config.DeclaredContextMax = cap
			return measureClosurePerfAdvance(t, fmt.Sprintf("go_hub/direct/%d", cap),
				fixture, closureBudgetPerfDeclaredGoTree(leaves, true, fmt.Sprintf("go-direct-%d", cap)))
		}
		dir200 := runDirect(200)
		dir1024 := runDirect(1024)
		dir4096 := runDirect(4096)
		goDirect1024 = dir1024
		checkOneFileStoreDirectGates(t, "go_hub", dir200, dir1024, dir4096)
	})

	t.Run("js_barrel", func(t *testing.T) {
		const leaves = 4095
		fixture := newPerfDeltaWriteSetFixture(t, closureBudgetPerfJSBarrelTree(leaves, false, ""))
		fixture.builder.Config.AffectedByReresolveMax = 0

		fixture.builder.Admissions = &Indexer{shadowAdmission: newShadowAdmissionBudget(defaultShadowProcessBudgetBytes, 1)}
		runInMem := func(cap int) closurePerfSample {
			fixture.builder.Config.DeclaredContextMax = cap
			return measureClosurePerfAdvance(t, fmt.Sprintf("js_barrel/inmem/%d", cap),
				fixture, closureBudgetPerfJSBarrelTree(leaves, true, fmt.Sprintf("js-inmem-%d", cap)))
		}
		in200 := runInMem(200)
		in1024 := runInMem(1024)
		in4096 := runInMem(4096)
		checkOneFileInMemoryGates(t, "js_barrel", in200, in1024, in4096)

		fixture.builder.Admissions = &Indexer{shadowAdmission: newShadowAdmissionBudget(0, 0)}
		runDirect := func(cap int) closurePerfSample {
			fixture.builder.Config.DeclaredContextMax = cap
			return measureClosurePerfAdvance(t, fmt.Sprintf("js_barrel/direct/%d", cap),
				fixture, closureBudgetPerfJSBarrelTree(leaves, true, fmt.Sprintf("js-direct-%d", cap)))
		}
		dir200 := runDirect(200)
		dir1024 := runDirect(1024)
		dir4096 := runDirect(4096)
		checkOneFileStoreDirectGates(t, "js_barrel", dir200, dir1024, dir4096)
	})

	t.Run("retained_declared", func(t *testing.T) {
		const (
			leaves        = 4091
			fixedRetained = 4
		)
		fixture := newPerfDeltaWriteSetFixture(t, closureBudgetRetainedDeclaredTree(leaves, fixedRetained, false, ""))
		fixture.builder.Admissions = &Indexer{shadowAdmission: newShadowAdmissionBudget(defaultShadowProcessBudgetBytes, 1)}
		fixture.builder.Config.AffectedByReresolveMax = 0

		wantCarried := []string{builderGraphPath(fixture.request.RepoPrefix, "a_0_hub.go")}
		for i := range fixedRetained {
			wantCarried = append(wantCarried, builderGraphPath(fixture.request.RepoPrefix, fmt.Sprintf("a_retained_contract_%02d.go", i)))
		}
		slices.Sort(wantCarried)

		runCap := func(cap int) closurePerfSample {
			fixture.builder.Config.DeclaredContextMax = cap
			s := measureClosurePerfAdvance(t, fmt.Sprintf("retained_declared/%d", cap),
				fixture, closureBudgetRetainedDeclaredTree(leaves, fixedRetained, true, fmt.Sprintf("retained-%d", cap)))
			if !s.report.ContextHeldInMemory {
				t.Fatalf("retained_declared cap=%d ContextHeldInMemory = false, want true", cap)
			}
			if len(s.report.ContextRetainedPaths) != fixedRetained {
				t.Fatalf("retained_declared cap=%d len(ContextRetainedPaths) = %d, want %d",
					cap, len(s.report.ContextRetainedPaths), fixedRetained)
			}
			carried := deltaWriteSetPayloadPaths(t, fixture.builder.Store, fixture.request.RepoPrefix, s.generationID)
			if !slices.Equal(carried, wantCarried) {
				t.Fatalf("retained_declared cap=%d deltaWriteSetPayloadPaths = %v, want %v", cap, carried, wantCarried)
			}
			return s
		}
		s200 := runCap(200)
		s1024 := runCap(1024)
		s4096 := runCap(4096)
		if s4096.report.ClosureDeclaredCap != 4096 || s4096.report.ClosureDeclaredTruncated || len(s4096.report.ClosureDeclaredPaths) != 4096 {
			t.Fatalf("retained_declared cap=4096 declared_cap=%d truncated=%v declared=%d, want 4096/false/4096",
				s4096.report.ClosureDeclaredCap, s4096.report.ClosureDeclaredTruncated, len(s4096.report.ClosureDeclaredPaths))
		}
		if s200.persistedNodes != s1024.persistedNodes || s1024.persistedNodes != s4096.persistedNodes {
			t.Fatalf("retained_declared persisted AllNodes drifted across caps: 200=%d 1024=%d 4096=%d",
				s200.persistedNodes, s1024.persistedNodes, s4096.persistedNodes)
		}
		checkDurationRatio(t, "retained_declared 1024 vs 200", s1024.passDuration, s200.passDuration, 8)
		checkDurationRatio(t, "retained_declared 4096 vs 1024", s4096.passDuration, s1024.passDuration, 6)
		checkFloatRatio(t, "retained_declared 1024 vs 200", "sqliteWriteMs", s1024.sqliteWriteMs, s200.sqliteWriteMs, 8)
		checkFloatRatio(t, "retained_declared 4096 vs 1024", "sqliteWriteMs", s4096.sqliteWriteMs, s1024.sqliteWriteMs, 6)
		checkFloatRatio(t, "retained_declared 1024 vs 200", "sqliteReadMs", s1024.sqliteReadMs, s200.sqliteReadMs, 8)
		checkFloatRatio(t, "retained_declared 4096 vs 1024", "sqliteReadMs", s4096.sqliteReadMs, s1024.sqliteReadMs, 6)
	})

	var largeBaseline closurePerfSample
	t.Run("large_change_baseline", func(t *testing.T) {
		const hubs = 128
		fixture := newPerfDeltaWriteSetFixture(t, closureBudgetLargeChangePerfBaselineTree(hubs, false))
		fixture.builder.Admissions = &Indexer{shadowAdmission: newShadowAdmissionBudget(defaultShadowProcessBudgetBytes, 1)}
		fixture.builder.Config.AffectedByReresolveMax = 0
		fixture.builder.Config.DeclaredContextMax = 0

		largeBaseline = measureClosurePerfAdvance(t, "large_change_baseline",
			fixture, closureBudgetLargeChangePerfBaselineTree(hubs, true))
		r := largeBaseline.report
		if r.ClosureCap != 4096 || r.ClosureDeclaredCap != 4096 || r.ClosureDeclaredCapSource != declaredCapSourceDependentFloor {
			t.Fatalf("large_change_baseline caps = (dep=%d decl=%d/%q), want (4096, 4096/%q)",
				r.ClosureCap, r.ClosureDeclaredCap, r.ClosureDeclaredCapSource, declaredCapSourceDependentFloor)
		}
		if len(r.ClosureDependentPaths) != 4095 || len(r.ClosureDeclaredPaths) != 1 || r.ClosureTruncated {
			t.Fatalf("large_change_baseline closure = (dep=%d decl=%d truncated=%v), want (4095, 1, false)",
				len(r.ClosureDependentPaths), len(r.ClosureDeclaredPaths), r.ClosureTruncated)
		}
		if !r.ContextHeldInMemory {
			t.Fatalf("large_change_baseline ContextHeldInMemory = false, want true under 1 GiB")
		}
	})

	const largeHubs = 128
	var (
		largeFixture     deltaWriteSetFixture
		largeFixtureOnce sync.Once
	)
	getLargeFixture := func() deltaWriteSetFixture {
		largeFixtureOnce.Do(func() {
			largeFixture = newPerfDeltaWriteSetFixture(t, closureBudgetLargeChangePerfTree(largeHubs, false))
		})
		return largeFixture
	}

	t.Run("large_change", func(t *testing.T) {
		budget16GiB, source16GiB := daemonShadowBudgetFor(16<<30, 0, 4<<30, true)
		if budget16GiB != daemonShadowBudgetCeil || source16GiB != "host_memory" {
			t.Fatalf("daemonShadowBudgetFor(16 GiB) = (%d, %q), want (%d, %q)",
				budget16GiB, source16GiB, daemonShadowBudgetCeil, "host_memory")
		}
		largeFixture := getLargeFixture()
		largeFixture.builder.Admissions = &Indexer{shadowAdmission: newShadowAdmissionBudget(budget16GiB, 1)}
		largeFixture.builder.Config.AffectedByReresolveMax = 0
		largeFixture.builder.Config.DeclaredContextMax = 0

		s := measureClosurePerfAdvance(t, "large_change/2gib_daemon_budget",
			largeFixture, closureBudgetLargeChangePerfTree(largeHubs, true))
		r := s.report
		if r.ClosureCap != 4096 || r.ClosureDeclaredCap != 4096 || r.ClosureDeclaredCapSource != declaredCapSourceDependentFloor {
			t.Fatalf("large_change caps = (dep=%d decl=%d/%q), want (4096, 4096/%q)",
				r.ClosureCap, r.ClosureDeclaredCap, r.ClosureDeclaredCapSource, declaredCapSourceDependentFloor)
		}
		if r.ClosureTruncated || len(r.ClosureDeclaredPaths) != 4096 || len(r.ClosureDependentPaths) != 4096 {
			t.Fatalf("large_change closure = (dep=%d decl=%d truncated=%v), want (4096, 4096, false)",
				len(r.ClosureDependentPaths), len(r.ClosureDeclaredPaths), r.ClosureTruncated)
		}
		if len(r.IndexedPaths) > 8192+largeHubs || r.SourceBytes <= 0 {
			t.Fatalf("large_change indexed=%d source_bytes=%d, want <= %d and > 0",
				len(r.IndexedPaths), r.SourceBytes, 8192+largeHubs)
		}
		weight := shadowAdmissionWeight(len(r.IndexedPaths), r.SourceBytes)
		if weight <= defaultShadowProcessBudgetBytes || weight > budget16GiB {
			t.Fatalf("shadowAdmissionWeight(%d, %d) = %d; want in (%d, %d] so 16 GiB daemon budget keeps it in memory",
				len(r.IndexedPaths), r.SourceBytes, weight, defaultShadowProcessBudgetBytes, budget16GiB)
		}
		if !r.ContextHeldInMemory {
			t.Fatalf("large_change ContextHeldInMemory = false, want true under 16 GiB daemon shadow budget (%d bytes)", budget16GiB)
		}
		if largeBaseline.passDuration <= 0 {
			t.Fatal("missing large_change_baseline denominator")
		}
		checkDurationRatio(t, "large_change vs large_change_baseline", s.passDuration, largeBaseline.passDuration, 2.5)
		checkFloatRatio(t, "large_change vs large_change_baseline", "cpuMs", s.cpuMs, largeBaseline.cpuMs, 2.3)
	})

	// Low-RAM (<= 8 GiB) fallback route: daemonShadowBudgetFor stays at the
	// 1 GiB floor, so the 8,320-file committed-base delta spills to store-direct.
	// Pin per-file withdrawal/SQLite write proportionality and non-vacuous
	// counters without a flaky tight wall-time ceiling across lazy index timing.
	t.Run("large_change_low_ram_1gib_store_direct", func(t *testing.T) {
		budget8GiB, source8GiB := daemonShadowBudgetFor(8<<30, 0, 2<<30, true)
		if budget8GiB != defaultShadowProcessBudgetBytes || source8GiB != "host_memory" {
			t.Fatalf("daemonShadowBudgetFor(8 GiB) = (%d, %q), want (%d, %q)",
				budget8GiB, source8GiB, defaultShadowProcessBudgetBytes, "host_memory")
		}
		largeFixture := getLargeFixture()
		largeFixture.builder.Admissions = &Indexer{shadowAdmission: newShadowAdmissionBudget(budget8GiB, 1)}
		largeFixture.builder.Config.AffectedByReresolveMax = 0
		largeFixture.builder.Config.DeclaredContextMax = 0

		lowRAMTree := closureBudgetLargeChangePerfTree(largeHubs, true)
		lowRAMTree["hub000.go"] = strings.Replace(lowRAMTree["hub000.go"], "return x + y", "// route=low_ram_1gib\n\treturn x + y", 1)

		s := measureClosurePerfAdvance(t, "large_change/low_ram_1gib_store_direct", largeFixture, lowRAMTree)
		r := s.report
		if r.ClosureCap != 4096 || r.ClosureDeclaredCap != 4096 || r.ClosureDeclaredCapSource != declaredCapSourceDependentFloor {
			t.Fatalf("large_change_low_ram_1gib_store_direct caps = (dep=%d decl=%d/%q), want (4096, 4096/%q)",
				r.ClosureCap, r.ClosureDeclaredCap, r.ClosureDeclaredCapSource, declaredCapSourceDependentFloor)
		}
		if r.ClosureTruncated || len(r.ClosureDeclaredPaths) != 4096 || len(r.ClosureDependentPaths) != 4096 {
			t.Fatalf("large_change_low_ram_1gib_store_direct closure = (dep=%d decl=%d truncated=%v), want (4096, 4096, false)",
				len(r.ClosureDependentPaths), len(r.ClosureDeclaredPaths), r.ClosureTruncated)
		}
		if len(r.IndexedPaths) > 8192+largeHubs || r.SourceBytes <= 0 {
			t.Fatalf("large_change_low_ram_1gib_store_direct indexed=%d source_bytes=%d, want <= %d and > 0",
				len(r.IndexedPaths), r.SourceBytes, 8192+largeHubs)
		}
		weight := shadowAdmissionWeight(len(r.IndexedPaths), r.SourceBytes)
		if weight <= budget8GiB {
			t.Fatalf("shadowAdmissionWeight(%d, %d) = %d <= %d; expected 1 GiB store-direct spill by weight",
				len(r.IndexedPaths), r.SourceBytes, weight, budget8GiB)
		}
		assertStoreDirectNonVacuous(t, "large_change_low_ram_1gib_store_direct", s)
		if len(r.ContextPaths) > 8192 || r.ContextMasks > 8192 {
			t.Fatalf("large_change_low_ram_1gib_store_direct withdrawn files = %d (masks=%d), want <= 8192", len(r.ContextPaths), r.ContextMasks)
		}
		if len(goDirect1024.report.ContextPaths) == 0 || len(goDirect1024.report.IndexedPaths) == 0 {
			t.Fatal("missing go_hub 1024 store-direct denominator for large_change_low_ram_1gib_store_direct")
		}
		nodesPerWithdrawn1024 := float64(goDirect1024.report.ContextWithdrawnNodes) / float64(len(goDirect1024.report.ContextPaths))
		maxWithdrawnNodes := int(math.Ceil(1.25 * nodesPerWithdrawn1024 * float64(len(r.ContextPaths))))
		if r.ContextWithdrawnNodes > maxWithdrawnNodes {
			t.Errorf("large_change_low_ram_1gib_store_direct ContextWithdrawnNodes=%d exceeds 1.25x per-file budget %d (1024 rate=%.2f/file)",
				r.ContextWithdrawnNodes, maxWithdrawnNodes, nodesPerWithdrawn1024)
		}
		rowChangesPerIndexed1024 := float64(goDirect1024.storeCounters.StatementRowChanges) / float64(len(goDirect1024.report.IndexedPaths))
		maxRowChanges := int64(math.Ceil(1.25 * rowChangesPerIndexed1024 * float64(len(r.IndexedPaths))))
		if s.storeCounters.StatementRowChanges > maxRowChanges {
			t.Errorf("large_change_low_ram_1gib_store_direct StatementRowChanges=%d exceeds 1.25x per-file budget %d (1024 rate=%.2f/file)",
				s.storeCounters.StatementRowChanges, maxRowChanges, rowChangesPerIndexed1024)
		}
		walBytesPerIndexed1024 := float64(goDirect1024.walBytes) / float64(len(goDirect1024.report.IndexedPaths))
		maxWALBytes := int64(math.Ceil(1.25 * walBytesPerIndexed1024 * float64(len(r.IndexedPaths))))
		if s.walBytes > maxWALBytes {
			t.Errorf("large_change_low_ram_1gib_store_direct walBytes=%d exceeds 1.25x per-file budget %d (1024 rate=%.2f/file)",
				s.walBytes, maxWALBytes, walBytesPerIndexed1024)
		}
		if largeBaseline.passDuration <= 0 {
			t.Fatal("missing large_change_baseline denominator")
		}
		checkDurationRatio(t, "large_change_low_ram_1gib_store_direct vs large_change_baseline", s.passDuration, largeBaseline.passDuration, 7)
		checkFloatRatio(t, "large_change_low_ram_1gib_store_direct vs large_change_baseline", "cpuMs", s.cpuMs, largeBaseline.cpuMs, 7)
	})
}
