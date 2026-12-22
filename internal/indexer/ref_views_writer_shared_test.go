package indexer

import "context"

// holdWriter takes the store's mutation gate for the rest of the test — the
// state a running build leaves it in. The release is registered as cleanup
// too, so a failing assertion cannot wedge the store's teardown.
func (f *refViewFixture) holdWriter() func() {
	f.t.Helper()
	release, err := f.store.HoldWriteGate(context.Background())
	if err != nil {
		f.t.Fatalf("hold the store's write gate: %v", err)
	}
	f.t.Cleanup(release)
	return release
}

// answerWithin runs one selection on its own goroutine and returns what it
// answered, failing the test if ctx expires first.
//
// The context is the assertion, not a timeout dressed up as one: every test
// here claims a selection answers WITHOUT waiting the writer out, and a
// context that expired is that claim failing. The goroutine exists so the
// failure is an assertion rather than a package-wide deadlock — a selection
// queued on the gate returns only once the gate is released.
func (f *refViewFixture) answerWithin(
	ctx context.Context,
	manager *RefViewManager,
	ref string,
	release func(),
) (RefViewResult, error) {
	f.t.Helper()
	type answer struct {
		result RefViewResult
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		result, err := manager.EnsureRefView(ctx, f.request(ref))
		answered <- answer{result: result, err: err}
	}()
	select {
	case got := <-answered:
		return got.result, got.err
	case <-ctx.Done():
		// Unwedge the queued selection before failing, so the goroutine is
		// not still holding the store open when the fixture tears it down.
		release()
		<-answered
		f.t.Fatal("the selection never answered while the writer was saturated")
		return RefViewResult{}, nil
	}
}
