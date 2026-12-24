package goanalysis

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/semantic"
)

// Outcomes of PrepareCheckoutClosure besides the warm-up's ineligible_<reason>
// codes (warmupEligible).
const (
	demandClosureDisabled = "disabled"
	demandClosureNoGo     = "no_go_files"
	demandClosureFull     = "full"
	demandClosureManifest = "manifest_changed"
	demandClosureBusy     = "busy"
	demandClosureWarm     = "warm"
	demandClosureListed   = "listed"
	demandClosureFailed   = "failed"
	demandClosureGaveUp   = "failed_before"
)

// demandClosureEnabled reports whether a checkout may list a pass's closure
// ahead of the pass. GORTEX_GOTYPES_DEMAND_CLOSURE=0 turns it off.
func demandClosureEnabled() bool {
	return strings.TrimSpace(os.Getenv("GORTEX_GOTYPES_DEMAND_CLOSURE")) != "0"
}

// Prepared metadata isn't part of the checkout cache until the foreground
// pass takes it and runs the normal root, import and dependency validations.
type preparedClosure struct {
	listing *tcListing
	roots   map[string]struct{}
}

// Speculative listings share one slot across the provider. They never wait
// for a compiler or consume a foreground admission. The warm-up registry owns
// the reservation so an in-flight targeted listing cannot be displaced.
func (r *warmupRegistry) startDemand(ctx context.Context, dir string) (context.Context, func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.demandCancel != nil || r.loads[dir] != 0 || r.relistCancel[dir] != nil ||
		(r.active != nil && r.active.loadDir == dir) || (r.ctx != nil && r.ctx.Err() != nil) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, defaultTargetedWait)
	r.demandDir, r.demandCancel = dir, cancel
	return ctx, func() {
		cancel()
		r.mu.Lock()
		r.demandDir, r.demandCancel = "", nil
		r.mu.Unlock()
	}
}

// PrepareCheckoutClosure lists only the packages of committed files. The
// actual pass discovers any additional line-directive roots from the final
// checkout. It can adopt a finished listing; it never waits for speculation.
func (p *Provider) PrepareCheckoutClosure(ctx context.Context, root string, files []string, scope semantic.CheckoutCompilerScope) string {
	if !demandClosureEnabled() || !scope.HandleRoots || !scope.TypecheckCache || scope.ManifestChanged {
		return demandClosureDisabled
	}
	if ctx == nil {
		ctx = context.Background()
	}
	loadDir, reason := p.warmupEligible(root)
	if reason != "" {
		return reason
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "ineligible_path"
	}
	rel := make(map[string]struct{}, len(files))
	for _, file := range files {
		if !strings.HasSuffix(file, ".go") {
			continue
		}
		r, err := filepath.Rel(absRoot, file)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
			continue
		}
		rel[filepath.ToSlash(r)] = struct{}{}
	}
	if len(rel) == 0 {
		return demandClosureNoGo
	}
	plan := planHandleRoots(absRoot, loadDir, "", rel, scope)
	if plan.full {
		return demandClosureFull
	}
	if plan.empty() {
		return demandClosureNoGo
	}
	overlay := make(map[string][]byte)
	digest := snapshotGoManifests(loadDir, overlay)
	if len(overlay[filepath.Join(loadDir, "go.mod")]) == 0 || !standaloneDemandModule(loadDir) {
		return "ineligible_module"
	}
	st := p.preparationState(loadDir, digest)
	if st == nil {
		return demandClosureManifest
	}
	if !st.mu.TryLock() {
		return demandClosureBusy
	}
	// Only inspect metadata here. Validating the files, or loading anything,
	// under this lock would put preparation on the foreground critical path.
	reason = "root_unlisted"
	if len(st.meta) == 0 {
		reason = "cold"
	}
	missing, untried := false, false
	for dir := range plan.rootDirs {
		if st.byDir[dir] != nil {
			continue
		}
		if st.prepared != nil {
			if _, ok := st.prepared.roots[dir]; ok {
				continue
			}
		}
		missing = true
		if _, failed := st.unprepared[dir]; !failed {
			untried = true
			break
		}
	}
	if !missing {
		st.mu.Unlock()
		return demandClosureWarm
	}
	if !untried {
		st.mu.Unlock()
		return demandClosureGaveUp
	}
	ctx, release := p.warm.startDemand(ctx, loadDir)
	st.mu.Unlock()
	if release == nil {
		return demandClosureBusy
	}
	defer release()
	if !pinDemandRoots(ctx, plan.rootDirs, overlay) {
		st.noteUnprepared(ctx, plan.rootDirs)
		return "ineligible_sources"
	}
	cfg := listingConfig(ctx, loadDir, nil)
	cfg.Overlay = overlay
	cfg.Env = append(os.Environ(), "GOWORK=off")
	start := time.Now()
	listing, err := p.loadListing(cfg, plan.patterns)
	outcome := demandClosureFailed
	if err == nil && ctx.Err() == nil && listing.matchesSnapshot(plan.rootDirs, overlay) && goManifestDigest(loadDir) == digest {
		outcome = demandClosureBusy
		if st.mu.TryLock() {
			if ctx.Err() == nil {
				st.prepared = &preparedClosure{listing: listing, roots: plan.rootDirs}
				outcome = demandClosureListed
			}
			st.mu.Unlock()
		}
	} else {
		st.noteUnprepared(ctx, plan.rootDirs)
	}
	if p.logger != nil {
		fields := []zap.Field{
			zap.String("root", absRoot),
			zap.String("outcome", outcome),
			zap.String("miss_reason", reason),
			zap.Int("root_patterns", len(plan.patterns)),
			zap.Int("files", len(rel)),
			zap.Int64("go_list_ms", listing.elapsed.Milliseconds()),
			zap.Duration("elapsed", time.Since(start)),
		}
		if err != nil {
			fields = append(fields, zap.Error(err))
		}
		p.logger.Info("go-types: demand closure listing", fields...)
	}
	return outcome
}

// noteUnprepared remembers a failed attempt until the next pass or another
// root. One that a foreground load or shutdown cancelled doesn't count, and a
// pass that holds the state is about to list for itself.
func (st *checkoutTypecheckState) noteUnprepared(ctx context.Context, roots map[string]struct{}) {
	if errors.Is(ctx.Err(), context.Canceled) || !st.mu.TryLock() {
		return
	}
	defer st.mu.Unlock()
	if st.unprepared == nil {
		st.unprepared = make(map[string]struct{}, len(roots))
	}
	maps.Copy(st.unprepared, roots)
}

// Do not substitute our module snapshot for a different workspace or a
// redirected manifest. The ordinary pass handles those configurations.
func standaloneDemandModule(dir string) bool {
	if flags := os.Getenv("GOFLAGS"); strings.Contains(flags, "-modfile") || strings.Contains(flags, "-overlay") {
		return false
	}
	switch os.Getenv("GOWORK") {
	case "off":
		return true
	case "", "auto":
		for {
			if _, err := os.Stat(filepath.Join(dir, "go.work")); !os.IsNotExist(err) {
				return false
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				return true
			}
			dir = parent
		}
	default:
		return false
	}
}

// Freeze the source selection Go sees, including currently ignored candidates.
// This also pins the build headers if a writer swaps a file twice during list.
// Leave oversized packages to the normal path rather than retaining unbounded
// source buffers for an optional optimization.
func pinDemandRoots(ctx context.Context, dirs map[string]struct{}, overlay map[string][]byte) bool {
	const maxBytes = 32 << 20
	remaining := int64(maxBytes)
	for dir := range dirs {
		names, err := listGoSources(dir)
		if err != nil || len(names) == 0 || len(names)+len(overlay) > sourceDependencyFileCap {
			return false
		}
		for _, name := range names {
			if ctx.Err() != nil {
				return false
			}
			file := filepath.Join(dir, name)
			info, err := os.Lstat(file)
			if err != nil || !info.Mode().IsRegular() || info.Size() > remaining {
				return false
			}
			f, err := os.Open(file)
			if err != nil {
				return false
			}
			data := make([]byte, info.Size())
			_, readErr := io.ReadFull(f, data)
			after, statErr := f.Stat()
			_ = f.Close()
			if readErr != nil || statErr != nil || !os.SameFile(info, after) || after.Size() != info.Size() {
				return false
			}
			remaining -= int64(len(data))
			overlay[file] = data
		}
	}
	return true
}

// The Go command decides membership before loadListing records the live
// manifests. A missing dependency file leaves no new timestamp, so compare
// the listed names too. Roots are parsed anew: only matching build headers are safe,
// and even then the earlier export must never serve a later dependent.
func (l *tcListing) matchesSnapshot(dirs map[string]struct{}, overlay map[string][]byte) bool {
	for _, pkg := range l.pkgs {
		if !mutablePackage(pkg) {
			continue
		}
		m := l.manifests[pkg.PkgPath]
		if !m.matchesListedCandidates(pkg) {
			return false
		}
		if _, root := dirs[filepath.Clean(pkg.Dir)]; !root {
			if m.stale {
				return false
			}
			continue
		}
		for name, rec := range m.files {
			src, ok := overlay[filepath.Join(pkg.Dir, name)]
			if !ok {
				return false
			}
			if sha256.Sum256(src) != rec.content {
				if headerHash(src) != rec.header {
					return false
				}
				m.stale = true
			}
		}
	}
	return true
}
