package indexer

import (
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Retrying a committed base update that WAL pressure refused.
//
// Nothing else asks for such an update again. The Git watcher reports a commit
// once and returns early while the SHA is unchanged, and a dependent checkout
// asks (RequestBase) only while NO base is published. Without a retry the base
// stays on the older commit until HEAD moves or the daemon restarts, and every
// layer built over it meanwhile carries the difference.
//
// The publisher's own worker holds the pause, so a retry is one more request
// on the single pending list: it cannot run beside another build, it needs no
// goroutine of its own, and either stop route ends it by cancelling p.ctx.

const (
	// baseUpdateRetryMin is the pause after the first refusal. The reclaim
	// needs the readers and writers that pinned the log to finish first.
	baseUpdateRetryMin = 30 * time.Second
	// baseUpdateRetryMax caps the doubling, so a base is never outdated for
	// much longer than the pressure lasts.
	baseUpdateRetryMax = 10 * time.Minute
)

// waitingBaseUpdate is one refused update and the time it may run again. It is
// not in the pending list, so queued and attempted do not count it.
type waitingBaseUpdate struct {
	req basePublishRequest
	due time.Time
}

// baseUpdateRetryPause is the pause before the next attempt of an update that
// has already been retried that many times.
func baseUpdateRetryPause(retries int) time.Duration {
	pause := baseUpdateRetryMin
	for ; retries > 0 && pause < baseUpdateRetryMax; retries-- {
		pause *= 2
	}
	return min(pause, baseUpdateRetryMax)
}

// retryableBaseUpdate reports whether a failed attempt may be repeated for the
// same commit.
//
// Only WAL pressure passes on its own; a full disk or a refused build waits
// for the next commit. Only an UPDATE is retried, whichever door asked for it
// (a commit, a daemon start or a consumer): a first publication is asked for
// again by the consumer that lacks it, and a bare-owner transfer has its own
// recovery.
func retryableBaseUpdate(req basePublishRequest, out InitialBasePublication) bool {
	return out.Err != nil && out.Advanced && req.recovery == nil &&
		errors.Is(out.Err, store_sqlite.ErrWarmupWALPressure)
}

// planRetry sets a refused update aside for a later attempt and notes that on
// its outcome. The worker calls it before record, so a caller that Wait
// releases already sees the retry.
func (p *InitialBasePublisher) planRetry(req basePublishRequest, out *InitialBasePublication) {
	out.Retries = req.retries
	if !retryableBaseUpdate(req, *out) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil {
		return
	}
	if p.observed[req.prefix] != req.observed {
		// HEAD moved while this attempt ran: the newer commit is queued, or
		// the base already describes it.
		return
	}
	if _, waiting := p.retries[req.prefix]; waiting {
		// A consumer's request ran while an update waited. The waiting one
		// names the commit the watcher observed; this one names whatever the
		// checkout row held.
		return
	}
	out.RetryIn = baseUpdateRetryPause(req.retries)
	req.retries++
	if p.retries == nil {
		p.retries = map[string]waitingBaseUpdate{}
	}
	p.retries[req.prefix] = waitingBaseUpdate{req: req, due: time.Now().Add(out.RetryIn)}
}

// queueDueRetriesLocked moves every retry whose pause is over to the pending
// list, and returns the time until the next one, or 0 when none is left
// waiting. The caller holds p.mu.
func (p *InitialBasePublisher) queueDueRetriesLocked() time.Duration {
	if p.closed || p.ctx.Err() != nil {
		return 0
	}
	var next time.Duration
	for prefix, retry := range p.retries {
		wait := time.Until(retry.due)
		if wait <= 0 {
			delete(p.retries, prefix)
			p.enqueueLocked(retry.req)
			continue
		}
		if next == 0 || wait < next {
			next = wait
		}
	}
	return next
}

// observeHeadLocked notes that one repository's HEAD moved, which ends every
// older update: a waiting retry is dropped here, and planRetry refuses one for
// an attempt that is still running. The caller holds p.mu.
func (p *InitialBasePublisher) observeHeadLocked(repoPrefix string) {
	if p.observed == nil {
		p.observed = map[string]uint64{}
	}
	p.observed[repoPrefix]++
	delete(p.retries, repoPrefix)
}

// headReturned ends the retry of a commit HEAD has left for the one the base
// already describes. That movement queues nothing, so nothing else would stop
// the retry from moving the base away from HEAD.
func (p *InitialBasePublisher) headReturned(repoPrefix string) {
	p.mu.Lock()
	p.observeHeadLocked(repoPrefix)
	p.mu.Unlock()
}

// park waits for work: a nudge, or the end of the shortest retry pause. It
// reports false once the publisher has stopped.
func (p *InitialBasePublisher) park(untilRetry time.Duration) bool {
	var due <-chan time.Time
	if untilRetry > 0 {
		timer := time.NewTimer(untilRetry)
		defer timer.Stop()
		due = timer.C
	}
	select {
	case <-p.ctx.Done():
		return false
	case <-p.wake:
	case <-due:
	}
	return true
}

// logFailure reports one failed attempt. An update that WAL pressure refuses
// several times is one warning, for the first refusal; its "committed base
// published" line says when it got through.
func (p *InitialBasePublisher) logFailure(outcome InitialBasePublication) {
	message := "daemon: committed base publication failed; the dedicated base stays where it was"
	if outcome.Advanced {
		message = "daemon: committed base update failed; the dedicated base stays where it was"
	}
	fields := []zap.Field{
		zap.String("repo", outcome.RepoPrefix), zap.String("graph", outcome.GraphID),
		zap.Int("retries", outcome.Retries), zap.Error(outcome.Err),
	}
	if outcome.RetryIn > 0 {
		fields = append(fields, zap.Duration("retry_in", outcome.RetryIn))
	}
	if outcome.Retries > 0 && errors.Is(outcome.Err, store_sqlite.ErrWarmupWALPressure) {
		p.logger.Debug(message, fields...)
		return
	}
	p.logger.Warn(message, fields...)
}
