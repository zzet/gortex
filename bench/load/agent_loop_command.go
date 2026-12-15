package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/tokens"
)

type loopOptions struct {
	Binary   string        `json:"binary"`
	Scratch  string        `json:"scratch"`
	Agents   int           `json:"agents"`
	Topology string        `json:"topology"`
	Loops    int           `json:"loops"`
	Deadline time.Duration `json:"deadline_ns"`
	Poll     time.Duration `json:"poll_ns"`
	EditStep string        `json:"edit_step"`
	EditACK  string        `json:"edit_ack,omitempty"`
}

type loopCell struct {
	Topology string       `json:"topology"`
	Agents   int          `json:"agents"`
	Root     string       `json:"artifact_root"`
	Commit   string       `json:"fixture_commit"`
	Checkout string       `json:"checkout_id"`
	Summary  *loopSummary `json:"summary"`
	Loops    []loopResult `json:"loops"`
	Error    string       `json:"error,omitempty"`
}

func agentLoopCommand(ctx context.Context, args []string) error {
	var o loopOptions
	f := flag.NewFlagSet("agent-loop", flag.ContinueOnError)
	f.StringVar(&o.Binary, "binary", "", "explicit Gortex binary for the private child")
	f.StringVar(&o.Scratch, "scratch", "", "parent of a fresh artifact directory")
	f.IntVar(&o.Agents, "agents", 0, "concurrent sessions: 1, 4, 8, 32 or 0 for all")
	f.StringVar(&o.Topology, "topology", "both", "independent, shared or both")
	f.IntVar(&o.Loops, "loops", 2, "edits per agent in the same session")
	f.DurationVar(&o.Deadline, "deadline", 10*time.Second, "budget per logical step, including publication retries")
	f.DurationVar(&o.Poll, "poll", 50*time.Millisecond, "delay between read-only publication probes")
	f.StringVar(&o.EditStep, "edit-step", "file", "edit each loop through edit.file or edit.symbol")
	f.StringVar(&o.EditACK, "edit-ack", "", "owned daemon edit.ack policy: local or full; omit to keep the product default (local)")
	if err := f.Parse(args); err != nil {
		return err
	}
	counts := []int{1, 4, 8, 32}
	topologies := []string{"independent", "shared"}
	if f.NArg() != 0 || o.Binary == "" || o.Scratch == "" || o.Loops < 1 || o.Deadline <= 0 || o.Poll <= 0 ||
		o.Agents != 0 && !slices.Contains(counts, o.Agents) || o.Topology != "both" && !slices.Contains(topologies, o.Topology) ||
		o.EditStep != "file" && o.EditStep != "symbol" || o.EditACK != "" && o.EditACK != "local" && o.EditACK != "full" {
		return errors.New("agent-loop requires --binary, --scratch, --agents 0|1|4|8|32, --topology independent|shared|both, --edit-step file|symbol, an optional --edit-ack local|full and positive loops/deadline/poll")
	}
	sha, err := discoveryFileSHA(o.Binary)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(o.Scratch, 0o700); err != nil {
		return err
	}
	parent, err := canonicalPath(o.Scratch)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp(parent, "agent-loop-")
	if err != nil {
		return err
	}
	report := struct {
		Version   int         `json:"schema_version"`
		Benchmark string      `json:"benchmark"`
		Options   loopOptions `json:"options"`
		BinarySHA string      `json:"binary_sha256"`
		Tokenizer string      `json:"tokenizer"`
		Cells     []loopCell  `json:"cells"`
	}{1, "agent-loop", o, sha, "cl100k_base", nil}
	if !tokens.EncoderReady() {
		report.Tokenizer = "chars/4"
	}
	path := filepath.Join(root, "report.json")
	fmt.Fprintf(os.Stderr, "agent-loop report: %s\n", path)
	var failures []error
	for _, topology := range topologies {
		if o.Topology != "both" && topology != o.Topology || ctx.Err() != nil {
			continue
		}
		corpus, err := newLoopFixture(ctx, root, topology)
		if err != nil {
			return err
		}
		for _, agents := range counts {
			if o.Agents != 0 && agents != o.Agents || ctx.Err() != nil {
				continue
			}
			cell := loopCell{Topology: topology, Agents: agents, Commit: corpus.Commit}
			if err := cell.run(ctx, o, root, corpus); err != nil {
				cell.Error = err.Error()
				failures = append(failures, fmt.Errorf("%s/%d: %w", topology, agents, err))
			}
			report.Cells = append(report.Cells, cell)
			if err := writeStartupJSON(path, report); err != nil {
				return err
			}
		}
	}
	err = json.NewEncoder(os.Stdout).Encode(report)
	return errors.Join(ctx.Err(), errors.Join(failures...), err)
}

func (c *loopCell) run(ctx context.Context, o loopOptions, root string, corpus Corpus) (resultErr error) {
	boot, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	p, err := newPrivateRun(boot, root, o.Binary, []Corpus{corpus})
	if err != nil {
		return err
	}
	c.Root = p.Root
	defer func() {
		stop, done := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer done()
		_, forced, stopErr := p.stop(stop)
		if forced {
			stopErr = errors.Join(stopErr, errors.New("private daemon required forced shutdown"))
		}
		_, crashes, logErr := collectLogs(p.Root)
		for name, count := range crashes {
			if count > 0 {
				logErr = errors.Join(logErr, fmt.Errorf("daemon logs: %s=%d", name, count))
			}
		}
		resultErr = errors.Join(resultErr, stopErr, logErr, os.RemoveAll(p.SocketDir))
	}()
	if err := p.addWorktree(boot); err != nil {
		return err
	}
	p.editACKMode = o.EditACK
	configured, err := p.writeBootRepos(true)
	if err != nil {
		return err
	}
	start := time.Now()
	if err := p.start(); err != nil {
		return err
	}
	gate, _, err := p.awaitReady(boot, start, configured)
	if err != nil {
		return err
	}
	var state readiness
	if err := json.Unmarshal(gate["readiness"], &state); err != nil {
		return err
	}
	repo := p.Repos[1]
	for _, tracked := range state.TrackedRepos {
		if filepath.Clean(tracked.Path) == filepath.Clean(p.Repos[0].Path) {
			repo.Prefix = tracked.Prefix
		}
	}
	clients := make([]*socketClient, 0, c.Agents)
	defer func() { closeClients(clients) }()
	for range c.Agents {
		client, err := openMCP(boot, p.Socket, repo.Path)
		if err != nil {
			return err
		}
		clients = append(clients, client)
	}
	phase := Phase{Gate: gate}
	if err := preflightRoot(boot, p, clients[0], repo, true, 10*time.Second, &phase); err != nil {
		return err
	}
	var receipt struct {
		View struct {
			Checkout string `json:"checkout_id"`
		} `json:"view"`
	}
	if err := json.Unmarshal(gate[repo.Corpus.Label+".view"], &receipt); err != nil {
		return err
	}
	c.Checkout = receipt.View.Checkout
	if c.Checkout == "" {
		return errors.New("exact linked view has no checkout identity")
	}
	cancel()

	// All sessions are connected before the first task. Each goroutine owns
	// one file and its result slice; no client locks serialize the edit RPCs.
	c.Loops = make([]loopResult, c.Agents*o.Loops)
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for id, client := range clients {
		a := loopAgent{client: client, opts: o, run: p, repo: repo, target: loopTargetFor(c.Topology, id), checkout: c.Checkout}
		wg.Go(func() {
			<-begin
			a.develop(ctx, c.Loops[id*o.Loops:(id+1)*o.Loops])
		})
	}
	close(begin)
	wg.Wait()
	if err := c.recordAttempts(); err != nil {
		return err
	}
	c.Summary = summarizeLoops(c.Loops)
	return ctx.Err()
}
