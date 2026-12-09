package semantic

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

type startupAdmissionKey struct{}

// exportStageProvider is a file-batch provider with the optional export
// preparation and admission capabilities. Each stage records the deadline it
// ran under and whether it saw the held admission.
type exportStageProvider struct {
	prepare         func(context.Context) error
	prepared        int
	bound           int
	acquired        int
	released        int
	prepareLeft     time.Duration
	bindLeft        time.Duration
	bindAdmitted    bool
	prepareAdmitted bool
}

func (p *exportStageProvider) Name() string                                      { return "export-stage" }
func (p *exportStageProvider) Languages() []string                               { return []string{"go"} }
func (p *exportStageProvider) Available() bool                                   { return true }
func (p *exportStageProvider) Close() error                                      { return nil }
func (p *exportStageProvider) Enrich(graph.Store, string) (*EnrichResult, error) { return nil, nil }
func (p *exportStageProvider) EnrichFile(graph.Store, string, string) (*EnrichResult, error) {
	return nil, nil
}

func (p *exportStageProvider) AcquireFileExportAdmission(context.Context) (func(context.Context) context.Context, func(), error) {
	p.acquired++
	return func(ctx context.Context) context.Context {
		return context.WithValue(ctx, startupAdmissionKey{}, true)
	}, func() { p.released++ }, nil
}

func (p *exportStageProvider) PrepareFileExportsContext(ctx context.Context, _, _ string, _ []string) error {
	p.prepared++
	p.prepareAdmitted = ctx.Value(startupAdmissionKey{}) != nil
	if d, ok := ctx.Deadline(); ok {
		p.prepareLeft = time.Until(d)
	}
	if p.prepare != nil {
		return p.prepare(ctx)
	}
	return nil
}

func (p *exportStageProvider) EnrichFilesContext(ctx context.Context, _ graph.Store, _, _ string, _ []string) (*EnrichResult, error) {
	p.bound++
	p.bindAdmitted = ctx.Value(startupAdmissionKey{}) != nil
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

func TestEnrichStartupFilesPreparesExportsBeforeTheBindingDeadline(t *testing.T) {
	t.Run("preparation outlasting the semantic timeout leaves binding its full window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := &exportStageProvider{prepare: func(context.Context) error {
				time.Sleep(3 * time.Second) // longer than TimeoutSeconds
				return nil
			}}
			m := newExportStageManager(p)
			defer func() { _ = m.Close() }()

			_, err := m.EnrichStartupFilesContext(t.Context(), graph.New(), "r", t.TempDir(), "go", []string{"r/a.go"})
			require.NoError(t, err)
			require.Equal(t, 1, p.prepared)
			require.Equal(t, 1, p.bound)
			require.Equal(t, startupFileExportTimeout, p.prepareLeft)
			require.Equal(t, 2*time.Second, p.bindLeft)
			require.True(t, p.prepareAdmitted && p.bindAdmitted, "one admission spans both stages")
			require.Equal(t, 1, p.acquired)
			require.Equal(t, 1, p.released)
		})
	})

	t.Run("ordinary file passes never prepare exports", func(t *testing.T) {
		p := &exportStageProvider{}
		m := newExportStageManager(p)
		defer func() { _ = m.Close() }()

		_, err := m.EnrichFiles(graph.New(), "r", t.TempDir(), "go", []string{"r/a.go"})
		require.NoError(t, err)
		require.Zero(t, p.prepared)
		require.Zero(t, p.acquired)
		require.Equal(t, 1, p.bound)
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

				_, err := m.EnrichStartupFilesContext(parent, graph.New(), "r", t.TempDir(), "go", []string{"r/a.go"})
				require.Error(t, err)
				require.Zero(t, p.bound)
				require.Equal(t, 1, p.released, "a failed stage returns its admission")
				require.NoError(t, parent.Err(), "the stage deadline is local to the pass")
				if name != "failure" {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
			})
		})
	}
}
