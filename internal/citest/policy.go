// Package citest implements repository CI planning and test execution. It is
// imported only by the CI commands and tests, never by the application.
package citest

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

//go:embed policy.json
var policyJSON []byte

const (
	darwinRacePartition = "indexer-race"
	// Every target gives the CLI and bench packages a separate budget from
	// the rest of the repository: on Windows, cmd/gortex alone takes about
	// seven minutes, which a shared rest budget cannot absorb after a rerun.
	restCLIBenchPartition = "rest-cli-bench"
	cliPackageSuffix      = "/cmd/gortex"
	benchPackagePrefix    = "/bench/"
	graphPackageSuffix    = "/internal/graph"
)

// planJobPackages are tested by the plan job on Linux before any test job
// starts, so the Linux rest job does not run them a second time.
var planJobPackages = []string{"/internal/citest", "/scripts/ci-result"}

// The PR job runs all these packages together. Audit new roots for inputs
// outside the import graph before adding them here.
var benchmarkRoots = [...]string{"/internal/parser/languages", "/internal/query", graphPackageSuffix}

// benchHarnessPackage reports whether pkg is a bench harness package. A plain
// push to main leaves these to the deep runs (nightly, manual, ci:full).
func benchHarnessPackage(module, pkg string) bool {
	return strings.HasPrefix(pkg, module+benchPackagePrefix)
}

// planJobPackage reports whether pkg already ran in the plan job.
func planJobPackage(module, pkg string) bool {
	return slices.ContainsFunc(planJobPackages, func(suffix string) bool { return pkg == module+suffix })
}

// restCLIBenchOwns reports whether pkg belongs to the CLI and bench partition.
func restCLIBenchOwns(module, pkg string) bool {
	return pkg == module+cliPackageSuffix || strings.HasPrefix(pkg, module+benchPackagePrefix)
}

type Target struct {
	Runner string `json:"runner"`
	GOOS   string `json:"goos"`
	GOARCH string `json:"goarch"`
}
type Policy struct {
	Targets    []Target `json:"targets"`
	Partitions []string `json:"partitions"`
	// TargetPartitions replaces Partitions for a runner. macOS keeps fewer,
	// longer jobs: an account runs at most five macOS jobs at a time, so more
	// of them would only wait for each other.
	TargetPartitions map[string][]string `json:"target_partitions"`
	Groups           map[string]string   `json:"groups"`
}

// partitionsFor lists the partitions of one runner, without the CLI and race
// jobs that the matrix adds.
func (p Policy) partitionsFor(runner string) []string {
	if own, ok := p.TargetPartitions[runner]; ok {
		return own
	}
	return p.Partitions
}

// groupsFor maps the groups that have jobs of their own on a runner to their
// packages. A group that the runner's partitions do not name runs in its rest
// job. Without a known runner, only the groups with a job on every runner
// count, so a local rest run leaves nothing out that one of them would run.
func (p Policy) groupsFor(runner string) map[string]string {
	if p.targetGOOS(runner) == "" {
		common := maps.Clone(p.Groups)
		for _, t := range p.Targets {
			own := p.groupsFor(t.Runner)
			maps.DeleteFunc(common, func(group, _ string) bool { return own[group] == "" })
		}
		return common
	}
	out := map[string]string{}
	for _, spec := range p.partitionsFor(runner) {
		for _, text := range strings.Split(spec, "+") {
			group, _, _ := strings.Cut(text, ":")
			if suffix := p.Groups[group]; suffix != "" {
				out[group] = suffix
			}
		}
	}
	return out
}

type MatrixRow struct {
	OS        string `json:"os"`
	Partition string `json:"partition"`
}
type Matrix struct {
	Include []MatrixRow `json:"include"`
}

func LoadPolicy() (Policy, error) {
	var p Policy
	if err := json.Unmarshal(policyJSON, &p); err != nil {
		return p, err
	}
	if len(p.Targets) != 3 || len(p.Partitions) == 0 {
		return p, fmt.Errorf("invalid CI policy")
	}
	seen := set{}
	for _, t := range p.Targets {
		if t.Runner == "" || t.GOOS == "" || t.GOARCH == "" || seen.has(t.Runner) {
			return p, fmt.Errorf("invalid CI target policy")
		}
		seen.add(t.Runner)
	}
	for runner, parts := range p.TargetPartitions {
		if !seen.has(runner) || len(parts) == 0 {
			return p, fmt.Errorf("invalid CI partitions for target %q", runner)
		}
	}
	for _, g := range []string{"indexer", "mcp", "store"} {
		if p.Groups[g] == "" {
			return p, fmt.Errorf("missing CI group %s", g)
		}
	}
	if err := CheckLayout(p.FullMatrix().Include, p); err != nil {
		return p, err
	}
	return p, nil
}
func (p Policy) targetGOOS(runner string) string {
	for _, target := range p.Targets {
		if target.Runner == runner {
			return target.GOOS
		}
	}
	return ""
}
func (p Policy) FullMatrix() Matrix {
	m := Matrix{Include: []MatrixRow{}}
	for _, t := range p.Targets {
		for _, part := range p.partitionsFor(t.Runner) {
			m.Include = append(m.Include, MatrixRow{t.Runner, part})
		}
		m.Include = append(m.Include, MatrixRow{t.Runner, restCLIBenchPartition})
		if t.GOOS == "darwin" {
			m.Include = append(m.Include, MatrixRow{t.Runner, darwinRacePartition})
		}
	}
	return m
}

// fullMatrixFor is the full-suite layout. A deep plan runs every job. A plain
// push to main leaves out the macOS watcher race job, whose tests already run
// natively on macOS and under the race detector on Linux; deep runs keep it.
func (p Policy) fullMatrixFor(deep bool) Matrix {
	full := p.FullMatrix()
	if deep {
		return full
	}
	out := Matrix{Include: []MatrixRow{}}
	for _, row := range full.Include {
		if row.Partition != darwinRacePartition {
			out.Include = append(out.Include, row)
		}
	}
	return out
}
func (p Policy) SelectedMatrix(module string, byTarget map[string][]string) Matrix {
	m := Matrix{Include: []MatrixRow{}}
	for _, t := range p.Targets {
		groups := set{}
		large := set{}
		for g, suffix := range p.groupsFor(t.Runner) {
			name := module + suffix
			large.add(name)
			if slices.Contains(byTarget[t.Runner], name) {
				groups.add(g)
			}
		}
		for _, name := range byTarget[t.Runner] {
			if restCLIBenchOwns(module, name) {
				groups.add(restCLIBenchPartition)
			} else if !large.has(name) {
				groups.add("rest")
			}
		}
		for _, part := range p.partitionsFor(t.Runner) {
			items, _ := ParsePartition(part, p)
			for _, item := range items {
				if groups.has(item.Group) {
					m.Include = append(m.Include, MatrixRow{t.Runner, part})
					break
				}
			}
		}
		if groups.has(restCLIBenchPartition) {
			m.Include = append(m.Include, MatrixRow{t.Runner, restCLIBenchPartition})
		}
		if t.GOOS == "darwin" && groups.has("indexer") {
			m.Include = append(m.Include, MatrixRow{t.Runner, darwinRacePartition})
		}
	}
	return m
}

type Partition struct {
	Group        string
	Shard, Count int
}

func ParsePartition(spec string, p Policy) ([]Partition, error) {
	// Dedicated owners require independent budgets and cannot use combined aliases.
	if spec == darwinRacePartition || spec == restCLIBenchPartition {
		return []Partition{{Group: spec, Count: 1}}, nil
	}
	var out []Partition
	seen := set{}
	for _, text := range strings.Split(spec, "+") {
		group, tail, sharded := strings.Cut(text, ":")
		item := Partition{Group: group, Count: 1}
		if group != "rest" && p.Groups[group] == "" || seen.has(group) {
			return nil, fmt.Errorf("bad partition group %q", group)
		}
		if sharded {
			a, b, ok := strings.Cut(tail, "/")
			i, e1 := strconv.Atoi(a)
			n, e2 := strconv.Atoi(b)
			if !ok || e1 != nil || e2 != nil || i < 1 || n < 1 || i > n || (group == "rest" && n != 1) || a != strconv.Itoa(i) || b != strconv.Itoa(n) {
				return nil, fmt.Errorf("bad partition shard %q", text)
			}
			item.Shard = i - 1
			item.Count = n
		}
		seen.add(group)
		out = append(out, item)
	}
	return out, nil
}
func CheckLayout(rows []MatrixRow, p Policy) error {
	byOS := map[string]map[string][]Partition{}
	for _, row := range rows {
		items, err := ParsePartition(row.Partition, p)
		if err != nil {
			return err
		}
		if byOS[row.OS] == nil {
			byOS[row.OS] = map[string][]Partition{}
		}
		for _, i := range items {
			byOS[row.OS][i.Group] = append(byOS[row.OS][i.Group], i)
		}
	}
	for os, groups := range byOS {
		darwin := slices.ContainsFunc(p.Targets, func(t Target) bool { return t.Runner == os && t.GOOS == "darwin" })
		own := p.groupsFor(os)
		for group := range groups {
			if p.Groups[group] != "" && own[group] == "" {
				return fmt.Errorf("%s runs %s in its rest job", os, group)
			}
		}
		expected := len(own) + 1
		if darwin {
			expected++
		} else if len(groups[darwinRacePartition]) != 0 {
			return fmt.Errorf("%s cannot own the macOS race group", os)
		}
		if p.targetGOOS(os) != "" {
			expected++
		} else if len(groups[restCLIBenchPartition]) != 0 {
			return fmt.Errorf("%s cannot own the CLI and bench group", os)
		}
		if len(groups) != expected {
			return fmt.Errorf("%s has incomplete CI groups", os)
		}
		for group, items := range groups {
			n := items[0].Count
			seen := map[int]bool{}
			for _, i := range items {
				if i.Count != n || seen[i.Shard] {
					return fmt.Errorf("%s %s has mixed or duplicate shards", os, group)
				}
				seen[i.Shard] = true
			}
			if len(seen) != n {
				return fmt.Errorf("%s %s has missing shards", os, group)
			}
		}
	}
	if len(byOS) == 0 {
		return fmt.Errorf("empty test layout")
	}
	return nil
}
