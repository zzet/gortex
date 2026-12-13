package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"go.uber.org/zap"
)

// fenceAdmission models the bare-root migration's read admission: a transfer stages only after
// every admitted reader released, and a reader admitted while it is pending sees its reason.
type fenceAdmission struct {
	mu      sync.Mutex
	live    int
	idle    *sync.Cond
	pending map[string]error
}

func newFenceAdmission() *fenceAdmission {
	a := &fenceAdmission{}
	a.idle = sync.NewCond(&a.mu)
	return a
}

func (a *fenceAdmission) admit(context.Context) (func(), map[string]error, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.live++
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.live--
			a.idle.Broadcast()
		})
	}, a.pending, nil
}

// stage closes the fence for prefix once every admitted reader has finished.
func (a *fenceAdmission) stage(prefix string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for a.live > 0 {
		a.idle.Wait()
	}
	a.pending = map[string]error{prefix: errors.New("repository " + prefix + " is recovering its bare-root owner")}
}

func (a *fenceAdmission) open() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pending = nil
}

// blockingStore holds AllNodes until released, so a read is in flight while the transfer stages.
type blockingStore struct {
	graph.Store
	entered, release chan struct{}
}

func (s *blockingStore) AllNodes() []*graph.Node {
	if s.entered != nil {
		close(s.entered)
		s.entered = nil
		<-s.release
	}
	return s.Store.AllNodes()
}

func TestDirectGraphReadsTakeTheBareOwnerReadAdmission(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "src/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "src/a.go", RepoPrefix: "src"})
	g.AddNode(&graph.Node{ID: "other/b.go::B", Kind: graph.KindFunction, Name: "B", FilePath: "other/b.go", RepoPrefix: "other"})
	store := &blockingStore{Store: g, entered: make(chan struct{}), release: make(chan struct{})}
	h := NewHandler(nil, store, "test", zap.NewNop())
	admission := newFenceAdmission()
	h.SetDirectReadAdmission(admission.admit)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	// An admitted read holds its admission while it reads the store, so the transfer waits for it.
	first := make(chan *httptest.ResponseRecorder, 1)
	entered := store.entered
	go func() { first <- get("/v1/graph") }()
	<-entered
	staged := make(chan struct{})
	go func() {
		admission.stage("src")
		close(staged)
	}()
	select {
	case <-staged:
		t.Fatal("the transfer staged while an admitted direct read was still reading the store")
	case <-time.After(50 * time.Millisecond):
	}
	close(store.release)
	require.Equal(t, http.StatusOK, (<-first).Code)
	<-staged

	// A new read of the pending repository gets the pending state instead of the store.
	for _, path := range []string{"/v1/graph", "/v1/graph?repo=src", "/v1/stats", "/v1/subgraph?id=src/a.go::A", "/v1/graph/constellation", "/v1/repos", "/v1/dashboard"} {
		rec := get(path)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, path)
		require.Contains(t, rec.Body.String(), "recovering its bare-root owner", path)
	}
	require.Equal(t, http.StatusOK, get("/v1/graph?repo=other").Code, "a read of another repository was refused")
	require.Equal(t, http.StatusOK, get("/v1/health").Code, "liveness was refused during the transfer")

	// Ordinary reads return once the fence opens.
	admission.open()
	rec := get("/v1/graph")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "src/a.go::A")
	admission.mu.Lock()
	defer admission.mu.Unlock()
	require.Zero(t, admission.live, "a direct read leaked its admission")
}

// stalledWriter is a client that stopped reading: its first body write never returns until unblocked.
type stalledWriter struct {
	header           http.Header
	writing, unblock chan struct{}
	once             sync.Once
}

func (w *stalledWriter) Header() http.Header { return w.header }
func (w *stalledWriter) WriteHeader(int)     {}
func (w *stalledWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { close(w.writing) })
	<-w.unblock
	return len(b), nil
}

func TestAStalledDirectReadClientDoesNotHoldTheTransfer(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "src/a.go::A", Kind: graph.KindFunction, Name: "A", FilePath: "src/a.go", RepoPrefix: "src"})
	h := NewHandler(nil, g, "test", zap.NewNop())
	admission := newFenceAdmission()
	h.SetDirectReadAdmission(admission.admit)
	w := &stalledWriter{header: http.Header{}, writing: make(chan struct{}), unblock: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/graph", nil))
	}()
	<-w.writing
	staged := make(chan struct{})
	go func() {
		admission.stage("src")
		close(staged)
	}()
	select {
	case <-staged:
	case <-time.After(10 * time.Second):
		close(w.unblock)
		t.Fatal("a client that stopped reading held the transfer drain")
	}
	close(w.unblock)
	<-done
}

// Liveness answers even when the admission itself fails.
func TestHealthAnswersWhenTheReadAdmissionFails(t *testing.T) {
	h := NewHandler(nil, graph.New(), "test", zap.NewNop())
	h.SetDirectReadAdmission(func(context.Context) (func(), map[string]error, error) {
		return nil, nil, errors.New("repository admissions stopped")
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/stats", nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
}
