package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/hooks"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/testenv"
)

// TestWorktreeFaultMatrixHookHelper runs hooks.Run in a fresh child process so
// each fault-matrix cell reads its own fixture config and daemon socket
// without sharing package-level sync.Once state.
func TestWorktreeFaultMatrixHookHelper(t *testing.T) {
	if os.Getenv("GORTEX_FAULT_MATRIX_HOOK_HELPER") != "1" {
		return
	}
	// TestMain sandboxes the child's config dir; point it back at the fixture.
	t.Setenv("XDG_CONFIG_HOME", os.Getenv("GORTEX_FAULT_MATRIX_CONFIG_HOME"))
	t.Setenv("GORTEX_DAEMON_SOCKET", os.Getenv("GORTEX_FAULT_MATRIX_SOCKET"))
	hooks.Run(0, hooks.ModeDeny)
}

type faultMatrixFixture struct {
	home       string
	configHome string
	socket     string
	primary    string
	worktree   string
	nested     string
	store      *store_sqlite.Store
	mi         *indexer.MultiIndexer
	lifecycle  *indexer.CheckoutLifecycle
	controller *realController
	dispatcher *mcpDispatcher
	daemonSrv  *daemon.Server
	gc         *config.GlobalConfig
}

type faultBusyController struct {
	daemon.Controller
	blockCh chan struct{}
}

func (b *faultBusyController) FileCoverage(ctx context.Context, p daemon.FileCoverageParams) (daemon.FileCoverageResult, error) {
	select {
	case <-b.blockCh:
		return daemon.FileCoverageResult{}, context.DeadlineExceeded
	case <-ctx.Done():
		return daemon.FileCoverageResult{}, ctx.Err()
	}
}

func newFaultMatrixFixture(t *testing.T, state string) *faultMatrixFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available in PATH")
	}

	home := t.TempDir()
	configHome := filepath.Join(home, "config")
	require.NoError(t, os.MkdirAll(filepath.Join(configHome, "gortex"), 0o700))

	primary, worktree := guidanceGitFamily(t)
	if canon, err := filepath.EvalSymlinks(primary); err == nil {
		primary = canon
	}
	if canon, err := filepath.EvalSymlinks(worktree); err == nil {
		worktree = canon
	}
	// A linked worktree inside the primary checkout, as tools that keep
	// worktrees under the repository create them.
	nested := filepath.Join(primary, ".worktrees", "nested")
	guidanceGit(t, primary, "worktree", "add", "-q", "-b", "nested", nested)
	cfgPath := filepath.Join(configHome, "gortex", "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: primary, Name: "primary"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)

	store, err := store_sqlite.Open(filepath.Join(home, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())

	// Seed the store as a prior run would have left it: primary indexed into
	// base corpus (generation 0) with fixture.go symbols persisted on disk.
	seedMI := indexer.NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = seedMI.TrackRepoCtx(t.Context(), config.RepoEntry{Path: primary, Name: "primary"})
	require.NoError(t, err)
	require.NoError(t, seedMI.Close(context.Background()))

	// Now build the post-restart MultiIndexer over the persisted store.
	mi := indexer.NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { _ = mi.Close(context.Background()) })

	lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		MultiIndexer:  mi,
		ConfigManager: cm,
		Graph:         store,
		Logger:        zap.NewNop(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = lifecycle.Close() })

	catalog := store.Catalog()
	require.NoError(t, catalog.UpsertRepositoryFamily(t.Context(), store_sqlite.RepositoryFamily{
		FamilyID: "fam-matrix", CommonDirIdentity: filepath.Join(primary, ".git"), State: reconcile.FamilyStateReady,
	}))
	require.NoError(t, catalog.UpsertCheckout(t.Context(), store_sqlite.Checkout{
		CheckoutID: "co-primary", Incarnation: "p-v1", FamilyID: "fam-matrix",
		RootPath: primary, GitDir: filepath.Join(primary, ".git"), AdminName: "primary",
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeDedicated, EffectiveMode: store_sqlite.CheckoutModeDedicated,
	}))
	require.NoError(t, catalog.UpsertCheckout(t.Context(), store_sqlite.Checkout{
		CheckoutID: "co-worktree", Incarnation: "w-v1", FamilyID: "fam-matrix",
		RootPath: worktree, GitDir: filepath.Join(primary, ".git", "worktrees", "linked"), AdminName: "linked",
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
	}))
	require.NoError(t, catalog.UpsertCheckout(t.Context(), store_sqlite.Checkout{
		CheckoutID: "co-nested", Incarnation: "n-v1", FamilyID: "fam-matrix",
		RootPath: nested, GitDir: filepath.Join(primary, ".git", "worktrees", "nested"), AdminName: "nested",
		State: store_sqlite.CheckoutStateReady, DesiredMode: store_sqlite.CheckoutModeAutomatic, EffectiveMode: store_sqlite.CheckoutModeAutomatic,
	}))
	require.NoError(t, catalog.UpsertDedicatedGraph(t.Context(), store_sqlite.DedicatedGraph{
		GraphID: indexer.GraphIDFor("primary"), OwnerCheckoutID: "co-primary",
		RepoPrefix: "primary", FamilyID: "fam-matrix", IsPrimaryBase: true, State: reconcile.GraphStateReady,
	}))

	materializer := &graphview.Materializer{Store: store, Catalog: catalog}
	srv := gortexmcp.NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil, gortexmcp.MultiRepoOptions{
		MultiIndexer: mi, ConfigManager: cm, CheckoutLifecycle: lifecycle,
	})
	srv.SetMaterializer(materializer)
	disp := newMCPDispatcher(srv, mi, zap.NewNop())

	ctrl := &realController{
		graph:            store,
		multiIndexer:     mi,
		configManager:    cm,
		lifecycle:        lifecycle,
		viewMaterializer: materializer,
		logger:           zap.NewNop(),
	}

	switch state {
	case "ready":
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: primary, Name: "primary"})
		require.NoError(t, err)
	case "loading":
		mi.ExpectRepos(gc.ReposSnapshot())
		mi.StartRepoLoad(primary)
	case "failed":
		mi.ExpectRepos(gc.ReposSnapshot())
		mi.StartRepoLoad(primary)
		mi.FinishRepoLoad(primary, errors.New("reconciling primary: warmup WAL reclaim did not reach its mark in time"))
	case "missing":
		require.NoError(t, os.RemoveAll(primary))
		mi.ExpectRepos(gc.ReposSnapshot())
	case "stale":
		_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: primary, Name: "primary"})
		require.NoError(t, err)
		// Change fixture.go on disk after indexing so the graph is stale.
		changed := []byte("package fixture\nfunc Value() int { return 2 }\nfunc Extra() int { return 3 }\n")
		for _, dir := range []string{primary, worktree, nested} {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture.go"), changed, 0o600))
		}
	case "daemon_busy", "daemon_down":
		// Handled by socket setup below.
	default:
		t.Fatalf("unknown state %q", state)
	}

	sockDir := testenv.ShortTempDir(t)
	socket := filepath.Join(sockDir, "d.sock")

	f := &faultMatrixFixture{
		home: home, configHome: configHome, socket: socket, primary: primary, worktree: worktree, nested: nested,
		store: store, mi: mi, lifecycle: lifecycle, controller: ctrl, dispatcher: disp, gc: gc,
	}

	if state == "daemon_down" {
		return f
	}

	dsrv := daemon.New(socket, "test", zap.NewNop())
	dsrv.MCPDispatcher = disp
	if state == "daemon_busy" {
		blockCh := make(chan struct{})
		t.Cleanup(func() { close(blockCh) })
		dsrv.Controller = &faultBusyController{Controller: ctrl, blockCh: blockCh}
	} else {
		dsrv.Controller = ctrl
	}
	require.NoError(t, dsrv.Listen())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = dsrv.Serve()
	}()
	t.Cleanup(func() {
		_ = dsrv.Shutdown()
		<-done
	})
	f.daemonSrv = dsrv
	return f
}

func (f *faultMatrixFixture) runReadHook(t *testing.T, cwd, filePath string) (allowed bool, rawOutput string) {
	t.Helper()
	return f.runHook(t, cwd, "Read", map[string]any{"file_path": filePath})
}

func (f *faultMatrixFixture) runHook(t *testing.T, cwd, tool string, input map[string]any) (allowed bool, rawOutput string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse",
		"session_id":      "fault-matrix",
		"tool_name":       tool,
		"tool_input":      input,
		"cwd":             cwd,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorktreeFaultMatrixHookHelper$")
	cmd.Dir = cwd
	if _, statErr := os.Stat(cwd); statErr != nil {
		cmd.Dir = f.home
	}
	cmd.Env = append(os.Environ(),
		"GORTEX_FAULT_MATRIX_HOOK_HELPER=1",
		"GORTEX_FAULT_MATRIX_CONFIG_HOME="+f.configHome,
		"GORTEX_FAULT_MATRIX_SOCKET="+f.socket,
		// TestMain gives each child a fresh cache. Share session evidence within this fixture.
		"GORTEX_HOOK_SESSION_DIR="+filepath.Join(f.home, "sessions"),
	)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	require.NoError(t, err, "hook helper failed: stdout=%s stderr=%s", stdout.String(), stderr.String())

	// The hook's JSON can run straight into go test's own "PASS" line.
	out := stdout.Bytes()
	start := bytes.IndexByte(out, '{')
	if start < 0 {
		return true, ""
	}
	var raw json.RawMessage
	require.NoError(t, json.NewDecoder(bytes.NewReader(out[start:])).Decode(&raw), "decode hook output: %s", out)
	var resp struct {
		Decision string `json:"decision"`
		Specific *struct {
			Decision string `json:"permissionDecision"`
		} `json:"hookSpecificOutput"`
	}
	require.NoError(t, json.Unmarshal(raw, &resp), "unmarshal hook output: %s", raw)
	if resp.Decision == "block" {
		return false, string(raw)
	}
	if resp.Specific != nil && resp.Specific.Decision == "deny" {
		return false, string(raw)
	}
	return true, string(raw)
}

func (f *faultMatrixFixture) graphReadFile(t *testing.T, cwd, filePath string) (ok bool, reply map[string]any) {
	t.Helper()
	sess := &daemon.Session{ID: "matrix-" + filepath.Base(cwd), CWD: cwd}
	frame, err := buildToolCallFrame(2, "read", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": filePath},
	})
	require.NoError(t, err)
	reply = dispatchJSON(t, f.dispatcher, sess, string(frame))
	if _, hasErr := reply["error"]; hasErr {
		return false, reply
	}
	res, _ := reply["result"].(map[string]any)
	if res == nil {
		return false, reply
	}
	if isErr, _ := res["isError"].(bool); isErr {
		return false, reply
	}
	return strings.Contains(toolResultText(t, reply), "package fixture"), reply
}

// cwdFor maps a layout name to the fixture checkout a cell runs in.
func (f *faultMatrixFixture) cwdFor(layout string) string {
	switch layout {
	case "worktree":
		return f.worktree
	case "nested":
		return f.nested
	default:
		return f.primary
	}
}

// TestWorktreeFaultMatrixNeverBothRefuse runs a graph read and the Read hook
// for one file in every repository state, from the primary checkout, a linked
// worktree beside it and a linked worktree inside it. Each cell states the
// exact outcome of both doors, so a cell can only pass when the graph serves
// the file or the hook allows the native read, and a hook that stops steering
// a servable file to the graph fails too.
func TestWorktreeFaultMatrixNeverBothRefuse(t *testing.T) {
	const (
		content = "content" // the graph read returns the file
		refuse  = "refuse"  // the graph read returns an error
		skip    = ""        // no graph read: the daemon cannot answer
		allow   = "allow"
		deny    = "deny"
	)
	unavailable := "could not be loaded"
	for _, tc := range []struct {
		state, layout string
		graph, hook   string
		// hookSays is text the hook's allowance must carry.
		hookSays string
	}{
		{"ready", "primary", content, deny, ""},
		{"ready", "worktree", content, allow, ""},
		{"ready", "nested", content, allow, ""},
		{"stale", "primary", content, deny, ""},
		{"stale", "worktree", content, allow, ""},
		{"loading", "primary", refuse, allow, "loading"},
		{"loading", "worktree", refuse, allow, ""},
		{"loading", "nested", refuse, allow, "loading"},
		{"failed", "primary", refuse, allow, unavailable},
		{"failed", "worktree", refuse, allow, ""},
		{"failed", "nested", refuse, allow, unavailable},
		{"missing", "worktree", refuse, allow, ""},
		{"daemon_busy", "primary", skip, allow, ""},
		{"daemon_busy", "worktree", skip, allow, ""},
		{"daemon_down", "primary", skip, allow, ""},
		{"daemon_down", "worktree", skip, allow, ""},
	} {
		t.Run(tc.state+"/"+tc.layout, func(t *testing.T) {
			f := newFaultMatrixFixture(t, tc.state)
			cwd := f.cwdFor(tc.layout)
			target := filepath.Join(cwd, "fixture.go")

			if tc.graph != skip {
				served, reply := f.graphReadFile(t, cwd, target)
				if tc.graph == content {
					require.True(t, served, "graph read must serve %s: %v", target, reply)
				} else {
					require.False(t, served, "graph read must refuse %s: %v", target, reply)
				}
			}
			if tc.hook == deny {
				// The matrix has no registered MCP session. Under the #2405
				// stand-down policy, deny cells must first show the hook a Gortex tool call.
				f.runHook(t, cwd, "mcp__gortex__search_symbols", map[string]any{"query": "Value"})
			}
			allowed, out := f.runReadHook(t, cwd, target)
			if tc.hook == allow {
				require.True(t, allowed, "hook must allow a native Read: %s", out)
			} else {
				require.False(t, allowed, "hook must steer a servable file to the graph: %s", out)
			}
			if tc.hookSays != "" {
				require.Contains(t, out, tc.hookSays)
			}
		})
	}
}

func TestWorktreeFaultMatrixStandsDownWithoutMCPSession(t *testing.T) {
	f := newFaultMatrixFixture(t, "ready")
	allowed, out := f.runReadHook(t, f.primary, filepath.Join(f.primary, "fixture.go"))
	require.True(t, allowed, "hook must allow a native Read without a Gortex MCP session: %s", out)
}

// TestWorktreeFaultMatrixFailedLoadAllowsEveryNativeDoor checks what the
// failed-load orientation promises: while a repository is unavailable, native
// Grep, Glob and Bash reads are allowed as well as Read.
func TestWorktreeFaultMatrixFailedLoadAllowsEveryNativeDoor(t *testing.T) {
	for _, layout := range []string{"primary", "nested"} {
		t.Run(layout, func(t *testing.T) {
			f := newFaultMatrixFixture(t, "failed")
			cwd := f.cwdFor(layout)
			for tool, input := range map[string]map[string]any{
				"Grep": {"pattern": "Value", "path": cwd},
				"Glob": {"pattern": "**/*.go", "path": cwd},
				"Bash": {"command": "cat fixture.go"},
			} {
				allowed, out := f.runHook(t, cwd, tool, input)
				require.True(t, allowed, "%s must be allowed while the load failed: %s", tool, out)
			}
		})
	}
}

// TestWorktreeFaultMatrixFailedAndMissingAreNotRetryable checks that a failed
// or missing load is reported as such, with its reason, on every surface: a
// graph call (non-retryable repo_unavailable, never "discovery pending"),
// explain_view, and the session's initialize instructions.
func TestWorktreeFaultMatrixFailedAndMissingAreNotRetryable(t *testing.T) {
	for _, tc := range []struct {
		state, layout, wantReason string
	}{
		{"failed", "primary", "warmup WAL reclaim did not reach its mark in time"},
		{"failed", "worktree", "warmup WAL reclaim did not reach its mark in time"},
		{"failed", "nested", "warmup WAL reclaim did not reach its mark in time"},
		{"missing", "worktree", "does not exist"},
	} {
		t.Run(tc.state+"/"+tc.layout, func(t *testing.T) {
			f := newFaultMatrixFixture(t, tc.state)
			cwd := f.cwdFor(tc.layout)
			sess := &daemon.Session{ID: "honest-" + tc.state + "-" + tc.layout, CWD: cwd}

			frame, err := buildToolCallFrame(10, "read", map[string]any{
				"operation": "file",
				"target":    map[string]any{"file": filepath.Join(cwd, "fixture.go")},
			})
			require.NoError(t, err)
			reply := dispatchJSON(t, f.dispatcher, sess, string(frame))
			errObj, hasErr := reply["error"].(map[string]any)
			require.True(t, hasErr, "expected an MCP error, got %v", reply)
			msg, _ := errObj["message"].(string)
			require.NotContains(t, strings.ToLower(msg), "discovery is pending")
			data := errorData(t, reply)
			require.Equal(t, false, data["retryable"], "data=%v", data)
			require.Equal(t, "repo_unavailable", data["error_code"], "data=%v", data)
			require.Equal(t, tc.state, data["state"], "data=%v", data)
			require.Contains(t, strings.ToLower(msg+" "+stringField(data, "reason")), strings.ToLower(tc.wantReason))

			evSess := &daemon.Session{ID: "honest-ev-" + tc.state + "-" + tc.layout, CWD: cwd, Role: daemon.RoleOperator, ToolSpec: "full"}
			evFrame, err := buildToolCallFrame(11, "explain_view", map[string]any{"path": cwd})
			require.NoError(t, err)
			evReply := dispatchJSON(t, f.dispatcher, evSess, string(evFrame))
			require.NotContains(t, evReply, "error", "explain_view refused: %v", evReply)
			evText := toolResultText(t, evReply)
			require.Contains(t, evText, tc.state)
			require.Contains(t, strings.ToLower(evText), strings.ToLower(tc.wantReason))

			instructions := initializeInstructions(t, f, sess)
			require.True(t, strings.HasPrefix(instructions, "Gortex is connected but could not load"), "instructions=%q", instructions)
			require.NotContains(t, instructions, "checkout discovery is pending")
			require.Contains(t, strings.ToLower(instructions), strings.ToLower(tc.wantReason))
		})
	}
}

// TestWorktreeFaultMatrixOrientationTellsStatesApart checks that a session's
// initialize instructions tell ready, building and failed apart.
func TestWorktreeFaultMatrixOrientationTellsStatesApart(t *testing.T) {
	classify := func(instructions string) string {
		switch {
		case strings.HasPrefix(instructions, "Gortex is connected but could not load"):
			return "failed"
		case strings.HasPrefix(instructions, "Gortex is LOADING"),
			strings.HasPrefix(instructions, "Gortex is BUILDING"),
			strings.HasPrefix(instructions, "Gortex is connected; checkout discovery is pending"):
			return "building"
		case strings.HasPrefix(instructions, "Gortex is connected but INACTIVE"):
			return "untracked"
		case strings.HasPrefix(instructions, "Gortex"):
			return "unclassified"
		case strings.TrimSpace(instructions) != "":
			return "ready"
		default:
			return "empty"
		}
	}
	for _, tc := range []struct {
		state, layout, want string
	}{
		{"ready", "primary", "ready"},
		{"ready", "worktree", "building"}, // registered, no route yet
		{"loading", "primary", "building"},
		{"loading", "worktree", "building"},
		{"failed", "primary", "failed"},
		{"failed", "worktree", "failed"},
		{"failed", "nested", "failed"},
		{"missing", "worktree", "failed"},
	} {
		t.Run(tc.state+"/"+tc.layout, func(t *testing.T) {
			f := newFaultMatrixFixture(t, tc.state)
			sess := &daemon.Session{ID: "orient-" + tc.state + "-" + tc.layout, CWD: f.cwdFor(tc.layout)}
			instructions := initializeInstructions(t, f, sess)
			require.Equal(t, tc.want, classify(instructions), "instructions=%q", instructions)
		})
	}
}

func initializeInstructions(t *testing.T, f *faultMatrixFixture, sess *daemon.Session) string {
	t.Helper()
	reply := dispatchJSON(t, f.dispatcher, sess, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	result, _ := reply["result"].(map[string]any)
	instructions, _ := result["instructions"].(string)
	return instructions
}

func stringField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// TestWorktreeFaultMatrixBuildingWorktreeAnswersAsInstructed checks what the
// building-checkout instructions promise for a registered worktree with no
// route yet: reads still answer, and edits are refused with the retryable
// view_building.
func TestWorktreeFaultMatrixBuildingWorktreeAnswersAsInstructed(t *testing.T) {
	f := newFaultMatrixFixture(t, "ready")
	sess := &daemon.Session{ID: "building-worktree", CWD: f.worktree}
	require.True(t, strings.HasPrefix(initializeInstructions(t, f, sess), "Gortex is BUILDING"))

	target := filepath.Join(f.worktree, "fixture.go")
	served, reply := f.graphReadFile(t, f.worktree, target)
	require.True(t, served, "reply=%v", reply)

	frame, err := buildToolCallFrame(20, "edit", map[string]any{
		"operation": "file",
		"target":    map[string]any{"file": target},
		"old":       "return 1",
		"new":       "return 7",
	})
	require.NoError(t, err)
	editReply := dispatchJSON(t, f.dispatcher, sess, string(frame))
	require.Contains(t, toolResultText(t, editReply), "view_building", "reply=%v", editReply)
	content, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Contains(t, string(content), "return 1", "a refused edit must not touch the file")
}
