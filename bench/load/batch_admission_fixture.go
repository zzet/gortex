package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Keep both the primary corpus and each source file the same size across cells.
const batchCoordinatorCap = 32

type batchTarget struct {
	file, before, after, symbol, declaration string
}

func batchTargetFor(agent, member int) batchTarget {
	key := fmt.Sprintf("%02dUnit%02d", agent, member)
	t := batchTarget{
		file:   "unit" + key + ".go",
		before: "package sample\n\nfunc Prior" + key + "() int { return 0 }\n",
	}
	t.setAfter("After" + key)
	return t
}

func (t *batchTarget) setAfter(symbol string) {
	t.symbol = symbol
	t.declaration = "func " + symbol + "() int { return 1 }"
	t.after = "package sample\n\n" + t.declaration + "\n"
}

func newBatchFixture(ctx context.Context, root string) (Corpus, error) {
	dir := filepath.Join(root, "fixture")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return Corpus{}, err
	}
	env := append(privateEnv(root, "", os.DevNull), "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
	if err := fixtureGit(ctx, env, dir, "init", "-q", "--initial-branch=main"); err != nil {
		return Corpus{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.invalid/sample\n\ngo 1.23\n"), 0o600); err != nil {
		return Corpus{}, err
	}
	for agent := range batchCoordinatorCap {
		for member := range 10 {
			t := batchTargetFor(agent, member)
			if err := os.WriteFile(filepath.Join(dir, t.file), []byte(t.before), 0o600); err != nil {
				return Corpus{}, err
			}
		}
	}
	if err := fixtureGit(ctx, env, dir, "add", "--all"); err != nil {
		return Corpus{}, err
	}
	if err := fixtureGit(ctx, env, dir, "-c", "user.name=Benchmark", "-c", "user.email=bench@example.invalid", "commit", "-qm", "batch fixture"); err != nil {
		return Corpus{}, err
	}
	sha, err := fixtureGitOutput(ctx, env, dir, "rev-parse", "HEAD")
	file := batchTargetFor(0, 0).file
	return Corpus{Label: "sample", Source: dir, Commit: strings.TrimSpace(sha), File: file, Query: "Prior00Unit00",
		Symbol: file + "::Prior00Unit00", ProposedSignature: "func Prior00Unit00() int"}, err
}

type batchRoute struct {
	Ready bool   `json:"ready"`
	State string `json:"state"`
	Dirty int64  `json:"dirty_generation_id"`
}

type batchCheckout struct {
	ID          string      `json:"checkout_id"`
	Incarnation string      `json:"incarnation"`
	Root        string      `json:"root_path"`
	Live        bool        `json:"coordinator_live"`
	Mode        string      `json:"effective_mode"`
	State       string      `json:"state"`
	Route       *batchRoute `json:"route"`
}

func (b batchCheckout) active() bool {
	return b.Route != nil && b.Route.Ready && b.Route.State == "active" && b.Route.Dirty > 0
}

type batchCatalog struct {
	Families []struct {
		ID        string          `json:"family_id"`
		Graph     string          `json:"primary_graph_id"`
		Prefix    string          `json:"primary_repo_prefix"`
		Checkouts []batchCheckout `json:"checkouts"`
	} `json:"families"`
}

type batchBarrier struct {
	At         time.Time       `json:"observed_at"`
	Registered int64           `json:"views_coordinators"`
	Status     json.RawMessage `json:"status"`
	Catalog    json.RawMessage `json:"catalog"`
	counters   map[string]int64
}

func batchCounters(raw json.RawMessage) (map[string]int64, error) {
	var status struct {
		Views struct {
			Counters map[string]int64 `json:"counters"`
		} `json:"views"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, err
	}
	if status.Views.Counters == nil {
		return nil, errors.New("status missing views counters")
	}
	return status.Views.Counters, nil
}

// list_checkouts is a catalog read on the primary session, never a graph
// selection on the new checkout. Read the registry gauge first: the live flag
// includes loops that are still being built and have not yet been registered.
func (b *batchBarrier) sample(ctx context.Context, p *privateRun, admin *socketClient) (batchCatalog, error) {
	var catalog batchCatalog
	var err error
	b.Status, err = control(ctx, p.Socket, "status", nil)
	if err != nil {
		return catalog, err
	}
	b.counters, err = batchCounters(b.Status)
	if err != nil {
		return catalog, err
	}
	// The status registry is sparse: an omitted zero gauge in a live block
	// is the normal primary-only baseline, not a missing status response.
	b.Registered = b.counters["views_coordinators"]
	args := map[string]any{"operation": "checkouts", "arguments": map[string]any{"format": "json", "max_bytes": 0, "max_tokens": 0}}
	b.Catalog, err = admin.call(ctx, "tools/call", map[string]any{"name": "workspace", "arguments": args})
	b.At = time.Now()
	if err == nil {
		err = checkToolResult(b.Catalog)
	}
	if err != nil {
		return catalog, err
	}
	payload, err := textPayload(b.Catalog, "content")
	if err != nil {
		return catalog, err
	}
	err = json.Unmarshal(payload, &catalog)
	return catalog, err
}

// Return rows in fixture order, not catalog order. A ready sibling, duplicate
// checkout ID, or unrelated increase in the global gauge cannot fill a slot.
func (b *batchBarrier) match(catalog batchCatalog, repos []privateRepo, family string, baseline int64) ([]batchCheckout, bool) {
	if len(catalog.Families) != 1 || b.counters["views_family_inventory_seconds{outcome=ok}|count"] < 1 ||
		b.Registered != baseline+int64(len(repos)-1) {
		return nil, false
	}
	f := catalog.Families[0]
	if f.ID == "" || family != "" && family != f.ID || f.Prefix == "" || f.Graph == "" || len(f.Checkouts) != len(repos) {
		return nil, false
	}
	seen := make(map[string]bool, len(repos))
	rows := make([]batchCheckout, len(repos))
	for i, repo := range repos {
		for _, row := range f.Checkouts {
			if filepath.Clean(row.Root) == repo.Path {
				rows[i] = row
				break
			}
		}
		r := rows[i]
		if r.ID == "" || r.Incarnation == "" || seen[r.ID] || r.State != "checkout_ready" ||
			i == 0 && r.Mode != "dedicated" || i != 0 && (!r.Live || r.Mode != "automatic") {
			return nil, false
		}
		seen[r.ID] = true
	}
	return rows, true
}

func (c *batchCell) barrier(ctx context.Context, p *privateRun, admin *socketClient, poll time.Duration, primaryOnly bool) ([]batchCheckout, error) {
	b := &c.Send
	if primaryOnly {
		b = &c.Baseline
	}
	for {
		catalog, err := b.sample(ctx, p, admin)
		if err != nil {
			return nil, err
		}
		rows, ok := b.match(catalog, p.Repos, c.Family, c.Baseline.Registered)
		if ok {
			f := catalog.Families[0]
			if primaryOnly {
				c.Family, c.Prefix = f.ID, f.Prefix
				return rows, nil
			}
			if cap, present := b.counters["views_coordinator_cap"]; present && cap != batchCoordinatorCap {
				return nil, fmt.Errorf("unexpected live coordinator cap %d", cap)
			}
			if c.RegisteredAt.IsZero() {
				c.RegisteredAt = b.At
				ms := milliseconds(b.At.Sub(c.Created))
				c.RegistrationMS = &ms
			}
			if c.State == "first" || allBatchRoutesActive(rows[1:]) {
				return rows[1:], nil
			}
			if c.Registration == nil {
				captured := *b
				c.Registration = &captured
			}
		}
		if err := waitContext(ctx, poll); err != nil {
			return nil, fmt.Errorf("batch barrier (primary_only=%t, registered=%d, repos=%d): %w", primaryOnly, b.Registered, len(p.Repos), err)
		}
	}
}

func allBatchRoutesActive(rows []batchCheckout) bool {
	for _, r := range rows {
		if !r.active() {
			return false
		}
	}
	return true
}
