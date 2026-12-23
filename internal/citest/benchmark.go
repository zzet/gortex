package citest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// BenchmarkPlan is also published as two single-line Actions outputs. Neither
// field contains paths or other text supplied by a pull request.
type BenchmarkPlan struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
}

const (
	BenchmarkRequiredReason  = "Benchmark inputs changed or could not be ruled out."
	BenchmarkConfigReason    = "Query corpus configuration (.gortex.yaml) changed or could not be verified."
	BenchmarkUnrelatedReason = "Only tests outside the benchmark packages changed; the query corpus excludes them."
	BenchmarkScopeReason     = "The verified job scope exempts microbenchmarks."
	BenchmarkNonPRReason     = "Microbenchmarks run only on pull requests."
)

var (
	benchmarkRequired  = BenchmarkPlan{"run", BenchmarkRequiredReason}
	benchmarkConfig    = BenchmarkPlan{"run", BenchmarkConfigReason}
	benchmarkUnrelated = BenchmarkPlan{"skip", BenchmarkUnrelatedReason}
	benchmarkExempt    = BenchmarkPlan{"skip", BenchmarkScopeReason}
	benchmarkNonPR     = BenchmarkPlan{"skip", BenchmarkNonPRReason}
)

func (m *Manifest) defaultBenchmark() BenchmarkPlan {
	if m.Event != "pull_request" {
		return benchmarkNonPR
	}
	if m.Scope == ScopeDocsOnly || m.Scope == ScopeBenchOnly {
		return benchmarkExempt
	}
	return benchmarkRequired
}

// ValidBenchmark checks the scheduling facts shared by the gate and the
// native runners. A test-only exemption still requires the Linux schema audit.
func (m *Manifest) ValidBenchmark() bool {
	if m.Event != "pull_request" && m.Mode != "full" {
		return false
	}
	if m.Benchmark != benchmarkUnrelated && m.Benchmark != benchmarkConfig {
		return m.Benchmark == m.defaultBenchmark()
	}
	if m.Event != "pull_request" || m.Scope != ScopeStandard || m.Mode != "affected" || m.Deep || m.EmptyOK || m.MacOS.Selected {
		return false
	}
	policy, err := LoadPolicy()
	return err == nil && slices.ContainsFunc(m.Matrix.Include, func(row MatrixRow) bool {
		return row.Partition == "rest" && policy.targetGOOS(row.OS) == "linux"
	})
}

// The graph package is also a terminal source audit. For a test-only diff
// Select adds only test owners and this audit. The planner checks the actual
// owners separately: -run '^$' never executes TestSchemaParityAudit.
func (m *Manifest) benchmarkRootsUnaffected() bool {
	for _, target := range m.Targets {
		if target.GOOS != "linux" || target.GOARCH != "amd64" {
			continue
		}
		selected := m.Packages[target.Runner]
		if len(selected) < 2 || !slices.Contains(selected, m.Module+graphPackageSuffix) {
			return false
		}
		for _, suffix := range benchmarkRoots {
			pkg := m.Module + suffix
			if !slices.Contains(m.Census[target.Runner], pkg) || suffix != graphPackageSuffix && slices.Contains(selected, pkg) {
				return false
			}
		}
		return true
	}
	return false
}

func (p *Planner) planBenchmark(ctx context.Context, m *Manifest, g *Graph, changes []Change) BenchmarkPlan {
	decision := m.defaultBenchmark()
	if decision != benchmarkRequired || m.Mode != "affected" || m.MacOS.Selected || m.EmptyOK {
		return decision
	}
	// buildTestEngine in internal/query indexes the checkout, including Go
	// and Markdown outside the import graph. Only verified test inputs can
	// be independent of that corpus. Select already proved their ownership.
	if len(g.trackedTests) != len(changes) || !m.benchmarkRootsUnaffected() {
		return benchmarkRequired
	}
	for _, change := range changes {
		input := g.owners[change.Paths[0]]
		if !input.testOnly || slices.Contains(benchmarkRoots[:], strings.TrimPrefix(input.owner, m.Module)) || !p.ordinaryGoHeaders(ctx, m.Base, change) {
			return benchmarkRequired
		}
	}
	if !queryExcludesTests(p.Root) {
		return benchmarkConfig
	}
	return benchmarkUnrelated
}

// Pin the audited query corpus rather than partially interpreting workspace
// YAML here. Re-audit **/*_test.go and include/negation overrides on changes.
func queryExcludesTests(root string) bool {
	data, err := os.ReadFile(filepath.Join(root, ".gortex.yaml"))
	if err != nil {
		return false
	}
	if bytes.Contains(data, []byte("\r\n")) {
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]) == "29cda5fd2b6fb92edde9f5755efa0d757e1ca0fabe1d71c6f874214b74f23484"
}

func runBenchmarks(ctx context.Context, root string, env []string, stdout, stderr io.Writer) error {
	args := []string{"test", "-run", "^$", "-bench=.", "-benchmem", "-count=1", "-benchtime=1x", "-timeout=20m"}
	for _, suffix := range benchmarkRoots {
		args = append(args, "."+suffix+"/")
	}
	cmd := exec.CommandContext(ctx, "go", args...)
	configureProcess(cmd)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = root, env, stdout, stderr
	return cmd.Run()
}
