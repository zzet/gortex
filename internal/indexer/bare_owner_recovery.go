package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/pathkey"
	"go.uber.org/zap"
)

// Restores fences before reading configuration; an error means maintenance must not start.
func (l *CheckoutLifecycle) RecoverPublishedBareOwners(ctx context.Context) (map[string]bool, error) {
	pending := map[string]bool{}
	if l == nil || l.catalog == nil || l.cfgMgr == nil {
		return pending, nil
	}
	l.bareOwnerRecoveryMu.Lock()
	defer l.bareOwnerRecoveryMu.Unlock()
	defer l.scheduleBareOwnerRetry()
	markers, err := l.catalog.ListPendingBareOwnerTransitions(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range markers {
		pending[m.Graph.RepoPrefix] = true
		l.setBareOwnerTransition(m)
	}
	var failures []error
	attempted := map[string]bool{}
	// A cancellation can land between the catalog commit and opening the process-local fence.
	for _, local := range l.PendingBareOwnerTransitions() {
		prefix := local.Graph.RepoPrefix
		if pending[prefix] {
			continue
		}
		record, found, err := l.catalog.BareOwnerTransition(ctx, local.Graph.GraphID)
		if err != nil {
			return nil, err
		}
		owner := bareRuntimeOwner(local, local.Source)
		if found {
			if record.Phase != store_sqlite.BareOwnerComplete {
				return nil, errors.New("bare owner journal changed during recovery discovery")
			}
			owner = bareRuntimeOwner(record, record.Target)
		}
		// A completed transfer whose watcher handoff failed already reopened its owner.
		if !found || !l.bareOwnerOpened(owner) {
			if err := l.openBareOwner(ctx, owner); err != nil {
				pending[prefix] = true
				attempted[prefix] = true
				failures = append(failures, err)
				continue
			}
		}
		if found {
			if err := l.handOffBareOwner(ctx, record); err != nil {
				l.noteBareOwnerHandoffFailure(record, err)
				pending[prefix] = true
				attempted[prefix] = true
				failures = append(failures, fmt.Errorf("recover configured bare repository %s: %w", prefix, err))
				continue
			}
		}
		local.Phase = store_sqlite.BareOwnerComplete
		l.setBareOwnerTransition(local)
		if found {
			l.invalidateDependencyCohortsForPrefix(prefix, "published bare repository owner recovered")
		} else {
			l.attachWatcherContext(ctx, prefix)
		}
		l.PrimaryRegistered(prefix)
		l.notifyTrackedSetChanged()
		if found {
			// The same family reconcile a transfer that hands off on its first attempt runs.
			if err := l.reconcileFamilyNow(ctx, record.Graph.FamilyID, record.TargetRoot); err != nil {
				failures = append(failures, fmt.Errorf("reconcile recovered bare repository %s: %w", prefix, err))
			}
		}
	}
	run := func(m store_sqlite.BareOwnerTransition) {
		prefix := m.Graph.RepoPrefix
		attempted[prefix] = true
		err := l.resumeBareOwner(ctx, m)
		if err != nil && retryableBareOwnerFailure(ctx, err) {
			// A target edited during the rebuild usually settles; the retry starts from the recorded phase.
			if latest, found, readErr := l.catalog.BareOwnerTransition(ctx, m.Graph.GraphID); readErr == nil && found && latest.Phase != store_sqlite.BareOwnerComplete {
				err = l.resumeBareOwner(ctx, latest)
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("recover configured bare repository %s: %w", prefix, err))
			pending[prefix] = true
		} else {
			delete(pending, prefix)
		}
	}
	for _, m := range markers {
		run(m)
	}
	for i, entry := range l.cfgMgr.Global().ReposSnapshot() {
		prefix := config.ResolvePrefix(entry)
		if attempted[prefix] || !IsBareRepoRoot(entry.Path) {
			continue
		}
		m, ok, err := l.stageBareOwner(ctx, i, entry)
		if err != nil {
			failures = append(failures, fmt.Errorf("stage configured bare repository %s: %w", prefix, err))
			continue
		}
		if ok {
			run(m)
		}
	}
	// A refused stage leaves no record, so its entry registers as before; a stage that committed one stays protected.
	markers, err = l.catalog.ListPendingBareOwnerTransitions(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range markers {
		pending[m.Graph.RepoPrefix] = true
	}
	return pending, errors.Join(failures...)
}

var defaultBareOwnerRetryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 8 * time.Minute, 30 * time.Minute}

func retryableBareOwnerFailure(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !errors.Is(err, errBareOwnerMapping) && !errors.Is(err, graphview.ErrRepositoryAdmissionsStopped)
}

// scheduleBareOwnerRetry arms one backoff timer while a transfer is pending without needing the operator.
func (l *CheckoutLifecycle) scheduleBareOwnerRetry() {
	retry := false
	for _, m := range l.PendingBareOwnerTransitions() {
		retry = retry || !m.OperatorRequired
	}
	l.retryMu.Lock()
	defer l.retryMu.Unlock()
	if !retry {
		l.stopBareOwnerRetryLocked()
		l.bareOwnerRetryStep = 0
		return
	}
	if l.retryClosing || l.bareOwnerRetry != nil {
		return
	}
	delays := l.bareOwnerRetryDelays
	if len(delays) == 0 {
		delays = defaultBareOwnerRetryDelays
	}
	delay := delays[min(l.bareOwnerRetryStep, len(delays)-1)]
	l.bareOwnerRetryStep++
	l.bareOwnerRetryArm++
	arm := l.bareOwnerRetryArm
	l.bareOwnerRetry = time.AfterFunc(delay, func() { l.runBareOwnerRetry(arm) })
}

func (l *CheckoutLifecycle) stopBareOwnerRetryLocked() {
	if l.bareOwnerRetry != nil {
		l.bareOwnerRetry.Stop()
		l.bareOwnerRetry = nil
	}
}

func (l *CheckoutLifecycle) runBareOwnerRetry(arm uint64) {
	l.retryMu.Lock()
	if l.retryClosing || l.bareOwnerRetry == nil || l.bareOwnerRetryArm != arm {
		l.retryMu.Unlock()
		return
	}
	l.bareOwnerRetry = nil
	l.retryWG.Add(1)
	l.retryMu.Unlock()
	defer l.retryWG.Done()
	// The transition context ends at shutdown, which stops a rebuild in progress.
	if _, err := l.RecoverPublishedBareOwners(l.transitionCtx); err != nil {
		l.logger.Warn("checkout lifecycle: scheduled bare repository owner recovery failed", zap.Error(err))
	}
}

type bareOwnerMapping struct {
	entry     config.RepoEntry
	inventory *gitstate.FamilyInventory
	record    *gitstate.WorktreeRecord
	digest    string
}

var errBareOwnerMapping = errors.New("restore the recorded bare repository configuration and HEAD worktree")

// bareOwnerObservationError classifies a failed Git observation. An interrupted one says nothing
// about the mapping, so it stays retryable instead of waiting for the operator.
func bareOwnerObservationError(ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("bare repository observation interrupted: %w", err)
	}
	return fmt.Errorf("%w: %w", errBareOwnerMapping, err)
}

func (l *CheckoutLifecycle) bareOwnerMapping(ctx context.Context, bare, prefix string) (bareOwnerMapping, error) {
	var out bareOwnerMapping
	entries := l.cfgMgr.Global().ReposSnapshot()
	self := -1
	for i, e := range entries {
		if config.ResolvePrefix(e) != prefix && EffectiveRepoPrefix(l.cfgMgr, e) != prefix && !samePathOrDirectory(e.Path, bare) {
			continue
		}
		if self >= 0 || !samePathOrDirectory(e.Path, bare) || config.ResolvePrefix(e) != prefix {
			return out, fmt.Errorf("%w: conflicting configuration for %s", errBareOwnerMapping, prefix)
		}
		self = i
	}
	if self < 0 {
		return out, fmt.Errorf("%w: configuration for %s is absent", errBareOwnerMapping, prefix)
	}
	m, err := ResolveBareRootWorktree(ctx, bare)
	if err != nil {
		return out, bareOwnerObservationError(ctx, err)
	}
	// The selector ignores a failed HEAD read, so an interrupted one looks like a detached HEAD.
	if err := ctx.Err(); err != nil {
		return out, fmt.Errorf("bare repository observation interrupted: %w", err)
	}
	if m == nil || !m.MatchedHEAD || !strings.HasPrefix(m.HEADRef, "refs/heads/") || configuredElsewhere(entries, self, m.Worktree) {
		return out, fmt.Errorf("%w: require one unclaimed worktree on the bare HEAD branch", errBareOwnerMapping)
	}
	inv, err := gitstate.Inventory(ctx, m.Worktree)
	if err != nil {
		return out, bareOwnerObservationError(ctx, fmt.Errorf("cannot inventory %s: %w", m.Worktree, err))
	}
	// The selector takes the first match; a forced second checkout of the branch leaves the target ambiguous.
	matches := 0
	for _, record := range inv.Records {
		if !record.Bare && record.RootAccessible && !record.Prunable && record.HEADRef == m.HEADRef {
			matches++
		}
	}
	if matches != 1 {
		return out, fmt.Errorf("%w: several worktrees have the bare HEAD branch %s checked out", errBareOwnerMapping, m.HEADRef)
	}
	r := recordForRoot(inv, m.Worktree)
	if !samePathOrDirectory(inv.CommonDir, m.GitDir) || r == nil || r.IsMain || r.Bare || !r.RootAccessible || r.Prunable || r.AdminName == "" || r.HEADRef != m.HEADRef ||
		!samePathOrDirectory(inv.GitDir, filepath.Join(inv.CommonDir, "worktrees", r.AdminName)) {
		return out, fmt.Errorf("%w: worktree administrative identity does not match the bare repository", errBareOwnerMapping)
	}
	backlink, err := os.ReadFile(filepath.Join(inv.GitDir, "gitdir"))
	if err != nil {
		return out, fmt.Errorf("%w: read worktree backlink: %w", errBareOwnerMapping, err)
	}
	path := strings.TrimSuffix(strings.TrimSuffix(string(backlink), "\n"), "\r")
	if !filepath.IsAbs(path) {
		path = filepath.Join(inv.GitDir, path)
	}
	if !samePathOrDirectory(path, filepath.Join(m.Worktree, ".git")) {
		return out, fmt.Errorf("%w: worktree backlink changed", errBareOwnerMapping)
	}
	raw, err := json.Marshal(entries[self])
	if err != nil {
		return out, err
	}
	rootID := gitstate.SamplePathEvidence(m.Worktree).RootIdentity
	adminID := gitstate.SamplePathEvidence(inv.GitDir).RootIdentity
	if rootID == "" || adminID == "" {
		return out, fmt.Errorf("%w: worktree filesystem identity unavailable", errBareOwnerMapping)
	}
	out = bareOwnerMapping{entry: entries[self], inventory: inv, record: r, digest: fmt.Sprintf("%x", sha256.Sum256([]byte(string(raw)+"\x00"+rootID+"\x00"+adminID)))}
	out.entry.Path = pathkey.CanonicalExistingRoot(m.Worktree)
	out.entry.Name = prefix
	return out, nil
}

func (l *CheckoutLifecycle) stageBareOwner(ctx context.Context, i int, entry config.RepoEntry) (store_sqlite.BareOwnerTransition, bool, error) {
	var zero store_sqlite.BareOwnerTransition
	prefix := config.ResolvePrefix(entry)
	g, found, err := l.catalog.GetDedicatedGraph(ctx, GraphIDFor(prefix))
	if err != nil || !found {
		return zero, false, err
	}
	old, found, err := l.catalog.GetCheckout(ctx, g.OwnerCheckoutID)
	bare := pathkey.CanonicalExistingRoot(entry.Path)
	if err != nil || !found || !samePathOrDirectory(old.RootPath, bare) || old.AdminName != gitstate.MainAdminName {
		return zero, false, err
	}
	pub, found, err := l.catalog.DedicatedBasePublication(ctx, g.GraphID)
	if err != nil || !found {
		return zero, false, err
	}
	resolved, err := ResolveBareRootWorktree(ctx, bare)
	if err == nil && resolved != nil && configuredElsewhere(l.cfgMgr.Global().ReposSnapshot(), i, resolved.Worktree) {
		return zero, false, nil
	}
	m, err := l.bareOwnerMapping(ctx, bare, prefix)
	if err != nil {
		return zero, false, err
	}
	if g.FamilyID != FamilyIDFor(m.inventory.CommonDir) || !samePathOrDirectory(old.GitDir, m.inventory.CommonDir) || g.RepoPrefix != prefix {
		return zero, false, fmt.Errorf("%w: former owner belongs to a different Git family", errBareOwnerMapping)
	}
	if pub.AttemptState != "adopted" || pub.Claim.GenerationID != g.ActiveGenerationID || g.ActiveGenerationID == 0 {
		return zero, false, fmt.Errorf("published owner %s has no stable adopted generation", old.CheckoutID)
	}
	if meta := l.mi.GetMetadata(prefix); meta != nil && !samePathOrDirectory(meta.RootPath, bare) && !samePathOrDirectory(meta.RootPath, m.entry.Path) {
		return zero, false, graphview.ErrRepositoryOwnerConflict
	}
	target, err := l.checkoutByAdminName(ctx, g.FamilyID, m.record.AdminName)
	if err != nil {
		return zero, false, err
	}
	if target == nil {
		c, err := l.allocateCheckout(ctx, g.FamilyID, m.entry.Path, m.record, m.inventory, l.clock())
		if err != nil {
			return zero, false, err
		}
		target = &c
	}
	if !samePathOrDirectory(target.RootPath, m.entry.Path) || !samePathOrDirectory(target.GitDir, m.inventory.GitDir) || target.State != store_sqlite.CheckoutStateReady || target.DesiredMode != store_sqlite.CheckoutModeDedicated || target.EffectiveMode != store_sqlite.CheckoutModeDedicated || target.ActiveIntentTransitionID != "" {
		return zero, false, fmt.Errorf("%w: target checkout is not the expected steady dedicated identity", errBareOwnerMapping)
	}
	intents, err := l.catalog.ListTrackingIntents(ctx, target.CheckoutID)
	if err != nil {
		return zero, false, err
	}
	// Staging creates the target's configuration intent in the transfer record's transaction.
	for _, intent := range intents {
		if intent.Active && (intent.SourceKind != TrackSourceConfig || !samePathOrDirectory(intent.SourceLocator, m.entry.Path)) {
			return zero, false, fmt.Errorf("%w: target checkout has another tracking intent", errBareOwnerMapping)
		}
	}
	family, found, err := l.catalog.GetRepositoryFamily(ctx, g.FamilyID)
	if err != nil {
		return zero, false, err
	}
	if !found {
		return zero, false, errors.New("bare owner family disappeared")
	}
	ob := store_sqlite.BareOwnerObservation{Graph: g, PrimaryEpoch: family.PrimaryEpoch, Source: store_sqlite.DedicatedBaseOwner{CheckoutID: old.CheckoutID, Incarnation: old.Incarnation}, Target: store_sqlite.DedicatedBaseOwner{CheckoutID: target.CheckoutID, Incarnation: target.Incarnation}, BareRoot: bare, CommonDir: pathkey.CanonicalExistingRoot(m.inventory.CommonDir), TargetRoot: m.entry.Path, TargetGitDir: pathkey.CanonicalExistingRoot(m.inventory.GitDir), TargetAdminName: m.record.AdminName, HeadRef: m.record.HEADRef, ConfigRevision: m.digest, Publication: pub}
	l.repositoryAdmissionMu.Lock()
	defer l.repositoryAdmissionMu.Unlock()
	if l.repositoryAdmissionsClosed || l.repositoryClosing[g.GraphID] != nil {
		return zero, false, graphview.ErrRepositoryAdmissionClosed
	}
	witness := store_sqlite.BareOwnerTransition{BareOwnerObservation: ob, Phase: store_sqlite.BareOwnerDraining}
	if previous, ok := l.repositoryOwners[g.GraphID]; ok && previous != bareRuntimeOwner(witness, witness.Source) {
		return zero, false, graphview.ErrRepositoryOwnerConflict
	}
	if _, err := l.verifyBareOwner(ctx, witness); err != nil {
		return zero, false, err
	}
	transition, err := l.stageBareOwnerTransition(ctx, ob)
	return transition, err == nil, err
}

func (l *CheckoutLifecycle) verifyBareOwner(ctx context.Context, m store_sqlite.BareOwnerTransition) (bareOwnerMapping, error) {
	mapping, err := l.bareOwnerMapping(ctx, m.BareRoot, m.Graph.RepoPrefix)
	if err != nil {
		return mapping, err
	}
	if !samePathOrDirectory(mapping.entry.Path, m.TargetRoot) || !samePathOrDirectory(mapping.inventory.GitDir, m.TargetGitDir) || mapping.record.AdminName != m.TargetAdminName || mapping.record.HEADRef != m.HeadRef || mapping.digest != m.ConfigRevision ||
		FamilyIDFor(mapping.inventory.CommonDir) != m.Graph.FamilyID {
		return mapping, fmt.Errorf("%w: target checkout, branch, or configuration changed", errBareOwnerMapping)
	}
	target, found, err := l.catalog.GetCheckout(ctx, m.Target.CheckoutID)
	if err != nil {
		return mapping, err
	}
	if !found || target.Incarnation != m.Target.Incarnation || target.FamilyID != m.Graph.FamilyID || target.AdminName != m.TargetAdminName || !samePathOrDirectory(target.RootPath, m.TargetRoot) || !samePathOrDirectory(target.GitDir, m.TargetGitDir) {
		return mapping, fmt.Errorf("%w: target catalog identity changed", errBareOwnerMapping)
	}
	source, found, err := l.catalog.GetCheckout(ctx, m.Source.CheckoutID)
	if err != nil {
		return mapping, err
	}
	if !found || source.Incarnation != m.Source.Incarnation || source.AdminName != gitstate.MainAdminName || source.FamilyID != m.Graph.FamilyID || !samePathOrDirectory(source.RootPath, m.BareRoot) || !samePathOrDirectory(source.GitDir, m.CommonDir) {
		return mapping, fmt.Errorf("%w: historical bare checkout identity changed", errBareOwnerMapping)
	}
	g, found, err := l.catalog.GetDedicatedGraph(ctx, m.Graph.GraphID)
	if err != nil {
		return mapping, err
	}
	owner := m.Source.CheckoutID
	if m.Phase == store_sqlite.BareOwnerRebuilding {
		owner = m.Target.CheckoutID
	}
	if !found || g.OwnerCheckoutID != owner || g.FamilyID != m.Graph.FamilyID || g.RepoPrefix != m.Graph.RepoPrefix || g.IsPrimaryBase != m.Graph.IsPrimaryBase || g.State != store_sqlite.DedicatedGraphReady {
		return mapping, fmt.Errorf("%w: graph ownership or primary role changed", errBareOwnerMapping)
	}
	return mapping, nil
}

// Read twice because an exclude or ignored workspace config change does not move Git's dirty fingerprint.
func (l *CheckoutLifecycle) bareOwnerSelection(entry config.RepoEntry) (string, error) {
	cfg, _ := l.cfgMgr.PrepareWorkspaceConfig(entry.Name, entry.Path, func(string) *config.RepoEntry { return &entry })
	_, hash, err := snapshotDedicatedBaseConfig(cfg.Index, entry.Name, cfg.Workspace, cfg.Project)
	return hash, err
}

func bareRuntimeOwner(m store_sqlite.BareOwnerTransition, checkout store_sqlite.DedicatedBaseOwner) graphview.RepositoryOwner {
	return graphview.RepositoryOwner{GraphID: m.Graph.GraphID, RepoPrefix: m.Graph.RepoPrefix, CheckoutID: checkout.CheckoutID, Incarnation: checkout.Incarnation}
}

func (l *CheckoutLifecycle) resumeBareOwner(ctx context.Context, m store_sqlite.BareOwnerTransition) (resultErr error) {
	source, target := bareRuntimeOwner(m, m.Source), bareRuntimeOwner(m, m.Target)
	// The marker protects a prefix even when configuration disappeared across a restart.
	defer func() {
		if resultErr == nil || m.Phase == store_sqlite.BareOwnerComplete {
			return
		}
		if m.Phase == store_sqlite.BareOwnerDraining && ctx.Err() != nil {
			// Only an unchanged, loaded former owner can resume serving its pre-transfer corpus.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			meta := l.mi.GetMetadata(m.Graph.RepoPrefix)
			if _, err := l.verifyBareOwner(cleanup, m); err == nil && meta != nil && samePathOrDirectory(meta.RootPath, m.BareRoot) {
				if drainErr := l.drainBareOwner(cleanup, source, target); drainErr == nil {
					if err := l.catalog.CancelBareOwnerDrain(cleanup, m); err == nil {
						if err := l.openBareOwner(cleanup, source); err != nil {
							resultErr = errors.Join(resultErr, err)
							return
						}
						m.Phase = store_sqlite.BareOwnerComplete
						l.setBareOwnerTransition(m)
						l.attachWatcherContext(cleanup, m.Graph.RepoPrefix)
						return
					}
				}
			}
		}
		reason := resultErr.Error()
		operator := errors.Is(resultErr, errBareOwnerMapping)
		if m.Reason == reason && m.OperatorRequired == operator {
			return
		}
		if err := l.catalog.SetBareOwnerTransitionReason(context.WithoutCancel(ctx), m, reason, operator); err != nil {
			resultErr = errors.Join(resultErr, err)
			return
		}
		m.Reason, m.OperatorRequired = reason, operator
		l.setBareOwnerTransition(m)
	}()
	if err := l.drainBareOwner(ctx, source, target); err != nil {
		return err
	}
	mapping, err := l.verifyBareOwner(ctx, m)
	if err != nil {
		return err
	}
	if m.Reason != "" || m.OperatorRequired {
		if err := l.catalog.SetBareOwnerTransitionReason(ctx, m, "", false); err != nil {
			return err
		}
		m.Reason = ""
		m.OperatorRequired = false
		l.setBareOwnerTransition(m)
	}
	if m.Phase == store_sqlite.BareOwnerDraining {
		next, err := l.catalog.TransferBareOwner(ctx, m, initialDedicatedBaseAuthorityToken(m.Graph.GraphID, m.Target), l.clock().Unix())
		if err != nil {
			return err
		}
		m = next
		l.setBareOwnerTransition(m)
	}
	recovery, err := l.replaceBareOwner(ctx, source, target)
	if err != nil {
		return err
	}
	before, err := gitstate.SampleDirty(recovery, m.TargetRoot)
	if err != nil {
		return err
	}
	if before.HeadRef != m.HeadRef || before.HeadTree == "" || before.Fingerprint == "" {
		return fmt.Errorf("%w: target has no verified committed HEAD", errBareOwnerMapping)
	}
	selection, err := l.bareOwnerSelection(mapping.entry)
	if err != nil {
		return err
	}
	if err := l.rebuildBareOwnerMutable(recovery, &m, mapping.entry); err != nil {
		return err
	}
	if l.bareOwnerRebuilt != nil {
		l.bareOwnerRebuilt()
	}
	recheck := func() error {
		if _, err := l.verifyBareOwner(recovery, m); err != nil {
			return err
		}
		after, err := gitstate.SampleDirty(recovery, m.TargetRoot)
		if err != nil {
			return err
		}
		policy, err := l.bareOwnerSelection(mapping.entry)
		if err != nil {
			return err
		}
		if policy != selection {
			return errors.New("index selection changed during the bare repository rebuild")
		}
		if after.HeadRef != before.HeadRef || after.HeadCommit != before.HeadCommit || after.HeadTree != before.HeadTree || after.Fingerprint != before.Fingerprint {
			return errors.New("target changed during the bare repository rebuild; retry with its latest files")
		}
		return nil
	}
	if err := recheck(); err != nil {
		return err
	}
	receipt := before.HeadCommit + "/" + before.Fingerprint + "/" + selection
	next, err := l.catalog.RecordBareOwnerMutableReceipt(recovery, m, receipt)
	if err != nil {
		return err
	}
	m = next
	// Stamp the exact sampled head for the coordinator and startup publisher.
	err = l.catalog.UpdateCheckoutObservation(recovery, store_sqlite.UpdateCheckoutObservationRequest{
		CheckoutID: m.Target.CheckoutID, Incarnation: m.Target.Incarnation, State: store_sqlite.CheckoutStateReady,
		RootPath: m.TargetRoot, GitDir: m.TargetGitDir, Locked: mapping.record.Locked, HeadRef: m.HeadRef,
		HeadCommit: before.HeadCommit, HeadTree: before.HeadTree, LastAccessible: l.clock().Unix(), LastSeen: l.clock().Unix(),
	})
	if err != nil {
		return err
	}
	if err := l.recordPathEvidence(recovery, m.Target.CheckoutID, m.TargetRoot, l.clock(), false); err != nil {
		return err
	}
	publisher := dedicatedBaseAdvanceTriggerFor(l.mi).owner()
	fence, _ := recovery.Value(bareOwnerRecoveryKey{}).(*bareOwnerFence)
	if publisher == nil || fence == nil {
		return errors.New("bare repository rebuild requires the shared dedicated base publisher")
	}
	out := publisher.publishBareOwner(recovery, basePublishRequest{prefix: m.Graph.RepoPrefix, root: m.TargetRoot, target: dedicatedBaseTarget{CommitOID: before.HeadCommit, TreeOID: before.HeadTree}, recovery: fence})
	if out.Err != nil {
		return out.Err
	}
	if out.GenerationID == 0 {
		return fmt.Errorf("bare repository publication is pending: %s", out.Skipped)
	}
	if err := recheck(); err != nil {
		return err
	}
	if err := l.catalog.CompleteBareOwnerTransition(recovery, m, out.GenerationID, before.HeadTree); err != nil {
		return err
	}
	m.Phase = store_sqlite.BareOwnerComplete
	m.NewGenerationID = out.GenerationID
	if err := l.openBareOwner(ctx, target); err != nil {
		return err
	}
	// Readers stay pending until the replacement watcher runs and the target still holds the rebuilt source.
	if err := l.handOffBareOwner(ctx, m); err != nil {
		l.noteBareOwnerHandoffFailure(m, err)
		return err
	}
	l.setBareOwnerTransition(m)
	l.PrimaryRegistered(m.Graph.RepoPrefix)
	l.invalidateDependencyCohortsForPrefix(m.Graph.RepoPrefix, "published bare repository owner recovered")
	l.notifyTrackedSetChanged()
	return l.reconcileFamilyNow(ctx, m.Graph.FamilyID, m.TargetRoot)
}

// handOffBareOwner starts the replacement watcher for a completed transfer and confirms that the
// target still holds the rebuilt source and HEAD. Both watcher backends, native and polling, take
// their baseline when they start, so neither sees a change made before that; the sample taken after
// the start does. On failure the watcher is stopped again and readers stay pending.
func (l *CheckoutLifecycle) handOffBareOwner(ctx context.Context, m store_sqlite.BareOwnerTransition) (err error) {
	prefix := m.Graph.RepoPrefix
	defer func() {
		if err != nil {
			_ = l.detachWatcherContext(context.WithoutCancel(ctx), prefix)
		}
	}()
	if watcher := l.watcher(); watcher != nil && l.cfgMgr != nil {
		cfg := l.cfgMgr.GetRepoConfig(prefix).Watch
		if contextWatcher, ok := watcher.(contextRepoWatcher); ok {
			err = contextWatcher.AddRepoContext(ctx, prefix, cfg)
		} else {
			err = watcher.AddRepo(prefix, cfg)
		}
		if err != nil {
			return fmt.Errorf("start the replacement watcher for %s: %w", prefix, err)
		}
	}
	sample, err := gitstate.SampleDirty(ctx, m.TargetRoot)
	if err != nil {
		return err
	}
	if sample.HeadRef != m.HeadRef {
		return fmt.Errorf("%w: target HEAD left %s during the watcher handoff", errBareOwnerMapping, m.HeadRef)
	}
	if sample.Fingerprint != "" && strings.HasPrefix(m.MutableReceipt, sample.HeadCommit+"/"+sample.Fingerprint+"/") {
		return nil
	}
	// The target moved before the watcher started, so the watcher missed it. Reconcile the tree once
	// with the watcher running, and require the target to hold still across the reconcile.
	res, err := l.mi.IncrementalReindexRepo(prefix, nil)
	if err != nil {
		return fmt.Errorf("reconcile %s after the watcher handoff: %w", prefix, err)
	}
	if res != nil && len(res.Errors) > 0 {
		return fmt.Errorf("reconcile %s after the watcher handoff reported %d indexing errors: %s", prefix, len(res.Errors), res.Errors[0].Error)
	}
	again, err := gitstate.SampleDirty(ctx, m.TargetRoot)
	if err != nil {
		return err
	}
	if again.HeadRef != sample.HeadRef || again.HeadCommit != sample.HeadCommit || again.Fingerprint != sample.Fingerprint {
		return errors.New("target changed during the watcher handoff; retry with its latest files")
	}
	return nil
}

// noteBareOwnerHandoffFailure keeps readers pending with the handoff's reason.
// The catalog already records the transfer as complete, so only the
// process-local fence carries it; a mapping change waits for the operator
// instead of the background retry.
func (l *CheckoutLifecycle) noteBareOwnerHandoffFailure(record store_sqlite.BareOwnerTransition, err error) {
	record.Phase = store_sqlite.BareOwnerRebuilding
	record.Reason = err.Error()
	record.OperatorRequired = errors.Is(err, errBareOwnerMapping)
	l.setBareOwnerTransition(record)
}

func (l *CheckoutLifecycle) rebuildBareOwnerMutable(ctx context.Context, m *store_sqlite.BareOwnerTransition, entry config.RepoEntry) error {
	prefix := m.Graph.RepoPrefix
	if !bareOwnerRecovery(ctx, prefix) {
		return graphview.ErrRepositoryAdmissionClosed
	}
	l.mi.noteBareRoot(absRepoRoot(m.BareRoot), bareRootOutcome{worktree: m.TargetRoot})
	// Repository removal would also purge immutable generations and configuration.
	l.mi.mu.Lock()
	meta := l.mi.repos[prefix]
	if meta != nil && !samePathOrDirectory(meta.RootPath, m.BareRoot) && !samePathOrDirectory(meta.RootPath, m.TargetRoot) {
		l.mi.mu.Unlock()
		return graphview.ErrRepositoryOwnerConflict
	}
	idx := l.mi.indexers[prefix]
	delete(l.mi.repos, prefix)
	delete(l.mi.indexers, prefix)
	l.mi.releaseBoundRecoveryRelationsLocked(prefix, nil)
	l.mi.mu.Unlock()
	if meta != nil {
		l.mi.forgetRepoLoad(meta.RootPath)
	}
	if idx != nil {
		idx.Close()
		idx.releaseTrigramSearcher()
	}
	_, committed, err := replaceSQLiteRepositoryPayload(ctx, l.store, prefix, func(ctx context.Context, _ string, witness store_sqlite.PayloadInputRevision, batches [][]graph.EdgeReindex) (bool, error) {
		return l.store.EvictBareOwnerMutableWithRestubs(ctx, *m, witness, batches)
	})
	if err != nil {
		return err
	}
	if !committed {
		return fmt.Errorf("surviving cross-repository inputs moved while replacing %s", prefix)
	}
	m.MutableReceipt = ""
	res, err := l.mi.TrackRepoCtx(ctx, entry)
	if err != nil {
		return err
	}
	if res == nil || res.RepoPrefix != prefix {
		return fmt.Errorf("mutable rebuild did not index %s", prefix)
	}
	if len(res.Errors) > 0 {
		return fmt.Errorf("mutable rebuild of %s reported %d indexing errors: %s", prefix, len(res.Errors), res.Errors[0].Error)
	}
	installed := l.mi.GetMetadata(prefix)
	if installed == nil || !samePathOrDirectory(installed.RootPath, m.TargetRoot) {
		return fmt.Errorf("mutable rebuild registered a different checkout for %s", prefix)
	}
	return l.store.ReplaceFileMtimes(prefix, installed.FileMtimes)
}
