package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// detachWait runs waitForDetachedDaemon against a real startup reporter of this
// process. asked gets one value each time the wait has seen the socket answer
// and has come back to ask again, so it has then decided on that answer.
func detachWait(t *testing.T, w detachedDaemonWait) (asked <-chan struct{}, result <-chan error) {
	t.Helper()
	polls, done := make(chan struct{}), make(chan error, 1)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	first := true
	w.running = func() bool {
		if !first {
			select {
			case polls <- struct{}{}:
			case <-stop:
			}
		}
		first = false
		return true
	}
	w.progress = func(string) {}
	go func() { done <- waitForDetachedDaemon(w) }()
	return polls, done
}

func detachResult(t *testing.T, asked <-chan struct{}, result <-chan error) error {
	t.Helper()
	timeout := time.After(20 * time.Second)
	for {
		select {
		case err := <-result:
			return err
		case <-asked:
		case <-timeout:
			t.Fatal("the wait did not end")
		}
	}
}

func detachReporter(t *testing.T) *daemonStartupReporter {
	t.Helper()
	t.Setenv("GORTEX_DAEMON_STATEFILE", filepath.Join(t.TempDir(), "daemon.state.json"))
	r := newDaemonStartupReporter(zap.NewNop())
	t.Cleanup(r.Stop)
	return r
}

func reporterPID(t *testing.T) int {
	t.Helper()
	st, ok := daemon.ReadRuntimeState()
	if !ok {
		t.Fatal("the reporter wrote no record")
	}
	return st.PID
}

// The store is refused only after the wait has seen the socket answer, which is
// the order that used to print "detached" for a daemon about to stop.
func TestDetachedStartNamesARefusalAfterTheSocketAnswers(t *testing.T) {
	r := detachReporter(t)
	exited := make(chan error, 1)
	asked, result := detachWait(t, detachedDaemonWait{pid: reporterPID(t), exited: exited})

	select {
	case <-asked:
	case err := <-result:
		t.Fatalf("the start ended while the store was still opening: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the wait never asked for the socket again")
	}
	r.Fail(&store_sqlite.InsufficientUpgradeSpaceError{Path: "/s/store.sqlite", From: 21, To: 43, Need: 7_340_032_000, Available: 1_048_576})
	exited <- errors.New("exit status 1")

	err := detachResult(t, asked, result)
	if err == nil {
		t.Fatal("a refused store was reported as a started daemon")
	}
	for _, want := range []string{"/s/store.sqlite", "7340032000 bytes", "exit status 1"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%q does not name %q", err, want)
		}
	}
}

func TestDetachedStartReturnsOnceTheStoreIsAdmitted(t *testing.T) {
	cases := map[string]func(*daemonStartupReporter){
		"store opened": (*daemonStartupReporter).StoreOpened,
		"store opened by the server stack": func(r *daemonStartupReporter) {
			r.ObserveMigration(store_sqlite.MigrationProgress{Phase: store_sqlite.MigrationStoreOpened})
		},
		"serving": func(r *daemonStartupReporter) { r.Serving("/s/store.sqlite") },
		"backup running": func(r *daemonStartupReporter) {
			r.ObserveMigration(store_sqlite.MigrationProgress{Version: 21, Phase: store_sqlite.MigrationBackupStarted, Detail: "/s/store.sqlite.v21.backup"})
		},
		"upgrade running": func(r *daemonStartupReporter) {
			r.ObserveMigration(store_sqlite.MigrationProgress{Version: 22, Name: "step", Phase: store_sqlite.MigrationStarted})
		},
	}
	for name, admit := range cases {
		t.Run(name, func(t *testing.T) {
			r := detachReporter(t)
			admit(r)
			asked, result := detachWait(t, detachedDaemonWait{pid: reporterPID(t), exited: make(chan error)})
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-asked:
				t.Fatal("the wait went on after the store was admitted")
			case <-time.After(20 * time.Second):
				t.Fatal("the wait did not end")
			}
		})
	}
}

func TestDetachedStartFallsBackToTheSocket(t *testing.T) {
	r := detachReporter(t)
	pid := reporterPID(t)
	r.StoreOpened()
	// Another process's record says nothing about this child.
	asked, result := detachWait(t, detachedDaemonWait{pid: pid + 1, exited: make(chan error)})
	if err := detachResult(t, asked, result); err != nil {
		t.Fatalf("a child without a record: %v", err)
	}
}

func TestDetachedStartFallsBackToTheSocketWithoutAStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.state.json")
	t.Setenv("GORTEX_DAEMON_STATEFILE", path)
	asked, result := detachWait(t, detachedDaemonWait{pid: os.Getpid(), exited: make(chan error)})
	if err := detachResult(t, asked, result); err != nil {
		t.Fatalf("a child that wrote no state file: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the state file: %v, want none", err)
	}
}

// A read can fail for a moment while the child replaces the file. That is no
// sign of a missing record, but a file that stays unreadable must not turn a
// running daemon into a failed start.
func TestDetachedStartReadsAnUnreadableStateFileAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.state.json")
	t.Setenv("GORTEX_DAEMON_STATEFILE", path)
	if err := os.Mkdir(path, 0o700); err != nil { // reading a directory fails everywhere
		t.Fatal(err)
	}
	asked, result := detachWait(t, detachedDaemonWait{pid: os.Getpid(), exited: make(chan error)})
	select {
	case <-asked:
	case err := <-result:
		t.Fatalf("one failed read ended the wait: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the wait never read the file again")
	}
	if err := detachResult(t, asked, result); err != nil {
		t.Fatalf("a state file that stays unreadable: %v", err)
	}
}

func TestAutostartTakesTheSocketAlone(t *testing.T) {
	detachReporter(t)
	asked, result := detachWait(t, detachedDaemonWait{pid: reporterPID(t), exited: make(chan error), socketOnly: true})
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-asked:
		t.Fatal("autostart waited for the store")
	case <-time.After(20 * time.Second):
		t.Fatal("the wait did not end")
	}
}
