package indexer

import (
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// The phases of a ref view's build.
const (
	// RefViewBuildWarmup waits for the daemon to finish warming up.
	RefViewBuildWarmup = "warmup"
	// RefViewBuildQueued may run and waits for the builds before it.
	RefViewBuildQueued = "queued"
	// RefViewBuildRunning has the build lane.
	RefViewBuildRunning = "running"
)

// RefViewBuildProgress says where a build stands.
type RefViewBuildProgress struct {
	Phase string
	// Place is the build's place in line while it is queued, counting the build
	// that has the lane; 1 is next. The line is by arrival, and a checkout with
	// newer demand may still go first.
	Place int
	// Since is when the build got the lane, or, while it waits, when it began to.
	Since time.Time
}

// String is the progress as an answer states it.
func (p RefViewBuildProgress) String() string {
	since := p.Since.UTC().Format(time.RFC3339)
	switch p.Phase {
	case RefViewBuildWarmup:
		return "waiting for warmup since " + since
	case RefViewBuildQueued:
		return fmt.Sprintf("number %d in the build queue, waiting since %s", p.Place, since)
	default:
		return p.Phase + " since " + since
	}
}

// refViewRun is a build this manager started and has not finished.
type refViewRun struct {
	key     store_sqlite.RefViewBuildKey
	attempt *buildAttempt
	family  string
	claimed time.Time
}

// noteRun makes a build's progress visible to selections until the returned func
// is called.
func (m *RefViewManager) noteRun(token string, run refViewRun) func() {
	m.runsMu.Lock()
	defer m.runsMu.Unlock()
	if m.runs == nil {
		m.runs = map[string]refViewRun{}
	}
	m.runs[token] = run
	return func() {
		m.runsMu.Lock()
		defer m.runsMu.Unlock()
		delete(m.runs, token)
	}
}

// buildKey is the slot that a build's claim takes.
func buildKey(build store_sqlite.RefViewBuild) store_sqlite.RefViewBuildKey {
	return store_sqlite.RefViewBuildKey{
		RefViewID: build.RefViewID, DesiredTree: build.DesiredTree,
		BaseGenerationID: build.BaseGenerationID, BuildFingerprint: build.BuildFingerprint,
	}
}

// abandonedBefore is the last sign of life below which the claim on key counts as
// abandoned. A build of this manager is never abandoned, however long it waits
// without a stamp, and for its key the answer is 0, which turns the check off.
func (m *RefViewManager) abandonedBefore(key store_sqlite.RefViewBuildKey) int64 {
	m.runsMu.Lock()
	defer m.runsMu.Unlock()
	for _, run := range m.runs {
		if run.key == key {
			return 0
		}
	}
	return time.Now().Unix() - int64(m.buildLiveness/time.Second)
}

// progress says where the build behind a token stands, nil when it has just ended
// or not quite begun.
func (m *RefViewManager) progress(token string) *RefViewBuildProgress {
	m.runsMu.Lock()
	run, found := m.runs[token]
	m.runsMu.Unlock()
	if !found {
		phase, place, since := m.catalog.RefPayloadProgress(token)
		if phase == "" {
			return nil
		}
		return &RefViewBuildProgress{Phase: phase, Place: place, Since: since}
	}
	progress := m.gate.progressOf(run)
	return &progress
}

// progressOf reads a build's place from the gate. A build that has not reached the
// gate yet is described as if it had just joined the end of the line.
func (g *ViewBuildGate) progressOf(run refViewRun) RefViewBuildProgress {
	if g == nil || run.attempt == nil {
		return RefViewBuildProgress{Phase: RefViewBuildRunning, Since: run.claimed}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if run.attempt.granted != 0 {
		return RefViewBuildProgress{Phase: RefViewBuildRunning, Since: time.UnixMilli(run.attempt.granted)}
	}
	if !g.familyReadyLocked(run.family) {
		return RefViewBuildProgress{Phase: RefViewBuildWarmup, Since: run.claimed}
	}
	place := 1
	if g.active {
		place++
	}
	for _, waiter := range g.interactive {
		if waiter.attempt == run.attempt {
			break
		}
		// A build that still waits for warmup is not in front of this one.
		if g.familyReadyLocked(waiter.family) {
			place++
		}
	}
	return RefViewBuildProgress{Phase: RefViewBuildQueued, Place: place, Since: run.claimed}
}

// buildFields name one build in the log. build_token is the id an answer gives.
func buildFields(build store_sqlite.RefViewBuild) []zap.Field {
	return []zap.Field{
		zap.String("ref_view", build.RefViewID), zap.String("ref", build.DesiredRef),
		zap.String("commit", build.DesiredCommit), zap.String("build_token", build.BuildToken),
	}
}

// logBuildStarted and logBuildEnded are one line each per build, so the log says
// what became of an id a caller was given.
func (m *RefViewManager) logBuildStarted(build store_sqlite.RefViewBuild, claimed time.Time) {
	m.logger.Info("ref view manager: build started",
		append(buildFields(build), zap.Duration("waited", time.Since(claimed)))...)
}

func (m *RefViewManager) logBuildEnded(build store_sqlite.RefViewBuild, started time.Time, result RefViewResult, err error) {
	outcome := "ready"
	switch {
	case err != nil:
		outcome = "failed"
	case result.State != store_sqlite.RefViewReady:
		// The ref or its base moved, or another worker holds the claim.
		outcome = "superseded"
	}
	m.logger.Info("ref view manager: build ended", append(buildFields(build),
		zap.String("outcome", outcome), zap.Duration("duration", time.Since(started)),
		zap.Int64("generation", result.GenerationID), zap.Error(err))...)
}
