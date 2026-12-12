package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A boot ends a fixed window after readiness whether or not the Grep issued
// at readiness has answered. Ending the boot must not kill that Grep: a hook
// still running when the scope observer closes is recorded as the decision it
// returns, or the readiness side of the evidence is lost (#2136).
func TestStartupScopeCloseKeepsReadyGrepInFlight(t *testing.T) {
	// Below startupCallTimeout, so only the observer can cut the hook short.
	const hold = 5 * time.Second
	t.Setenv("LOAD_DAEMON_FIXTURE", "startup-scope-evidence")
	t.Setenv("LOAD_FIXTURE_GREP_HOLD", hold.String())
	corpus := gitFixture(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := newPrivateRun(ctx, t.TempDir(), binary, []Corpus{corpus})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(p.SocketDir) })
	// The first Grep already ran, so the fixture reports the repository
	// ready and the next Grep is the readiness-side one.
	marker := filepath.Join(p.Root, "fixture-startup-grep")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// No serving marker is ever logged: only the readiness Grep runs.
	p.stderr, err = os.Create(filepath.Join(p.Root, "daemon-1.stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.stderr.Close() })
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	p.process = &exec.Cmd{Process: self}

	scope := startStartupScopeObserver(ctx, p, &startupProbe{binary: binary, env: p.Env}, time.Now())
	scope.observeReady()
	// Close only once the hook is provably in flight: it has decided to deny
	// and is holding the answer.
	for {
		_, err := os.Stat(marker + ".held")
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			scope.close()
			t.Fatal(err)
		}
		if err := waitContext(ctx, 10*time.Millisecond); err != nil {
			scope.close()
			t.Fatalf("readiness Grep never reached its answer: %v %+v", err, scope.evidence.ReadyGrep)
		}
	}
	scope.close()
	if ready := scope.evidence.ReadyGrep; ready == nil || !ready.OK || ready.Variant != "deny" {
		t.Fatalf("ending the boot cut the in-flight readiness Grep short: %+v", ready)
	}
}
