package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("LOAD_SEARCH_REFUSAL_ENV_PROBE") == "selected-env-observation" {
		os.Exit(runSearchRefusalEnvProbe())
	}
	if mode := os.Getenv("LOAD_DAEMON_FIXTURE"); mode != "" {
		os.Exit(fixtureDaemon(mode))
	}
	os.Exit(m.Run())
}

// This subprocess consumes the same owned global config and wire handshake as
// a real daemon. It proves the whole lifecycle/gate/artifact path without an
// application build, grammar bundle, network service, or existing daemon.
func fixtureDaemon(mode string) int {
	if mode == "crash" {
		fmt.Fprintln(os.Stderr, "panic: synthetic daemon crash")
		return 2
	}
	// The startup probe runs the CLI and the hook through the same binary;
	// answer them as against a ready daemon instead of starting another one.
	grepMarker := filepath.Join(filepath.Dir(os.Getenv("GORTEX_DAEMON_PIDFILE")), "fixture-startup-grep")
	for _, arg := range os.Args[1:] {
		switch arg {
		case "call":
			fmt.Println(`{"results":[]}`)
			return 0
		case "hook":
			if mode == "startup-scope-evidence" {
				return fixtureStartupGrep(grepMarker)
			}
			return 0
		}
	}
	data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "gortex", "config.yaml"))
	if err != nil {
		return 3
	}
	var config struct {
		Repos []struct {
			Path string `json:"path"`
			Name string `json:"name"`
		} `json:"repos"`
	}
	if json.Unmarshal(data, &config) != nil || len(config.Repos) == 0 {
		return 4
	}
	var nativeCorpus Corpus
	var nativeReplies func(stubFrame) (any, *rpcError)
	if mode == "native" {
		if json.Unmarshal([]byte(os.Getenv("LOAD_NATIVE_CORPUS")), &nativeCorpus) != nil {
			return 6
		}
		nativeReplies = editProbeDiskReplies(nativeCorpus, config.Repos[0].Path, func(err error) { panic(err) })
	}
	listener, err := net.Listen("unix", os.Getenv("GORTEX_DAEMON_SOCKET"))
	if err != nil {
		return 5
	}
	defer listener.Close()
	if mode == "startup-scope-evidence" {
		_ = os.Remove(grepMarker)
		for _, socket := range []string{listener.Addr().String() + ".other", listener.Addr().String()} {
			_ = json.NewEncoder(os.Stderr).Encode(map[string]any{"msg": "daemon: serving", "ts": float64(time.Now().UnixNano()) / 1e9, "socket": socket})
		}
	}
	// A loopback pprof listener whose heap endpoint serves a fixed body that
	// names any forced collection, so captured profiles are recognisable.
	pprof, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 6
	}
	defer pprof.Close()
	go func() {
		_ = http.Serve(pprof, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/debug/pprof/heap" {
				_, _ = w.Write([]byte("fixture-heap-profile gc=" + r.URL.Query().Get("gc")))
				return
			}
			http.NotFound(w, r)
		}))
	}()
	// Linked checkouts get a view the first time a control search names them;
	// daemon_health reports how many there are as its coordinator count.
	var viewsMu sync.Mutex
	views := make(map[string]bool)
	// Configured roots already own their primary coordinators. Linked views
	// join the same census when a control search first names the checkout.
	for _, repo := range config.Repos {
		views[filepath.Clean(repo.Path)] = true
	}
	coordinators := func() int {
		viewsMu.Lock()
		defer viewsMu.Unlock()
		return len(views)
	}
	var shutdown sync.Once
	var warmupCalls atomic.Uint64
	for {
		conn, err := listener.Accept()
		if err != nil {
			return 0
		}
		go func() {
			defer conn.Close()
			decoder := json.NewDecoder(conn)
			var writeMu sync.Mutex
			encode := func(value any) error {
				writeMu.Lock()
				defer writeMu.Unlock()
				return json.NewEncoder(conn).Encode(value)
			}
			var handshake map[string]any
			if decoder.Decode(&handshake) != nil {
				return
			}
			if encode(map[string]any{"ok": true, "daemon_version": "fixture-v1"}) != nil {
				return
			}
			healthDone := make(chan struct{})
			defer close(healthDone)
			var healthOnce sync.Once
			for {
				var frame stubFrame
				if decoder.Decode(&frame) != nil {
					return
				}
				if frame.Kind != "" {
					var result any
					switch frame.Kind {
					case "probe":
						var repos []any
						var roots []string
						ready := true
						if mode == "startup-scope-evidence" {
							_, grepErr := os.Stat(grepMarker)
							ready = grepErr == nil
						}
						state := "ready"
						if !ready {
							state = "running"
						}
						for _, repo := range config.Repos {
							repos = append(repos, map[string]any{"path": repo.Path, "prefix": repo.Name, "state": state})
							roots = append(roots, repo.Path)
						}
						result = map[string]any{"ready": ready, "enriched": ready, "tracked_repos": repos, "loaded_roots": roots}
					case "status":
						result = map[string]any{"ready": true, "enriched": true, "views": map[string]any{"coordinators": coordinators()}, "storage": map[string]any{"wal_pending_frames": 0}, "pprof_addr": pprof.Addr().String()}
					case "search_symbols":
						checkoutID := ""
						if path, _ := frame.Params["path"].(string); path != "" {
							viewsMu.Lock()
							views[filepath.Clean(path)] = true
							viewsMu.Unlock()
							checkoutID = "fixture-checkout-" + filepath.Base(path)
						}
						result = map[string]any{"view": map[string]any{"kind": "worktree", "exact": true, "repo_prefix": config.Repos[0].Name, "checkout_id": checkoutID}}
					case "shutdown":
						result = map[string]any{"stopping": true}
					default:
						result = map[string]any{}
					}
					if encode(map[string]any{"ok": true, "result": result}) != nil {
						return
					}
					if frame.Kind == "shutdown" {
						shutdown.Do(func() { _ = listener.Close() })
						return
					}
					continue
				}
				if frame.ID == 0 {
					continue
				}
				var result any = map[string]any{}
				switch frame.Method {
				case "resources/read":
					payload := `{"total_nodes":20,"total_edges":19,"runtime":{"heap_alloc_bytes":1024}}`
					if frame.Params["uri"] == "gortex://communities" {
						payload = `{"communities":[{"id":"fixture"}],"returned":1,"total":1}`
					}
					result = map[string]any{"contents": []any{map[string]any{"type": "text", "text": payload}}}
				case "tools/call":
					if frame.Params["name"] != "session" {
						warmupCalls.Add(1)
					}
					arguments, _ := frame.Params["arguments"].(map[string]any)
					switch {
					case mode == "startup-scope-evidence":
						name, tools := frame.Params["name"], handshake["tools"]
						var refusal *rpcError
						if name == "graph_stats" || (name == "workspace" && arguments["operation"] == "graph") {
							refusal = &rpcError{Code: -32000, Message: "repository loading",
								Data: map[string]any{"error_code": "repo_loading", "retryable": true, "phase": "starting", "percent": 0}}
						}
						if (tools == "core" && name == "capabilities") || (tools == "facade-v1" && name == "tools_search") {
							refusal = &rpcError{Code: -32601, Message: "hidden tool"}
						}
						if refusal != nil {
							if encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "error": refusal}) != nil {
								return
							}
							continue
						}
						switch name {
						case "tools_search":
							result = stubContent(map[string]any{"query": arguments["query"], "tools": []map[string]string{{"name": "index_health"}}})
						case "capabilities":
							result = stubContent(map[string]any{"surface_version": "facade-v1", "domains": []map[string]string{{"name": "workspace"}}})
						default:
							result = stubContent(map[string]any{"status": "loading", "phase": "starting", "percent": 0,
								"repos": []map[string]string{{"path": config.Repos[0].Path, "state": "running"}}})
						}
					case frame.Params["name"] == "analyze" && arguments["kind"] == "co_change":
						// The settled mine has no co-change rows for the pinned target.
						target, _ := arguments["target"].(map[string]any)
						result = stubContent(map[string]any{"target_file": target["file"], "co_changing": []any{}, "total": 0, "truncated": false})
					case frame.Params["name"] == "analyze":
						result = stubContent(map[string]any{"hotspots": []any{}, "total": 0})
					case frame.Params["name"] == "session" && arguments["channel"] == "daemon_health" && arguments["operation"] == "subscribe":
						interval := time.Second
						if extra, ok := arguments["arguments"].(map[string]any); ok {
							if ms, ok := extra["interval_ms"].(float64); ok && ms > 0 {
								interval = time.Duration(ms) * time.Millisecond
							}
						}
						healthOnce.Do(func() {
							sendHealth := func(initial bool) error {
								health := map[string]any{"ts": time.Now().UTC().Format(time.RFC3339Nano), "coordinators": coordinators(), "sqlite_page_cache_bytes": 4096, "initial_replay": initial, "fixture_warmup_calls": warmupCalls.Load()}
								return encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/daemon_health", "params": health})
							}
							// Production delivers its initial replay before the subscribe
							// reply. Keep that causal boundary independent of clock ticks.
							if sendHealth(true) != nil {
								return
							}
							go func() {
								ticker := time.NewTicker(interval)
								defer ticker.Stop()
								for {
									select {
									case <-healthDone:
										return
									case <-ticker.C:
										if sendHealth(false) != nil {
											return
										}
									}
								}
							}()
						})
						result = stubContent(map[string]any{"subscribed": true})
					case frame.Params["name"] == "session":
						result = stubContent(map[string]any{})
					case nativeReplies != nil:
						args, _ := frame.Params["arguments"].(map[string]any)
						target, _ := args["target"].(map[string]any)
						if frame.Params["name"] == "read" && args["operation"] == "source" && target["symbol"] == "fixture/"+nativeCorpus.Symbol {
							result = stubContent(map[string]any{"id": "fixture/" + nativeCorpus.Symbol, "source": "func Example() int { return 1 }"})
						} else {
							result, _ = nativeReplies(frame)
						}
					default:
						result = stubContent(map[string]any{"id": "sample/sample.go::Example", "source": "func Example() {}"})
					}
				}
				if encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": result}) != nil {
					return
				}
			}
		}()
	}
}

func fixtureStartupGrep(marker string) int {
	var input struct {
		Tool  string            `json:"tool_name"`
		CWD   string            `json:"cwd"`
		Input map[string]string `json:"tool_input"`
	}
	if json.NewDecoder(os.Stdin).Decode(&input) != nil {
		return 7
	}
	if input.Tool != "Grep" {
		return 0
	}
	if input.Input["path"] != filepath.Join(input.CWD, "sample.go") || input.Input["pattern"] != "Example" {
		return 7
	}
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	switch {
	case err == nil:
		_ = f.Close()
		fmt.Println(`{"hookSpecificOutput":{"hookEventName":"PreToolUse","additionalContext":"repository is loading"}}`)
	case os.IsExist(err):
		// A slow readiness-side answer: the hook announces that it is in
		// flight, then holds its decision for the configured time.
		if hold := os.Getenv("LOAD_FIXTURE_GREP_HOLD"); hold != "" {
			delay, err := time.ParseDuration(hold)
			if err != nil || os.WriteFile(marker+".held", nil, 0o600) != nil {
				return 7
			}
			time.Sleep(delay)
		}
		fmt.Println(`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"file indexed"}}`)
	default:
		return 7
	}
	return 0
}

func TestPrivateDaemonLifecycleSelfTest(t *testing.T) {
	t.Setenv("LOAD_DAEMON_FIXTURE", "serve")
	corpus := gitFixture(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	options := runOptions{Binary: binary, Profile: "agent", Host: "native", Agents: 1, Editors: 1, Duration: time.Second, Deadline: 2 * time.Second, WarmTimeout: 10 * time.Second, StopTimeout: 5 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	phase, _, artifacts, crashes, version, err := runPhase(ctx, options, "cold", []Corpus{corpus}, "", t.TempDir())
	if err != nil {
		t.Fatalf("lifecycle self-test: %v %+v", err, phase.Errors)
	}
	if version != "fixture-v1" || phase.Gate["sample.analysis_publication"] == nil || phase.Gate["sample.source_preflight"] == nil || len(phase.Status) != 2 || len(phase.Stats) != 2 {
		t.Fatalf("missing public gates/receipts: %s %+v", version, phase)
	}
	for _, metric := range []string{"cold_queryable_observed_upper_bound_seconds", "cold_enrichment_observed_upper_bound_seconds", "stop_seconds", "force_killed"} {
		if phase.Metrics[metric].Value == nil {
			t.Fatalf("missing %s", metric)
		}
	}
	if *phase.Metrics["force_killed"].Value != 0 || crashes["panic_lines"] != 0 {
		t.Fatalf("unclean fixture stop: %v %v", phase.Metrics, crashes)
	}
	if _, err := os.Stat(filepath.Join(artifacts["private_root"], "repos")); !os.IsNotExist(err) {
		t.Fatalf("completed private clones retained: %v", err)
	}
	if _, err := os.Stat(artifacts["daemon-1.stderr.log"]); err != nil {
		t.Fatalf("stderr evidence missing: %v", err)
	}
	original, err := os.ReadFile(filepath.Join(corpus.Source, corpus.File))
	if err != nil || !strings.Contains(string(original), "func Example()") {
		t.Fatalf("source changed: %s %v", original, err)
	}
}

func TestFailedPrivateDaemonStillCollectsCrashEvidence(t *testing.T) {
	t.Setenv("LOAD_DAEMON_FIXTURE", "crash")
	corpus := gitFixture(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	options := runOptions{Binary: binary, Profile: "agent", Host: "native", Agents: 1, Duration: time.Second, Deadline: time.Second, WarmTimeout: 5 * time.Second, StopTimeout: 3 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	phase, _, artifacts, crashes, _, err := runPhase(ctx, options, "cold", []Corpus{corpus}, "", t.TempDir())
	if err == nil || len(phase.Errors) == 0 || crashes["panic_lines"] != 1 {
		t.Fatalf("crash was not retained: %v %v %+v", err, crashes, phase.Errors)
	}
	if _, err := os.Stat(artifacts["daemon-1.stderr.log"]); err != nil {
		t.Fatal(err)
	}
}

// Exercise runPhase's final validation after a real native save and socket
// probes. The paired driver only skips the Poisson delay in this diagnostic.
func TestNativeEditProbePhaseRequiresWriteAndProbeEvidence(t *testing.T) {
	for _, mode := range []string{"complete", "empty", "missing_write", "missing_probes"} {
		t.Run(mode, func(t *testing.T) {
			c := editProbeEditorSaveCorpus(t, 1)
			pin := gitFixture(t)
			c.Source, c.Label = pin.Source, "fixture"
			if err := os.WriteFile(filepath.Join(c.Source, c.File), []byte(c.EditInitialContent), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"add", c.File}, {"commit", "--quiet", "-m", "native fixture"}, {"rev-parse", "HEAD"}} {
				cmd := exec.Command("git", append([]string{"-C", c.Source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
				data, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v %s", args, err, data)
				}
				if args[0] == "rev-parse" {
					c.Commit = strings.TrimSpace(string(data))
				}
			}
			corpusJSON, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOAD_DAEMON_FIXTURE", "native")
			t.Setenv("LOAD_NATIVE_CORPUS", string(corpusJSON))
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			o := runOptions{Binary: binary, Profile: "agent", Host: "native", Editors: 1, EditCount: 1, Seed: 42, Duration: time.Second, Deadline: 2 * time.Second, WarmTimeout: 10 * time.Second, StopTimeout: 5 * time.Second}
			o.pairedDriver = func(ctx context.Context, p *privateRun, clients, sweepClients []*socketClient, phase *Phase) error {
				r := phase.editProbeRuntime
				if mode == "empty" {
					r.finalized = true
					return nil
				}
				r.origin = time.Now()
				step := r.plan.Steps[0]
				r.activate(ctx, step)
				awaitEditProbeFirstProbe(t, r.states[0])
				r.doEdit(ctx, step)
				if err := r.finish(); err != nil {
					return err
				}
				if mode == "missing_write" {
					phase.EditProbe.Records[0].NativeWrite.EndNS = nil
				}
				if mode == "missing_probes" {
					phase.EditProbe.Records[0].FirstCorrect["source"] = unavailable("ms", "not observed")
				}
				return nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			phase, _, artifacts, _, _, err := runPhase(ctx, o, editProbeScenario, []Corpus{c}, "", t.TempDir())
			if data, _ := os.ReadFile(artifacts["daemon-1.stderr.log"]); len(data) != 0 {
				t.Logf("native fixture stderr: %s", data)
			}
			if len(phase.Tools) != 0 {
				t.Fatalf("native save invented MCP workload calls: %+v", phase.Tools)
			}
			if mode == "complete" {
				if err != nil {
					t.Fatalf("native save failed final phase validation: %v", err)
				}
			} else if err == nil || !strings.Contains(strings.Join(phase.Errors, "; "), "no workload calls observed before phase end") {
				t.Fatalf("%s native evidence accepted: %v", mode, err)
			}
		})
	}
}
