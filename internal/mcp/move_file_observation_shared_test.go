package mcp

import (
	"context"
	"github.com/zzet/gortex/internal/indexer"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func moveObservationExecutionFixture(t *testing.T) (*Server, *moveObservation, context.Context, *editAcknowledgement, string, string) {
	t.Helper()
	s, _ := setupContractMultiRepoServer(t, "fixture")
	t.Cleanup(func() {
		s.DrainBackground()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, s.multiIndexer.Close(ctx))
	})
	root, ok := s.multiIndexer.RepoRoot("fixture")
	require.True(t, ok)
	source, target := filepath.Join(root, "source.go"), filepath.Join(root, "target.go")
	require.NoError(t, os.WriteFile(source, []byte("package main\nfunc Before() {}\n"), 0600))
	require.NoError(t, os.WriteFile(target, []byte("package main\nfunc OldTarget() {}\n"), 0600))
	_, err := s.multiIndexer.IncrementalReindexRepo("fixture", []string{source, target})
	require.NoError(t, err)
	ctx, ack, _ := s.withEditAcknowledgement(t.Context())
	t.Cleanup(ack.finishActual)
	observation := s.beginMoveObservation(ctx, "fixture/source.go::Before", "fixture/target.go::Before", source, target, "fixture/source.go", "fixture/target.go", true)
	require.NotNil(t, observation)
	require.NoError(t, writeObservedMoveForTest(t, observation, ack, target, []byte("package main\nfunc Moved() {}\n")))
	require.NoError(t, writeObservedMoveForTest(t, observation, ack, source, []byte("package main\nfunc After() { Existing() }\n")))
	observation.finishWrites(true)
	return s, observation, ctx, ack, source, target
}
func captureMoveActualExecution(t *testing.T, s *Server, path string, observer *indexer.ReadRepairObserver) indexer.ReadRepairObservation {
	t.Helper()
	done := make(chan indexer.ReadRepairObservation, 1)
	wrapped := &indexer.ReadRepairObserver{Complete: func(o indexer.ReadRepairObservation) {
		if observer != nil {
			observer.Complete(o)
		}
		done <- o
	}}
	if observer != nil {
		wrapped.Session, wrapped.RequestIDKey = observer.Session, observer.RequestIDKey
	}
	_, err := s.multiIndexer.IncrementalReindexRepoObserved("fixture", []string{path}, wrapped)
	require.NoError(t, err)
	select {
	case actual := <-done:
		return actual
	case <-time.After(5 * time.Second):
		t.Fatal("actual direct observer did not join")
		return indexer.ReadRepairObservation{}
	}
}

// Fixture writes acquire real admission too; production callers retain their
// complete CAS set instead of reacquiring a path around individual effects.
func writeObservedMoveForTest(t *testing.T, observation *moveObservation, ack *editAcknowledgement, path string, content []byte) error {
	t.Helper()
	ctx := context.WithValue(t.Context(), editAcknowledgementKey{}, ack)
	ctx, release, err := acquireMutationPath(ctx, path)
	if err != nil {
		return err
	}
	defer release()
	_, err = observation.write(ctx, observation.server, path, content)
	return err
}

func writeMoveFileForTest(t *testing.T, s *Server, ack *editAcknowledgement, path string, content []byte) error {
	t.Helper()
	ctx := context.WithValue(t.Context(), editAcknowledgementKey{}, ack)
	ctx, release, err := acquireMutationPath(ctx, path)
	if err != nil {
		return err
	}
	defer release()
	_, err = s.writeMoveFile(ctx, "move_symbol", path, content)
	return err
}
