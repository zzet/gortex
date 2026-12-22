package indexer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// failedRetirementFixture builds one failed generation a fresh lifecycle
// discovers as owed retirement work.
func failedRetirementFixture(t *testing.T) (*store_sqlite.Store, int64, time.Time) {
	t.Helper()
	fixture := newSparseBuildFlightFixture(t)
	started := time.Now()
	request := fixture.request
	request.Identity.CreatedAt = started.Add(-time.Hour).Unix()
	wantErr := errors.New("leave a failed generation to retire")
	request.PrePublish = func(context.Context, int64) error { return wantErr }
	generationID, _, err := fixture.builder.Build(context.Background(), request)
	if !errors.Is(err, wantErr) {
		t.Fatalf("fixture build error = %v, want %v", err, wantErr)
	}
	return fixture.store, generationID, started
}
