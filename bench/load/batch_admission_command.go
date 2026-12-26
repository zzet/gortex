package main

import (
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type batchOptions struct {
	Scratch     string        `json:"scratch"`
	Agents      int           `json:"agents"`
	Files       int           `json:"files"`
	Topology    string        `json:"topology"`
	State       string        `json:"state"`
	Routed      bool          `json:"routed_control"`
	Neighbour   bool          `json:"neighbour"`
	EditACK     string        `json:"edit_ack"`
	Deadline    time.Duration `json:"deadline_ns"`
	CallTimeout time.Duration `json:"call_timeout_ns"`
	Setup       time.Duration `json:"setup_timeout_ns"`
	Poll        time.Duration `json:"poll_ns"`
	Hardware    string        `json:"hardware"`
	Affinity    string        `json:"affinity"`
	Filesystem  string        `json:"filesystem"`
}

type batchBuild struct {
	Path   string `json:"path"`
	SHA    string `json:"git_sha"`
	Digest string `json:"sha256"`
	Go     string `json:"go"`
	CGO    string `json:"cgo_enabled"`
}

func (b *batchBuild) pin() error {
	var err error
	b.SHA, err = binaryRevision(b.Path, b.SHA)
	if err != nil {
		return err
	}
	b.Digest, err = discoveryFileSHA(b.Path)
	if err != nil {
		return err
	}
	info, err := buildinfo.ReadFile(b.Path)
	if err != nil {
		return err
	}
	b.Go = info.GoVersion
	for _, s := range info.Settings {
		if s.Key == "CGO_ENABLED" {
			b.CGO = s.Value
		}
	}
	return nil
}

type batchCell struct {
	Files          int                     `json:"files"`
	Agents         int                     `json:"agents"`
	Topology       string                  `json:"topology"`
	State          string                  `json:"state"`
	Stress         bool                    `json:"stress"`
	Root           string                  `json:"artifact_root"`
	Family         string                  `json:"family_id"`
	Prefix         string                  `json:"repo_prefix"`
	Baseline       batchBarrier            `json:"baseline"`
	Created        time.Time               `json:"creation_started"`
	RegisteredAt   time.Time               `json:"registered_at"`
	RegistrationMS *float64                `json:"creation_to_registration_ms"`
	Registration   *batchBarrier           `json:"registration_if_before_send,omitempty"`
	Send           batchBarrier            `json:"pre_send"`
	After          json.RawMessage         `json:"after_status"`
	RouteWaits     *int64                  `json:"mutation_route_waits"`
	Misses         int                     `json:"already_active_first_edit_samples"`
	BurstMetrics   map[string]Metric       `json:"burst_metrics"`
	BurstRequests  batchRequests           `json:"burst_requests"`
	Trials         []batchTrial            `json:"trials"`
	Summary        map[string]batchSummary `json:"summary_by_starting_route"`
	Neighbour      *batchNeighbour         `json:"neighbour,omitempty"`
	Error          string                  `json:"error,omitempty"`
}

func batchMatrix(o batchOptions) []batchCell {
	var cells []batchCell
	for _, state := range []string{"first", "active"} {
		for _, topology := range []string{"shared", "independent"} {
			for _, files := range []int{1, 10} {
				for _, agents := range []int{1, 8, 32} {
					if (o.State == "both" || state == o.State) && (o.Topology == "both" || topology == o.Topology) &&
						(o.Files == 0 || o.Files == files) && (o.Agents == 0 || o.Agents == agents) {
						cells = append(cells, batchCell{
							Files: files, Agents: agents, Topology: topology, State: state,
							Stress: topology == "shared" && agents > 1,
						})
					}
				}
			}
		}
	}
	return cells
}

func batchAdmissionCommand(ctx context.Context, args []string) error {
	var o batchOptions
	var product, harness batchBuild
	f := flag.NewFlagSet("batch-admission", flag.ContinueOnError)
	f.StringVar(&product.Path, "binary", "", "explicit Gortex binary for the private child")
	f.StringVar(&product.SHA, "git-sha", "", "product revision if not stamped in the binary")
	f.StringVar(&harness.SHA, "harness-sha", "", "load revision if not stamped in the binary")
	f.StringVar(&o.Scratch, "scratch", "", "parent of a fresh artifact directory")
	f.StringVar(&o.Hardware, "hardware", "", "CPU, RAM and disk description")
	f.StringVar(&o.Affinity, "affinity", "", "CPU affinity applied to this process and its children")
	f.IntVar(&o.Files, "files", 0, "distinct files per batch: 1, 10 or 0 for both")
	f.StringVar(&o.Filesystem, "filesystem", "", "scratch filesystem and backing (label tmpfs separately)")
	f.IntVar(&o.Agents, "agents", 0, "concurrent agents: 1, 8, 32 or 0 for all")
	f.StringVar(&o.Topology, "topology", "both", "shared, independent or both")
	f.StringVar(&o.State, "state", "both", "first, active or both")
	f.BoolVar(&o.Routed, "routed", false, "explicit graph.syntax routed batch control")
	f.BoolVar(&o.Neighbour, "neighbour", false, "single-file edits in one more checkout during the batches, and build-lane holds")
	f.StringVar(&o.EditACK, "edit-ack", "local", "local or full")
	f.DurationVar(&o.Setup, "setup-timeout", 2*time.Minute, "private setup and registration budget per cell")
	f.DurationVar(&o.Deadline, "deadline", 45*time.Second, "budget per agent, including reconciliation and publication")
	f.DurationVar(&o.CallTimeout, "call-timeout", 12*time.Second, "individual call budget inside the agent deadline")
	f.DurationVar(&o.Poll, "poll", 25*time.Millisecond, "delay between observations")
	if err := f.Parse(args); err != nil {
		return err
	}
	cells := batchMatrix(o)
	if f.NArg() != 0 || len(cells) == 0 || product.Path == "" || o.Scratch == "" || o.Hardware == "" || o.Affinity == "" || o.Filesystem == "" ||
		o.Setup <= 0 || o.CallTimeout <= 0 || o.Deadline <= o.CallTimeout || o.Poll <= 0 || o.EditACK != "local" && o.EditACK != "full" {
		return errors.New("batch-admission requires --binary, --scratch, --hardware, --affinity, --filesystem, a valid matrix, --edit-ack local|full, positive durations and --deadline > --call-timeout")
	}
	for _, c := range cells {
		if o.Neighbour && c.Topology == "independent" && c.Agents == batchCoordinatorCap {
			return fmt.Errorf("--neighbour needs a checkout of its own, but %d independent agents take the whole coordinator limit", c.Agents)
		}
	}
	var err error
	harness.Path, err = os.Executable()
	if err != nil {
		return err
	}
	for _, build := range []*batchBuild{&product, &harness} {
		if err := build.pin(); err != nil {
			return fmt.Errorf("pin %s: %w", build.Path, err)
		}
	}
	if err := os.MkdirAll(o.Scratch, 0o700); err != nil {
		return err
	}
	parent, err := canonicalPath(o.Scratch)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp(parent, "batch-admission-")
	if err != nil {
		return err
	}
	host, _, err := inspectHost("native", root)
	if err != nil {
		return err
	}
	corpus, err := newBatchFixture(ctx, root)
	if err != nil {
		return err
	}
	report := struct {
		Version   int          `json:"schema_version"`
		Benchmark string       `json:"benchmark"`
		Options   batchOptions `json:"options"`
		Product   batchBuild   `json:"product"`
		Harness   batchBuild   `json:"harness"`
		Host      Host         `json:"host"`
		Fixture   string       `json:"fixture_commit"`
		Cap       int          `json:"max_live_coordinators"`
		Cells     []batchCell  `json:"cells"`
	}{2, "batch-admission", o, product, harness, host, corpus.Commit, batchCoordinatorCap, nil}
	path := filepath.Join(root, "report.json")
	fmt.Fprintf(os.Stderr, "batch-admission report: %s\n", path)
	var failures []error
	for _, cell := range cells {
		if ctx.Err() != nil {
			break
		}
		if err := cell.run(ctx, o, root, product.Path, corpus); err != nil {
			cell.Error = err.Error()
			failures = append(failures, fmt.Errorf("%s/%s/%d files/%d agents: %w", cell.State, cell.Topology, cell.Files, cell.Agents, err))
		}
		report.Cells = append(report.Cells, cell)
		if err := writeStartupJSON(path, report); err != nil {
			return err
		}
	}
	return errors.Join(ctx.Err(), errors.Join(failures...))
}

func (c *batchCell) run(ctx context.Context, o batchOptions, root, binary string, corpus Corpus) (result error) {
	boot, cancel := context.WithTimeout(ctx, o.Setup)
	defer cancel()
	p, err := newPrivateRun(boot, root, binary, []Corpus{corpus})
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
		result = errors.Join(result, stopErr, logErr, os.RemoveAll(p.SocketDir))
	}()
	p.editACKMode = o.EditACK
	configured, err := p.writeBootRepos(true)
	if err != nil {
		return err
	}
	views := map[string]any{"lazy_worktree_activation": false, "max_live_coordinators": batchCoordinatorCap}
	if err := writeStartupJSON(p.Config, map[string]any{"views": views, "edit": map[string]string{"ack": o.EditACK}}); err != nil {
		return err
	}
	started := time.Now()
	if err := p.start(); err != nil {
		return err
	}
	if _, _, err := p.awaitReady(boot, started, configured); err != nil {
		return err
	}
	sessions := c.Agents + 1
	if o.Neighbour {
		sessions++
	}
	clients := make([]*socketClient, 0, sessions)
	defer func() { closeClients(clients) }()
	// Initialize in the primary before creating any link. This neither
	// activates a linked checkout nor spends its cold window opening sockets.
	for range sessions {
		client, err := openMCP(boot, p.Socket, p.Repos[0].Path)
		if err != nil {
			return err
		}
		clients = append(clients, client)
	}
	if _, err := c.barrier(boot, p, clients[0], o.Poll, true); err != nil {
		return fmt.Errorf("initial inventory: %w", err)
	}
	count := 1
	if c.Topology == "independent" {
		count = c.Agents
	}
	trials := make([]batchTrial, c.Agents)
	agents := make([]batchAgent, c.Agents)
	for i := range agents {
		trials[i].Agent = i
		agents[i] = batchAgent{batchTrial: &trials[i], opts: o, client: clients[i+1], socket: p.Socket}
		agents[i].repo.Prefix = c.Prefix
		agents[i].prepare(c.Files)
	}
	linked := count
	if o.Neighbour {
		linked++ // the last one
	}
	// Resolve platform counters before opening the first-edit window.
	sampler := newProcessSampler()
	c.Created = time.Now()
	if err := p.addWorktrees(boot, linked); err != nil {
		return err
	}
	rows, err := c.barrier(boot, p, clients[0], o.Poll, false)
	if err != nil {
		return fmt.Errorf("linked admission: %w", err)
	}
	cancel()
	c.Trials = trials
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for i := range agents {
		slot := i % count
		a := &agents[i]
		a.Checkout, a.repo = rows[slot], p.Repos[slot+1]
		a.repo.Prefix = c.Prefix
		a.view["checkout_id"] = a.Checkout.ID
		wg.Go(func() {
			<-begin
			step, done := context.WithTimeout(ctx, o.Deadline)
			defer done()
			if err := a.observe(step, c.Send.At); err != nil {
				a.Error = err.Error()
			}
		})
	}
	burst, neighbour := make(chan struct{}), make(chan error, 1)
	if o.Neighbour {
		c.Neighbour = &batchNeighbour{Checkout: rows[count], opts: o, client: clients[c.Agents+1], socket: p.Socket, repo: p.Repos[count+1]}
		c.Neighbour.repo.Prefix = c.Prefix
		go func() {
			<-begin
			neighbour <- c.Neighbour.run(ctx, burst)
		}()
	} else {
		neighbour <- nil
	}
	monitor := startMonitor(p, sampler, "")
	close(begin)
	wg.Wait()
	close(burst)
	neighbourErr := <-neighbour
	phase := Phase{Metrics: make(map[string]Metric)}
	monitor.finish(&phase)
	c.BurstMetrics = map[string]Metric{
		"start_store_bytes": monitor.firstSizes.store,
		"end_store_bytes":   monitor.lastSizes.store,
		"start_wal_bytes":   monitor.firstSizes.wal,
		"end_wal_bytes":     monitor.lastSizes.wal,
	}
	for _, key := range []string{"peak_store_bytes", "peak_wal_bytes", "diskio_written_bytes", "syscall_written_bytes", "logical_written_bytes"} {
		c.BurstMetrics[key] = phase.Metrics[key]
	}
	capture, finish := context.WithTimeout(ctx, o.CallTimeout)
	c.After, err = control(capture, p.Socket, "status", nil)
	finish()
	if err == nil {
		var counters map[string]int64
		if counters, err = batchCounters(c.After); err == nil {
			waits := batchRouteWaits(counters) - batchRouteWaits(c.Send.counters)
			c.RouteWaits = &waits
		}
	}
	c.BurstRequests = make(batchRequests)
	if n := c.Neighbour; n != nil {
		n.BurstRequests = make(batchRequests)
		n.BurstRequests.add(n.calls)
		c.BurstRequests["lane.status"] = batchRequestCount{Attempts: n.Lane.Attempts, Failed: n.Lane.Failed}
		neighbourErr = n.finish(ctx, neighbourErr)
	}
	for i := range agents {
		a := &agents[i]
		if check := a.checkFiles(p.Repos[0].Path); check != nil {
			a.Error = strings.TrimSpace(a.Error + " " + check.Error())
		}
		if a.Error != "" {
			err = errors.Join(err, fmt.Errorf("agent %d: %s", i, a.Error))
		}
		path := filepath.Join(c.Root, fmt.Sprintf("agent-%02d.json", i))
		attempts := append(a.calls, a.sourceCalls...)
		c.BurstRequests.add(attempts)
		slices.SortFunc(attempts, func(a, b batchCall) int { return a.Send.Compare(b.Send) })
		err = errors.Join(err, writeStartupJSON(path, attempts))
		a.calls, a.sourceCalls = nil, nil
	}
	if c.Neighbour != nil {
		err = errors.Join(err, neighbourErr, writeStartupJSON(filepath.Join(c.Root, "neighbour.json"), c.Neighbour.calls))
	}
	c.summarize()
	return err
}

type batchRequests map[string]batchRequestCount

type batchRequestCount struct {
	Attempts int `json:"attempts"`
	NotSent  int `json:"not_sent,omitempty"`
	Refused  int `json:"refused"`
	Failed   int `json:"failed"`
	NotExact int `json:"not_exact,omitempty"`
}

// Aggregate after the burst, without a shared counter on the request path.
func (r batchRequests) add(calls []batchCall) {
	for i := range calls {
		call := &calls[i]
		count := r[call.Kind]
		count.Attempts++
		switch {
		case call.Send.IsZero():
			count.NotSent++
		case call.RPC != nil && (loopRPCFailure(call.RPC) == "not_admitted:server_busy" || editProbeToolError(call.Result)):
			count.Refused++
		case call.Error != "":
			count.Failed++
		case call.NotExact:
			count.NotExact++
		}
		r[call.Kind] = count
	}
}

func batchRouteWaits(counters map[string]int64) int64 {
	var total int64
	for key, n := range counters {
		if strings.HasPrefix(key, "views_mutation_route_wait_total{outcome=") {
			total += n
		}
	}
	return total
}

// Keep missed cold windows out of the first-edit latency distribution. Counts
// are logical offers except for explicitly labelled per-attempt and file data.
type batchSummary struct {
	Offered        int            `json:"offered"`
	FirstCommit    int            `json:"first_try_confirmed"`
	Refusals       map[string]int `json:"refused_attempts_by_reason"`
	Resends        int            `json:"resends"`
	Replays        int            `json:"identical_replays"`
	NativeAllowed  int            `json:"native_permission_observed"`
	NativeExecuted int            `json:"native_writes_executed"`
	Ambiguous      int            `json:"ambiguous_attempts"`
	Timeouts       int            `json:"ambiguous_timeouts"`
	Verified       int            `json:"verified_completions"`
	Superseded     int            `json:"superseded_publications"`
	Failed         int            `json:"final_failures"`
	Unconfirmed    int            `json:"without_disk_confirmation"`
	Unpublished    int            `json:"unverified_publications_after_confirmation"`
	Unread         int            `json:"unresolved_targets_after_confirmation"`
	ACK            Distribution   `json:"successful_rpc_to_disk_ack"`
	Success        Distribution   `json:"first_send_to_confirmation"`
	Publication    Distribution   `json:"ack_to_verified_publication"`
	Readback       Distribution   `json:"confirmation_to_first_exact_readback_per_file"`
}

func (c *batchCell) summarize() {
	c.Summary = make(map[string]batchSummary)
	for _, route := range []string{"active", "not_ready"} {
		var ack, success, pub, read []float64
		s := batchSummary{Refusals: make(map[string]int)}
		for i := range c.Trials {
			t := &c.Trials[i]
			if t.Checkout.active() != (route == "active") {
				continue
			}
			s.Offered++
			if c.State == "first" && t.Checkout.active() {
				c.Misses++
			}
			if t.FirstCommit {
				s.FirstCommit++
			}
			for _, reason := range t.Refusals {
				s.Refusals[reason]++
			}
			s.Resends += t.Resends
			s.Replays += t.Replays
			if t.NativeAllowed {
				s.NativeAllowed++
			}
			s.Ambiguous += t.Ambiguous
			s.Timeouts += t.Timeouts
			switch {
			case t.Error != "":
				s.Failed++
			case t.Graph == "superseded":
				s.Superseded++
			default:
				s.Verified++
			}
			if t.ACKMS != nil {
				ack = append(ack, *t.ACKMS)
			}
			if t.SuccessMS == nil {
				s.Unconfirmed++
				continue
			}
			success = append(success, *t.SuccessMS)
			if t.Graph != "superseded" {
				if t.VerifiedGraphMS == nil {
					s.Unpublished++
				}
				s.Unread += c.Files - len(t.Readbacks)
			}
			if t.PublicationMS != nil {
				pub = append(pub, *t.PublicationMS)
			}
			for _, ms := range t.Readbacks {
				read = append(read, ms)
			}
		}
		if s.Offered != 0 {
			s.ACK, s.Success = distribution(ack, "ms"), distribution(success, "ms")
			s.Publication, s.Readback = distribution(pub, "ms"), distribution(read, "ms")
			c.Summary[route] = s
		}
	}
}
