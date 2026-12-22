package semantic

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// exportStageProvider is a file-batch provider with the optional export
// preparation capability. Each stage records the deadline it ran under.
type exportStageProvider struct {
	mu          sync.Mutex
	prepare     func(context.Context) error
	prepared    int
	bound       int
	active      int // preparations running now
	maxActive   int
	prepareLeft []time.Duration
	bindLeft    time.Duration
}

func (p *exportStageProvider) Name() string                                      { return "export-stage" }
func (p *exportStageProvider) Languages() []string                               { return []string{"go"} }
func (p *exportStageProvider) Available() bool                                   { return true }
func (p *exportStageProvider) Close() error                                      { return nil }
func (p *exportStageProvider) Enrich(graph.Store, string) (*EnrichResult, error) { return nil, nil }
func (p *exportStageProvider) EnrichFile(graph.Store, string, string) (*EnrichResult, error) {
	return nil, nil
}

func (p *exportStageProvider) PrepareFileExportsContext(ctx context.Context, _, _ string, _ []string) error {
	p.mu.Lock()
	p.prepared++
	p.active++
	p.maxActive = max(p.maxActive, p.active)
	if d, ok := ctx.Deadline(); ok {
		p.prepareLeft = append(p.prepareLeft, time.Until(d))
	}
	prepare := p.prepare
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.active--
		p.mu.Unlock()
	}()
	if prepare != nil {
		return prepare(ctx)
	}
	return nil
}

func (p *exportStageProvider) EnrichFilesContext(ctx context.Context, _ graph.Store, _, _ string, _ []string) (*EnrichResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bound++
	if d, ok := ctx.Deadline(); ok {
		p.bindLeft = time.Until(d)
	}
	return &EnrichResult{Provider: p.Name(), Language: "go"}, nil
}

func newExportStageManager(p *exportStageProvider) *Manager {
	m := NewManager(Config{Enabled: true, TimeoutSeconds: 2}, zap.NewNop())
	m.RegisterProvider(p)
	return m
}

// enrichStartup runs a one-file startup pass; the fake provider ignores the root.
func enrichStartup(ctx context.Context, _ *testing.T, m *Manager) error {
	_, err := m.EnrichStartupFilesContext(ctx, graph.New(), "r", "root", "go", []string{"r/a.go"})
	return err
}

func TestEnrichStartupFilesPreparesExportsBeforeTheBindingDeadline(t *testing.T) {
	t.Run("preparation outlasting the semantic timeout leaves binding its full window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := &exportStageProvider{prepare: func(context.Context) error {
				time.Sleep(3 * time.Second) // longer than TimeoutSeconds
				return nil
			}}
			m := newExportStageManager(p)
			defer func() { _ = m.Close() }()

			require.NoError(t, enrichStartup(t.Context(), t, m))
			require.Equal(t, 1, p.prepared)
			require.Equal(t, 1, p.bound)
			require.Equal(t, []time.Duration{startupFileExportTimeout}, p.prepareLeft)
			require.Equal(t, 2*time.Second, p.bindLeft)
		})
	})

	t.Run("ordinary file passes never prepare exports", func(t *testing.T) {
		p := &exportStageProvider{}
		m := newExportStageManager(p)
		defer func() { _ = m.Close() }()

		_, err := m.EnrichFiles(graph.New(), "r", t.TempDir(), "go", []string{"r/a.go"})
		require.NoError(t, err)
		require.Zero(t, p.prepared)
		require.Equal(t, 1, p.bound)
	})

	t.Run("preparations run one at a time, each with a full window once admitted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := &exportStageProvider{prepare: func(context.Context) error {
				time.Sleep(300 * time.Second) // most of the window, twice over in total
				return nil
			}}
			m := newExportStageManager(p)
			defer func() { _ = m.Close() }()

			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := range errs {
				wg.Go(func() { errs[i] = enrichStartup(t.Context(), t, m) })
			}
			wg.Wait()
			require.NoError(t, errors.Join(errs...), "the queued repository keeps its full window")
			require.Equal(t, 1, p.maxActive)
			require.Equal(t, []time.Duration{startupFileExportTimeout, startupFileExportTimeout}, p.prepareLeft)
			require.Equal(t, 2, p.bound)
		})
	})

	t.Run("waiting for a turn is bounded by the caller's context", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			p := &exportStageProvider{prepare: func(context.Context) error {
				<-release
				return nil
			}}
			m := newExportStageManager(p)
			defer func() { _ = m.Close() }()

			first := make(chan error, 1)
			go func() { first <- enrichStartup(t.Context(), t, m) }()
			synctest.Wait() // the first preparation holds the slot

			waiting, cancel := context.WithCancel(t.Context())
			second := make(chan error, 1)
			go func() { second <- enrichStartup(waiting, t, m) }()
			synctest.Wait()
			cancel()
			require.ErrorIs(t, <-second, context.Canceled)
			require.Equal(t, 1, p.prepared, "the cancelled pass never prepared")

			close(release)
			require.NoError(t, <-first)
		})
	})

	for name, prepare := range map[string]func(context.Context) error{
		"failure": func(context.Context) error { return errors.New("export failed") },
		"deadline": func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
		"nil after deadline": func(ctx context.Context) error {
			<-ctx.Done()
			return nil
		},
	} {
		t.Run("preparation "+name+" skips binding", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				p := &exportStageProvider{prepare: prepare}
				m := newExportStageManager(p)
				defer func() { _ = m.Close() }()

				err := enrichStartup(parent, t, m)
				require.Error(t, err)
				require.Zero(t, p.bound)
				require.NoError(t, parent.Err(), "the stage deadline is local to the pass")
				if name != "failure" {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}

				p.mu.Lock()
				p.prepare = nil
				p.mu.Unlock()
				require.NoError(t, enrichStartup(parent, t, m), "a failed preparation frees the slot")
			})
		})
	}
}
