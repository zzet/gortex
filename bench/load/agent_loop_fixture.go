package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Keep corpus size and the fan-in of the shared caller fixed as load changes.
const loopLanes = 32

type loopTarget struct {
	id                     int
	file, test, name       string
	dependency, packageDir string
}

func loopTargetFor(topology string, id int) loopTarget {
	dir, base := fmt.Sprintf("lane%02d", id), fmt.Sprintf("unitPrice%02d", id)
	if topology == "shared" {
		dir, base = "pricing", "unitPrice"
	}
	stem := fmt.Sprintf("%s/quote%02d", dir, id)
	return loopTarget{id, stem + ".go", stem + "_test.go", fmt.Sprintf("Quote%02d", id), base, dir}
}

func (t loopTarget) declaration(revision int) string {
	// Alternate spans: stale line coordinates can now bind a neighbour, not
	// just an older constant in an otherwise identical declaration.
	signature := "func " + t.name + "(units int) int"
	if revision%2 == 0 {
		return fmt.Sprintf("%s { return %s(units) + %d }", signature, t.dependency, revision)
	}
	return fmt.Sprintf("%s {\n\tbase := %s(units)\n\treturn base + %d\n}", signature, t.dependency, revision)
}

func (t loopTarget) source(revision int) string {
	return fmt.Sprintf("package pricing\n\n%s\n\nfunc Label%02d() string { return %q }\n", t.declaration(revision), t.id, t.name)
}

func newLoopFixture(ctx context.Context, root, topology string) (Corpus, error) {
	dir := filepath.Join(root, topology)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return Corpus{}, err
	}
	env := append(privateEnv(root, "", os.DevNull), "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
	if err := fixtureGit(ctx, env, dir, "init", "-q", "--initial-branch=main"); err != nil {
		return Corpus{}, err
	}
	write := func(file, text string) error {
		return os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600)
	}
	if err := write("go.mod", "module example.invalid/quotes\n\ngo 1.23\n"); err != nil {
		return Corpus{}, err
	}
	var calls []string
	for id := range loopLanes {
		t := loopTargetFor(topology, id)
		if err := os.MkdirAll(filepath.Join(dir, t.packageDir), 0o700); err != nil {
			return Corpus{}, err
		}
		if err := write(t.file, t.source(0)); err != nil {
			return Corpus{}, err
		}
		test := fmt.Sprintf(`package pricing

import "testing"

func Test%[1]s(t *testing.T) {
	if %[1]s(2) - %[1]s(1) != 100 {
		t.Fatal("wrong unit price")
	}
}
`, t.name)
		if err := write(t.test, test); err != nil {
			return Corpus{}, err
		}
		if topology == "independent" || id == 0 {
			base := fmt.Sprintf("package pricing\n\nfunc %s(units int) int { return 100 * units }\n", t.dependency)
			if err := write(t.packageDir+"/base.go", base); err != nil {
				return Corpus{}, err
			}
		}
		calls = append(calls, t.name+"(units)")
	}
	if topology == "shared" {
		basket := "package pricing\n\nfunc Basket(units int) int { return " + strings.Join(calls, " + ") + " }\n"
		if err := write("pricing/basket.go", basket); err != nil {
			return Corpus{}, err
		}
	}
	if err := fixtureGit(ctx, env, dir, "add", "--all"); err != nil {
		return Corpus{}, err
	}
	if err := fixtureGit(ctx, env, dir, "-c", "user.name=Benchmark", "-c", "user.email=bench@example.invalid", "commit", "-qm", "pricing fixture"); err != nil {
		return Corpus{}, err
	}
	sha, err := fixtureGitOutput(ctx, env, dir, "rev-parse", "HEAD")
	first := loopTargetFor(topology, 0)
	return Corpus{Label: "quotes", Source: dir, Commit: strings.TrimSpace(sha), File: first.file, Symbol: first.file + "::" + first.name, Query: first.name, ProposedSignature: "func " + first.name + "(units int) int"}, err
}
