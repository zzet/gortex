package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
)

// The reload outcomes below used to stay out of the controller's reply: the
// failures were only logged, and a deferred purge was counted as removed, so
// the reply read as a clean reload. These tests read the reply itself, which
// is all the CLI gets to see.

// TestControllerReloadReportsCatalogReadFailures covers a reload that cannot
// read a removed repository's checkout, or that checkout's tracking intents.
// Every affected root must be named in the reply's errors.
func TestControllerReloadReportsCatalogReadFailures(t *testing.T) {
	for _, table := range []string{"dedicated_graphs", "tracking_intents"} {
		t.Run(table, func(t *testing.T) {
			c, mi, _, dir := buildCatalogController(t)
			var prefixes []string
			for _, name := range []string{"reload-one", "reload-two"} {
				prefixes = append(prefixes, trackForReload(t, c, initReloadRepo(t, dir, name), name))
			}
			c.configManager.Global().ReplaceRepos(nil)
			require.NoError(t, c.configManager.Global().Save())
			renameCatalogTable(t, dir, table)

			reply := reloadCounts(t, c)
			assert.Zero(t, reply.Removed)
			assert.Zero(t, reply.Pending)
			require.Len(t, reply.Errors, 2, "a failed catalog read must reach the reply, not just the daemon log")
			reported := strings.Join(reply.Errors, "\n")
			for _, prefix := range prefixes {
				assert.Contains(t, reported, " of "+prefix+": ")
			}
			for _, message := range reply.Errors {
				assert.Contains(t, message, "no such table")
			}
			assert.Len(t, mi.AllMetadata(), 2, "a failed read must not authorize removal")
		})
	}
}

// TestControllerReloadReportsFailedRetirement covers a removal whose
// retirement fails: the only checkout of its family cannot record its pending
// transition, so the repository stays and the reply says why.
func TestControllerReloadReportsFailedRetirement(t *testing.T) {
	c, mi, _, dir := buildCatalogController(t)
	repo := initReloadRepo(t, dir, "reload-retire")
	prefix := trackForReload(t, c, repo, "reload-retire")
	require.NoError(t, c.configManager.Global().RemoveRepo(repo))
	require.NoError(t, c.configManager.Global().Save())
	renameCatalogTable(t, dir, "intent_transitions")

	reply := reloadCounts(t, c)
	assert.Zero(t, reply.Removed)
	assert.Zero(t, reply.Pending)
	require.Len(t, reply.Errors, 1, "a failed retirement must reach the reply, not just the daemon log")
	assert.Contains(t, reply.Errors[0], "retire "+prefix+": ")
	assert.Contains(t, reply.Errors[0], "no such table")
	assert.NotNil(t, mi.GetMetadata(prefix))
}

// TestControllerReloadReportsDeferredPurgeAsPending covers a worktree whose
// retirement is accepted but whose purge waits for a reader. The root is
// still being retired, so the reply counts it as pending, not removed.
func TestControllerReloadReportsDeferredPurgeAsPending(t *testing.T) {
	c, mi, _, dir := buildCatalogController(t)
	main := initReloadRepo(t, dir, "reload-main")
	trackForReload(t, c, main, "reload-main")
	worktree := filepath.Join(dir, "reload-wt")
	wtGit(t, main, "worktree", "add", "-q", "-b", "reload-wt", worktree)
	prefix := trackForReload(t, c, worktree, "reload-wt")

	pin := c.lifecycle.ViewLeases().AcquireBaseCorpus(prefix)
	defer pin.Release() // An early failure must not leave Close waiting on the reader.
	require.True(t, pin.OwnerPinned())
	require.NoError(t, c.configManager.Global().RemoveRepo(worktree))
	require.NoError(t, c.configManager.Global().Save())

	reply := reloadCounts(t, c)
	assert.Equal(t, 1, reply.Pending, "a purge still waiting for a reader was reported as finished")
	assert.Zero(t, reply.Removed)
	assert.Empty(t, reply.Errors)
	require.True(t, c.lifecycle.RepositoryAdmissionClosed(prefix),
		"the removal must be the cleanup's, not a pending intent transition")
	require.NotNil(t, mi.GetMetadata(prefix), "the purge did not wait for the pinned reader")

	pin.Release()
	require.Eventually(t, func() bool {
		return mi.GetMetadata(prefix) == nil && !c.lifecycle.RepositoryAdmissionClosed(prefix)
	}, 30*time.Second, 10*time.Millisecond, "the pending removal was never purged")
}

// initReloadRepo creates a one-commit repository under dir.
func initReloadRepo(t *testing.T, dir, name string) string {
	t.Helper()
	repo := filepath.Join(dir, name)
	wtGit(t, dir, "init", "-q", "-b", "main", "--", name)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "lib.go"),
		[]byte("package lib\n\nfunc L() {}\n"), 0o644))
	wtGit(t, repo, "add", ".")
	wtGit(t, repo, "commit", "-q", "-m", "init")
	return repo
}

// trackForReload tracks path through the controller and returns the prefix it
// was registered under.
func trackForReload(t *testing.T, c *realController, path, name string) string {
	t.Helper()
	raw, err := c.Track(context.Background(), daemon.TrackParams{Path: path, Name: name})
	require.NoError(t, err)
	var tracked struct {
		Prefix string `json:"prefix"`
	}
	require.NoError(t, json.Unmarshal(raw, &tracked))
	require.NotEmpty(t, tracked.Prefix)
	return tracked.Prefix
}

// renameCatalogTable keeps the real catalog and fails every read of one table.
func renameCatalogTable(t *testing.T, dir, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "store.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.Exec("ALTER TABLE " + table + " RENAME TO unreadable_" + table)
	require.NoError(t, err)
}
