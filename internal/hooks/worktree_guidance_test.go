package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/daemon"
)

func TestExternalAgentHintKeepsUnregisteredConfiguredFamilyPending(t *testing.T) {
	primary, linked := filepath.Join(t.TempDir(), "primary"), filepath.Join(t.TempDir(), "linked")
	if err := os.Mkdir(primary, 0o700); err != nil {
		t.Fatal(err)
	}
	sessionGuidanceGit(t, primary, "init", "-q", "-b", "main")
	sessionGuidanceGit(t, primary, "-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "fixture")
	sessionGuidanceGit(t, primary, "worktree", "add", "-q", "-b", "feature", linked)
	oldStatus, oldRoots := sessionStartStatusFn, hookConfiguredRepoRoots
	t.Cleanup(func() { sessionStartStatusFn, hookConfiguredRepoRoots = oldStatus, oldRoots })
	sessionStartStatusFn = func() (*daemon.StatusResponse, error) { return &daemon.StatusResponse{Ready: true}, nil }
	hookConfiguredRepoRoots = func() []string { return []string{primary} }
	got := buildStaleIndexHint(linked)
	if !strings.Contains(got, "checkout discovery is pending") || !strings.Contains(got, "view_building") || strings.Contains(got, "gortex track "+linked) {
		t.Fatalf("configured family was told to retrack: %s", got)
	}
	if strings.Contains(strings.ReplaceAll(got, "no reconnect is needed", ""), "reconnect") {
		t.Fatalf("external hook gave a reconnect instruction: %s", got)
	}
	outside := t.TempDir()
	if got := buildStaleIndexHint(outside); !strings.Contains(got, "gortex track "+outside) {
		t.Fatalf("unrelated directory lost explicit track guidance: %s", got)
	}
}

func TestDirectUnloadedFamilyPrimaryHooksKeepDiscoveryGuidance(t *testing.T) {
	primary := filepath.Join(t.TempDir(), "primary")
	if err := os.Mkdir(primary, 0o700); err != nil {
		t.Fatal(err)
	}
	sessionGuidanceGit(t, primary, "init", "-q", "-b", "main")
	oldStatus, oldRoots := sessionStartStatusFn, hookConfiguredRepoRoots
	t.Cleanup(func() { sessionStartStatusFn, hookConfiguredRepoRoots = oldStatus, oldRoots })
	hookConfiguredRepoRoots = func() []string { return []string{primary} }
	status := &daemon.StatusResponse{Ready: true, TrackedRepos: []daemon.TrackedRepoStatus{{Path: primary, Name: "primary", Unloaded: true}}}
	sessionStartStatusFn = func() (*daemon.StatusResponse, error) { return status, nil }
	for name, text := range map[string]string{
		"session-start":      renderCwdCoverage(primary, status),
		"lean-session-start": renderLeanReadiness(primary, status),
		"external-agent":     buildStaleIndexHint(primary),
	} {
		if !strings.Contains(text, "view_building") || !strings.Contains(text, "discovery is pending") || strings.Contains(text, "gortex track "+primary) || strings.Contains(strings.ReplaceAll(text, "no reconnect is needed", ""), "reconnect") {
			t.Errorf("%s mislabeled direct configured/unloaded family: %s", name, text)
		}
	}
}

func TestSessionStartProbePreservesLoadingAndTerminalRegistrationState(t *testing.T) {
	for _, state := range []string{daemon.RepoStateLoading, daemon.RepoStateFailed, daemon.RepoStateMissing, daemon.RepoStatePrefixCollision, daemon.RepoStateReady, ""} {
		status := sessionStartStatusFromProbe(daemon.ProbeResponse{TrackedRepos: []daemon.ProbeRepo{{Path: "/fixture", State: state}}})
		row := status.TrackedRepos[0]
		if row.Loading != (state == daemon.RepoStateLoading) || row.Unloaded != (state == daemon.RepoStateLoading || state == daemon.RepoStateFailed || state == daemon.RepoStateMissing || state == daemon.RepoStatePrefixCollision) || row.Missing != (state == daemon.RepoStateMissing) {
			t.Errorf("probe state %q lost terminal/loading distinction: %+v", state, row)
		}
		covered, _ := classifyCwd("/fixture", status.TrackedRepos)
		if (covered == nil) != (row.Unloaded && !row.Loading) {
			t.Errorf("probe state %q changed healthy/active-loading coverage or admitted terminal unloaded row", state)
		}
	}
}

// A repository whose load failed or whose path is missing must be reported as
// unavailable, with its reason, on every orientation surface, never as a load
// still in progress or as discovery pending.
func TestUnavailableRepoHooksReportTheFailure(t *testing.T) {
	for _, state := range []string{daemon.RepoStateFailed, daemon.RepoStateMissing} {
		t.Run(state, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "src")
			status := sessionStartStatusFromProbe(daemon.ProbeResponse{TrackedRepos: []daemon.ProbeRepo{{
				Path: root, Prefix: "src", State: state, StateReason: "injected load failure",
			}}})
			oldStatus := sessionStartStatusFn
			t.Cleanup(func() { sessionStartStatusFn = oldStatus })
			sessionStartStatusFn = func() (*daemon.StatusResponse, error) { return status, nil }
			cwd := filepath.Join(root, "pkg")
			for name, text := range map[string]string{
				"session-start":      renderCwdCoverage(cwd, status),
				"lean-session-start": renderLeanReadiness(cwd, status),
				"external-agent":     buildStaleIndexHint(cwd),
			} {
				for _, want := range []string{"could not load repo", "repo_unavailable", state, "injected load failure"} {
					if !strings.Contains(text, want) {
						t.Errorf("%s: missing %q in: %s", name, want, text)
					}
				}
				for _, unwanted := range []string{"still loading", "discovery is pending", "enforcement active"} {
					if strings.Contains(text, unwanted) {
						t.Errorf("%s: unexpected %q in: %s", name, unwanted, text)
					}
				}
			}
		})
	}
}

func TestPrefixCollisionHooksPreserveOwnerGuidance(t *testing.T) {
	root, owner := filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "src")
	status := sessionStartStatusFromProbe(daemon.ProbeResponse{TrackedRepos: []daemon.ProbeRepo{{
		Path: root, Prefix: "src", State: daemon.RepoStatePrefixCollision,
		ErrorCode: daemon.ErrPrefixCollision, OwnerPath: owner, OwnerState: "present",
	}}})
	oldStatus := sessionStartStatusFn
	t.Cleanup(func() { sessionStartStatusFn = oldStatus })
	sessionStartStatusFn = func() (*daemon.StatusResponse, error) { return status, nil }
	for name, text := range map[string]string{
		"session-start":      renderCwdCoverage(root, status),
		"lean-session-start": renderLeanReadiness(root, status),
		"external-agent":     buildStaleIndexHint(root),
	} {
		if !strings.Contains(text, "prefix_collision") || !strings.Contains(text, owner) ||
			strings.Contains(text, "untrack") || strings.Contains(text, "discovery is pending") || strings.Contains(text, "enforcement active") {
			t.Errorf("%s lost collision owner/remedy: %s", name, text)
		}
	}
	allow := repoUnavailableNativeAllowance("src", daemon.RepoStatePrefixCollision, false)
	if !strings.Contains(allow, "prefix_collision") || strings.Contains(allow, "daemon recovers it") {
		t.Errorf("prefix_collision native-read allowance should not promise automatic daemon recovery: %s", allow)
	}
}

// SessionStart and PreToolUse guidance must distinguish an active background
// retry from a failure whose retries have stopped, so agents are never told to
// wait for a retry that will not run.
func TestUnavailableRepoHooksReflectRetryStopped(t *testing.T) {
	for _, retryStopped := range []bool{false, true} {
		name := "retrying"
		if retryStopped {
			name = "stopped"
		}
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "src")
			status := sessionStartStatusFromProbe(daemon.ProbeResponse{TrackedRepos: []daemon.ProbeRepo{{
				Path:         root,
				Prefix:       "src",
				State:        daemon.RepoStateFailed,
				StateReason:  "permission denied",
				RetryStopped: retryStopped,
			}}})
			if status.TrackedRepos[0].RetryStopped != retryStopped {
				t.Fatalf("TrackedRepoStatus.RetryStopped = %v, want %v", status.TrackedRepos[0].RetryStopped, retryStopped)
			}
			oldStatus := sessionStartStatusFn
			t.Cleanup(func() { sessionStartStatusFn = oldStatus })
			sessionStartStatusFn = func() (*daemon.StatusResponse, error) { return status, nil }

			cwd := filepath.Join(root, "pkg")
			for surface, text := range map[string]string{
				"session-start":      renderCwdCoverage(cwd, status),
				"lean-session-start": renderLeanReadiness(cwd, status),
				"external-agent":     buildStaleIndexHint(cwd),
			} {
				if retryStopped {
					if !strings.Contains(text, "background retries have stopped") {
						t.Errorf("%s: missing stopped wording in: %s", surface, text)
					}
					if strings.Contains(text, "until the daemon's background retry loads it") {
						t.Errorf("%s: promised retry after retries stopped: %s", surface, text)
					}
				} else {
					if !strings.Contains(text, "until the daemon's background retry loads it") {
						t.Errorf("%s: missing retry wording in: %s", surface, text)
					}
					if strings.Contains(text, "background retries have stopped") {
						t.Errorf("%s: unexpected stopped wording while retrying: %s", surface, text)
					}
				}
			}

			// PreToolUse Read allowance through FileCoverage -> fileIndexStatusFromCoverage -> enrichReadWithProbe.
			filePath := filepath.Join(root, "main.go")
			res := enrichReadWithProbe(map[string]any{"file_path": filePath}, root, func(string, string) fileIndexStatus {
				return fileIndexStatusFromCoverage(daemon.FileCoverageResult{
					Answered:     true,
					Tracked:      true,
					RepoState:    daemon.RepoStateFailed,
					Repo:         "src",
					RetryStopped: retryStopped,
				})
			})
			if res.deny {
				t.Fatalf("PreToolUse denied native Read for unavailable repo: %+v", res)
			}
			if retryStopped {
				if !strings.Contains(res.context, "background retries have stopped") {
					t.Errorf("PreToolUse missing stopped wording: %s", res.context)
				}
				if strings.Contains(res.context, "until the daemon recovers it") {
					t.Errorf("PreToolUse promised recovery after retries stopped: %s", res.context)
				}
			} else {
				if !strings.Contains(res.context, "until the daemon recovers it") {
					t.Errorf("PreToolUse missing recovery wording while retrying: %s", res.context)
				}
				if strings.Contains(res.context, "background retries have stopped") {
					t.Errorf("PreToolUse unexpected stopped wording while retrying: %s", res.context)
				}
			}
		})
	}
}
