package main

import (
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
)

// listenConfiguredDaemon publishes lexical configured roots before opening
// either listener. It performs no filesystem validation of those roots; warmup
// does that later so a hung mount cannot delay serving other configured repos.
func listenConfiguredDaemon(srv *daemon.Server, state *daemonState) error {
	declareConfiguredDaemonRepos(state)
	return srv.Listen()
}

func declareConfiguredDaemonRepos(state *daemonState) {
	if state != nil && state.multiIndexer != nil && state.configManager != nil {
		if gc := state.configManager.Global(); gc != nil {
			state.multiIndexer.DeclareRepos(gc.ReposSnapshot())
		}
	}
}

// announceConfiguredRepos fills the declarations' filesystem identity before
// checkout seeding. Serving has already started, so filesystem work stays here
// rather than in the lexical declaration that precedes Listen.
func announceConfiguredRepos(state *daemonState) {
	if state == nil || state.multiIndexer == nil || state.configManager == nil {
		return
	}
	if gc := state.configManager.Global(); gc != nil {
		state.multiIndexer.ExpectRepos(gc.ReposSnapshot())
	}
}

// installRepoLoadTracking wires what has to happen when a configured
// repository becomes ready.
func installRepoLoadTracking(state *daemonState, disp *mcpDispatcher) {
	if state == nil || state.multiIndexer == nil {
		return
	}
	state.multiIndexer.OnRepoRegistered(func(rec indexer.RepoLoad) {
		if state.mcpServer != nil {
			// A session that resolved its scope while the repository was not
			// registered — through the router arm, or a resources/read — holds
			// a scope that sees nothing. Drop every cached scope so the next
			// call binds to the repository, with no reconnect.
			state.mcpServer.InvalidateSessionScopes()
			state.mcpServer.PublishRepoReadiness(rec)
		}
		disp.notifyRepoReady(rec)
		if state.lifecycle != nil {
			state.lifecycle.PrimaryRegistered(rec.Prefix)
		}
	})
}

// publicRepoState is the wire spelling of a load state: warmup's queued and
// running both read as loading to a client.
func publicRepoState(state indexer.RepoLoadState) string {
	switch {
	case state.Loading():
		return daemon.RepoStateLoading
	case state.Ready():
		return daemon.RepoStateReady
	case state == indexer.RepoLoadMissing:
		return daemon.RepoStateMissing
	case state == indexer.RepoLoadFailed:
		return daemon.RepoStateFailed
	}
	return ""
}

// publicRepoStage is the wire stage reported beside a ready repository's
// state: registered, searchable or resolved (see Server.RepoStage). ready is
// the daemon-wide resolved flag. Empty for any state but ready, so a loading,
// failed or missing repository carries no stage.
func publicRepoStage(rec indexer.RepoLoad, ready bool, srv *gortexmcp.Server) string {
	return srv.RepoStage(rec, ready)
}

// repoStage is publicRepoStage against this daemon's ready flag and server.
// Lock-free: the probe calls it under its no-mutex, no-store contract.
func (c *realController) repoStage(rec indexer.RepoLoad) string {
	return publicRepoStage(rec, c.ready.Load(), c.maintenance)
}

// applyReadinessStage fills a status reply's searchable_seconds and the stage
// of every registered row. A registered row with no load record (a repository
// tracked outside warmup's declarations) is still registered.
func (c *realController) applyReadinessStage(resp *daemon.StatusResponse) {
	if resp == nil {
		return
	}
	resp.SearchableSeconds = c.maintenance.SearchableSeconds()
	for i := range resp.TrackedRepos {
		row := &resp.TrackedRepos[i]
		if row.Loading || row.Unloaded || row.Missing {
			continue
		}
		rec, ok := c.multiIndexer.RepoLoadFor(row.Path)
		if !ok {
			rec = indexer.RepoLoad{State: indexer.RepoLoadReady}
		}
		row.Stage = c.repoStage(rec)
	}
}

// pendingRepoLoadForPath reads one snapshot: ownership and unresolved identity
// must never be separated by a concurrent warmup publication. Ready records
// still require ordinary coverage authority, not permission from this table.
func (c *realController) pendingRepoLoadForPath(abs string) (indexer.RepoLoad, bool) {
	if c == nil || c.multiIndexer == nil {
		return indexer.RepoLoad{}, false
	}
	return c.multiIndexer.RepoLoadAdmissionForPath(abs)
}
