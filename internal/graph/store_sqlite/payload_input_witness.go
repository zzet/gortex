package store_sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
)

// ErrPayloadInputChanged refuses publication when a selected input changed.
var ErrPayloadInputChanged = fmt.Errorf("%w: payload input changed", ErrCatalogStaleGuard)

// PayloadInputWitness binds selected ancestor rows to one live store core.
// It is process-local proof, not persisted cache authority.
type PayloadInputWitness struct {
	core             *storeCore
	admin            uint64
	revisions        []payloadInputRevision
	initialCopyID    int64
	initialRepo      string
	initialCopyReady int64
}
type payloadInputRevision struct {
	generation                    int64
	analysis, constants, bindings uint64
	state                         string
}

var nextPayloadRevisionCoreID atomic.Uint64

// Revision identities carry no database owner or lifetime after capture.
// A monotonically allocated ID also avoids address reuse after a core closes.
func (s *Store) payloadRevisionCoreIdentity() uint64 {
	if id := s.payloadInputIdentity.Load(); id != 0 {
		return id
	}
	id := nextPayloadRevisionCoreID.Add(1)
	if id == 0 {
		panic("store_sqlite: payload revision identity exhausted")
	}
	if s.payloadInputIdentity.CompareAndSwap(0, id) {
		return id
	}
	return s.payloadInputIdentity.Load()
}

// PayloadInputRevision is an opaque comparable revision of one selected handle.
// It describes cached input ownership, not catalog lifetime or publication authority.
type PayloadInputRevision struct {
	identity               uint64
	generation             int64
	analysis, input, admin uint64
}

// PayloadInputRevision samples only this handle's raw generation clocks. It
// includes sidecar/ownership changes and rare administration without implicitly
// adding base zero. The monotonic tuple is a conservative before/after check, not a
// coherent committed snapshot. The locked publication witness remains authority;
// no database read, writer gate or connection acquisition occurs.
func (s *Store) PayloadInputRevision() PayloadInputRevision {
	revision, _ := s.PayloadInputRevisionContext(context.Background())
	return revision
}

// PayloadInputRevisionContext permits checked readers to fail promptly after cancellation.
func (s *Store) PayloadInputRevisionContext(ctx context.Context) (PayloadInputRevision, error) {
	if ctx == nil || s == nil || s.coreless() {
		return PayloadInputRevision{}, ErrCatalogInvalidValue
	}
	if err := ctx.Err(); err != nil {
		return PayloadInputRevision{}, err
	}
	return PayloadInputRevision{identity: s.payloadRevisionCoreIdentity(), generation: s.viewGen, analysis: s.analysisViewCounter(s.viewGen).Load(), input: s.constantInputCounter(s.viewGen).Load(), admin: s.payloadInputAdminRevision.Load()}, nil
}

// CapturePayloadInputWitness must precede the checked projection. It includes
// exactly the supplied generations, holds no gate after return, and excludes no supplied
// ancestor. Callers must omit the generation they are about to build.
func (s *Store) CapturePayloadInputWitness(ctx context.Context, generationIDs []int64) (*PayloadInputWitness, error) {
	if ctx == nil || s == nil || s.coreless() {
		return nil, fmt.Errorf("%w: invalid input witness", ErrCatalogInvalidValue)
	}
	if len(generationIDs) == 0 {
		return nil, fmt.Errorf("%w: empty input witness", ErrCatalogInvalidValue)
	}
	ids := map[int64]bool{}
	for _, g := range generationIDs {
		if g < 0 {
			return nil, fmt.Errorf("%w: negative input generation", ErrCatalogInvalidValue)
		}
		ids[g] = true
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer s.writeMu.Unlock()
	conn, release, err := s.activeWriteConnLocked(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := conn.PingContext(ctx); err != nil {
		return nil, err
	}
	w := &PayloadInputWitness{core: s.storeCore, admin: s.payloadInputAdminRevision.Load()}
	for g := range ids {
		var state string
		if g > 0 {
			if err := conn.QueryRowContext(ctx, "SELECT state FROM view_generations WHERE generation_id=?", g).Scan(&state); err != nil {
				return nil, err
			}
		}
		w.revisions = append(w.revisions, payloadInputRevision{generation: g, analysis: s.analysisViewCounter(g).Load(), constants: s.constantInputCounter(g).Load(), bindings: s.semanticBindingInputCounter(g).Load(), state: state})
	}
	sort.Slice(w.revisions, func(i, j int) bool { return w.revisions[i].generation < w.revisions[j].generation })
	return w, nil
}

func (w *PayloadInputWitness) validateLocked(s *Store, ctx context.Context) error {
	if w == nil || w.core != s.storeCore || (len(w.revisions) == 0 && w.initialCopyID == 0) || w.admin != s.payloadInputAdminRevision.Load() {
		return ErrPayloadInputChanged
	}
	conn, release, err := s.activeWriteConnLocked(ctx)
	if err != nil {
		return err
	}
	defer release()
	if w.initialCopyID != 0 {
		return w.validateInitialCopy(ctx, conn)
	}
	for _, r := range w.revisions {
		if r.generation > 0 {
			var state string
			err := conn.QueryRowContext(ctx, "SELECT state FROM view_generations WHERE generation_id=?", r.generation).Scan(&state)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPayloadInputChanged
			}
			if err != nil {
				return err
			}
			if state != r.state {
				return ErrPayloadInputChanged
			}
		}
		if r.analysis != s.analysisViewCounter(r.generation).Load() || r.constants != s.constantInputCounter(r.generation).Load() || r.bindings != s.semanticBindingInputCounter(r.generation).Load() {
			return ErrPayloadInputChanged
		}
	}
	return nil
}

// PublishPayloadGenerationWithInputWitness leaves existing publication callers
// unchanged. Ancestor validation and the ready transition share one write gate.
func (s *Store) PublishPayloadGenerationWithInputWitness(ctx context.Context, generationID, publishedAt int64, witness *PayloadInputWitness) error {
	if witness == nil {
		return ErrPayloadInputChanged
	}
	p, err := s.PreparePayloadGenerationPublication(ctx, generationID)
	if err != nil {
		return err
	}
	return p.PublishWithInputWitness(ctx, publishedAt, witness)
}

func (p *PreparedPayloadGenerationPublication) PublishWithInputWitness(ctx context.Context, publishedAt int64, witness *PayloadInputWitness) error {
	if witness == nil {
		return ErrPayloadInputChanged
	}
	return p.publishWithInputWitness(ctx, publishedAt, true, witness)
}

func (c *Catalog) execGuardedWithInputWitness(ctx context.Context, w *PayloadInputWitness, subject, query string, args ...any) error {
	if w == nil {
		return c.execGuarded(ctx, subject, query, args...)
	}
	if ctx == nil {
		return errors.New("nil publication context")
	}
	if err := c.store.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer c.store.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.initialCopyReady > 0 {
		return c.publishInitialCopyLocked(ctx, w, subject, query, args...)
	}
	if err := w.validateLocked(c.store, ctx); err != nil {
		return err
	}
	result, err := c.store.execActiveWriteLocked(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrCatalogStaleGuard, subject)
	}
	return nil
}
