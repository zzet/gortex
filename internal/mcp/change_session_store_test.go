//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
)

// changeStoreAt is a store with a settable clock and daemon-wide limit.
func changeStoreAt(ceiling int64) (*changeStore, *atomic.Int64) {
	var seconds atomic.Int64
	return &changeStore{ceiling: ceiling, now: func() time.Time { return time.Unix(seconds.Load(), 0) }}, &seconds
}

func putChange(t *testing.T, cs *changeStore, owner string, size int, closed bool) (string, error) {
	t.Helper()
	op, _, err := cs.start(t.Context(), owner)
	if err != nil {
		return "", err
	}
	defer op.release()
	return op.id, op.publish(make([]byte, size), closed)
}

func TestChangeStoreCeiling(t *testing.T) {
	require.EqualValues(t, 32<<20, changeStoreCeiling(0, 0), "unknown host memory")
	require.EqualValues(t, 64<<20, changeStoreCeiling(1<<62, 16<<30))
	require.EqualValues(t, 256<<20, changeStoreCeiling(0, 1<<40))
	require.EqualValues(t, 1<<20, changeStoreCeiling(64<<20, 1<<40), "a small explicit limit is not raised")
	require.EqualValues(t, 256<<20, changeStoreCeiling(64<<30, 0))
}

func TestChangeStoreSessionLimits(t *testing.T) {
	cs, clock := changeStoreAt(1 << 40)
	var ids []string
	for i := range changeRecordsPerSession {
		clock.Add(1)
		id, err := putChange(t, cs, "a", 10, i == 1)
		require.NoError(t, err)
		ids = append(ids, id)
	}
	// The closed record makes room; the open ones never do.
	_, err := putChange(t, cs, "a", 10, false)
	require.NoError(t, err)
	_, err = cs.read("a", ids[1])
	require.Equal(t, errChangeUnknown, err)
	_, err = putChange(t, cs, "a", 10, false)
	require.Equal(t, errChangeSessionFull, err)
	for _, i := range []int{0, 2, 3} {
		_, err := cs.read("a", ids[i])
		require.NoError(t, err)
	}
	_, err = putChange(t, cs, "b", 10, false)
	require.NoError(t, err, "another session has its own allowance")

	// A state that does not fit is refused and the previous one stays.
	op, _, err := cs.resume(t.Context(), "b", cs.list("b")[0].ID)
	require.NoError(t, err)
	require.Equal(t, errChangeSessionFull, op.publish(make([]byte, changeSessionMaxBytes), false))
	op.release()
	require.Len(t, cs.list("b")[0].state, 10)
	requireChangeBytes(t, cs)
}

func TestChangeStoreDaemonLimit(t *testing.T) {
	const size = 1 << 20
	cs, clock := changeStoreAt(3*size + changeOpReserve)
	var ids []string
	for i := range 3 {
		clock.Add(1)
		id, err := putChange(t, cs, fmt.Sprint("s", i), size-changeRecordOverhead, i == 2)
		require.NoError(t, err)
		ids = append(ids, id)
	}
	_, err := putChange(t, cs, "s9", size-changeRecordOverhead, false)
	require.NoError(t, err, "a closed record of another session is reclaimed")
	_, err = cs.read("s2", ids[2])
	require.Equal(t, errChangeUnknown, err)
	_, err = putChange(t, cs, "s9", size, false)
	require.Equal(t, errChangeStoreFull, err)
	require.LessOrEqual(t, cs.bytes, cs.ceiling)
	require.Len(t, cs.list("s9"), 1, "the refused record is gone")
	requireChangeBytes(t, cs)
}

// requireChangeBytes checks the accounting against what is held.
func requireChangeBytes(t *testing.T, cs *changeStore) {
	t.Helper()
	cs.mu.Lock()
	defer cs.mu.Unlock()
	var held int64
	for owner, records := range cs.owners {
		require.NotEmpty(t, records, owner)
		for _, rec := range records {
			want := changeRecordOverhead + int64(len(rec.state))
			if rec.op != nil {
				want += changeOpReserve
			}
			require.Equal(t, want, rec.bytes)
			held += want
		}
	}
	require.Equal(t, held, cs.bytes)
}

func TestChangeStoreExpiry(t *testing.T) {
	cs, clock := changeStoreAt(1 << 40)
	kept, err := putChange(t, cs, "a", 10, false)
	require.NoError(t, err)
	lost, err := putChange(t, cs, "a", 10, false)
	require.NoError(t, err)
	clock.Store(int64((changeRecordIdle - time.Second).Seconds()))
	_, err = cs.read("a", kept)
	require.NoError(t, err)
	clock.Add(1)
	_, err = cs.read("a", lost)
	require.Equal(t, errChangeUnknown, err)
	require.Len(t, cs.list("a"), 1, "reading a record extends it")
	clock.Add(int64(changeRecordIdle.Seconds()))
	require.Empty(t, cs.list("a"))
	require.Zero(t, cs.bytes)
	require.Empty(t, cs.owners)
	cs.close()
	require.Nil(t, cs.timer)
	_, _, err = cs.start(t.Context(), "a")
	require.Equal(t, errChangeClosing, err)
}

// A publication frees expired records before it reclaims a closed one that is
// still in use, and does not bring back its own record once that has expired.
func TestChangeStorePublishExpiresFirst(t *testing.T) {
	const size = 1 << 20
	idle := int64(changeRecordIdle.Seconds())
	cs, clock := changeStoreAt(2*size + changeRecordOverhead + changeOpReserve)
	defer cs.close()
	_, err := putChange(t, cs, "expired", size-changeRecordOverhead, false)
	require.NoError(t, err)
	clock.Store(100)
	closed, err := putChange(t, cs, "closed", size-changeRecordOverhead, true)
	require.NoError(t, err)
	op, _, err := cs.start(t.Context(), "a")
	require.NoError(t, err)
	clock.Store(idle)
	require.NoError(t, op.publish(make([]byte, size), false))
	op.release()
	_, err = cs.read("closed", closed)
	require.NoError(t, err, "the expired record made enough room")
	require.Empty(t, cs.owners["expired"])
	requireChangeBytes(t, cs)

	op, _, err = cs.resume(t.Context(), "a", op.id)
	require.NoError(t, err)
	clock.Add(idle)
	require.Equal(t, errChangeGone, op.publish([]byte("late"), false))
	op.release()
	require.Zero(t, cs.bytes)
}

func TestChangeStoreFollowsMemoryLimit(t *testing.T) {
	was := debug.SetMemoryLimit(8 << 30)
	defer debug.SetMemoryLimit(was)
	cs := &changeStore{}
	require.EqualValues(t, 128<<20, cs.limit())
	debug.SetMemoryLimit(4 << 30)
	require.EqualValues(t, 64<<20, cs.limit())
}

func TestChangeStoreRemovalCancelsWork(t *testing.T) {
	for name, remove := range map[string]func(*changeStore, string){
		"discard":    func(cs *changeStore, id string) { _ = cs.discard("a", id) },
		"disconnect": func(cs *changeStore, _ string) { cs.drop("a") },
		"shutdown":   func(cs *changeStore, _ string) { cs.close() },
	} {
		t.Run(name, func(t *testing.T) {
			cs, _ := changeStoreAt(1 << 40)
			id, err := putChange(t, cs, "a", 10, false)
			require.NoError(t, err)
			op, ctx, err := cs.resume(t.Context(), "a", id)
			require.NoError(t, err)
			_, _, err = cs.resume(t.Context(), "a", id)
			require.Equal(t, errChangeBusy, err)
			remove(cs, id)
			<-ctx.Done()
			var gone *changeError
			require.ErrorAs(t, changeContextError(ctx), &gone)
			require.Equal(t, changeGone, gone.Reason)
			require.Equal(t, errChangeGone, op.publish([]byte("late"), false))
			op.release()
			require.Zero(t, cs.bytes)
			require.Empty(t, cs.owners)
		})
	}
	// A caller that goes away is not a removed record.
	cs, _ := changeStoreAt(1 << 40)
	parent, cancel := context.WithCancel(t.Context())
	op, ctx, err := cs.start(parent, "a")
	require.NoError(t, err)
	cancel()
	require.ErrorIs(t, changeContextError(ctx), context.Canceled)
	op.release()
	require.Zero(t, cs.bytes)
}

// Many writers on a few records while others discard them: every publication
// lands on the state it was derived from, and the accounting ends at zero.
func TestChangeStoreConcurrentWriters(t *testing.T) {
	cs := &changeStore{ceiling: 1 << 40}
	id, err := putChange(t, cs, "a", 0, false)
	require.NoError(t, err)
	var published atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				op, _, err := cs.resume(t.Context(), "a", id)
				if errors.Is(err, errChangeBusy) {
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				if op.publish([]byte(string(op.state)+"x"), false) == nil {
					published.Add(1)
				}
				op.release()
			}
		})
		wg.Go(func() {
			for range 50 {
				op, _, err := cs.start(t.Context(), "b")
				if err != nil {
					continue
				}
				wg.Go(func() { _ = cs.discard("b", op.id) })
				_ = op.publish([]byte("y"), true)
				op.release()
				cs.list("b")
			}
		})
	}
	wg.Wait()
	snapshot, err := cs.read("a", id)
	require.NoError(t, err)
	require.Len(t, snapshot.state, int(published.Load()), "no publication was lost or doubled")
	requireChangeBytes(t, cs)
	cs.close()
	require.Zero(t, cs.bytes)
}

// The same through the operations: one of two concurrent calls works, the
// other is told to retry, and a discard ends the work without a result.
func TestChangeSessionConcurrentCallsAndDiscard(t *testing.T) {
	f := newChangeFixture(t)
	r := f.begin(changeAnchors{Symbols: []string{"Target"}})

	original := detectGitDiffFn
	t.Cleanup(func() { detectGitDiffFn = original })
	entered, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	detectGitDiffFn = func(ctx context.Context, root, prefix, scope, baseRef string) (*analysis.DiffResult, error) {
		once.Do(func() {
			close(entered)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		})
		return original(ctx, root, prefix, scope, baseRef)
	}
	finish := func() chan error {
		done := make(chan error, 1)
		go func() {
			_, err := f.s.changeFinish(f.ctx, r.ID)
			done <- err
		}()
		return done
	}
	first := finish()
	<-entered
	_, err := f.s.changeFinish(f.ctx, r.ID)
	require.Equal(t, errChangeBusy, err)
	saved, err := f.s.changeStatus(f.ctx, r.ID)
	require.NoError(t, err)
	require.Equal(t, 1, saved.Revision, "status answers from the last report meanwhile")
	list, err := f.s.changeList(f.ctx)
	require.NoError(t, err)
	require.True(t, list[0].Busy)
	require.NoError(t, f.s.changeDiscard(f.ctx, r.ID))
	select {
	case err = <-first:
	case <-time.After(30 * time.Second):
		t.Fatal("discard did not end the running call")
	}
	requireChangeReason(t, err, changeGone)
	require.Empty(t, f.s.changes.owners)
	require.Zero(t, f.s.changes.bytes)
	close(proceed)
}

func TestChangeStateDropsOversizedRelations(t *testing.T) {
	big := &changeRelations{Complete: true, Cut: []string{strings.Repeat("x", changeMaxRelationBytes)}}
	st := &changeState{Relations: map[string]*changeRelations{
		changeOfTargets: big, changeOfEdits: {Complete: true, Seeds: "kept"}, "partial": {}}, Report: &changeReport{}}
	raw, err := st.encode()
	require.NoError(t, err)
	back, err := decodeChangeState(raw)
	require.NoError(t, err)
	require.Len(t, back.Relations, 1)
	require.Equal(t, "kept", back.Relations[changeOfEdits].Seeds)
	require.Len(t, st.Relations, 3, "encoding does not change the state it reads")
}
