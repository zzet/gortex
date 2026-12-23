package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// contractLaneMutation runs one mutation body through the Indexer's own lane
// or the MultiIndexer's repository lane of the fixture repository, and
// overtakes it, when asked, with a newer mutation of the same owner admitted
// as the body ends.
type contractLaneMutation struct {
	f    *contractJobFixture
	idx  *Indexer
	lane string
}

func newContractLaneMutation(t *testing.T, f *contractJobFixture, lane string) *contractLaneMutation {
	t.Helper()
	f.mi.mu.RLock()
	idx := f.mi.indexers["fixture"]
	f.mi.mu.RUnlock()
	require.NotNil(t, idx)
	return &contractLaneMutation{f: f, idx: idx, lane: lane}
}

// overtake admits a newer mutation of the lane's owner and waits until the
// running one is superseded; the returned func abandons the newer receipt.
func (m *contractLaneMutation) overtake() func() {
	authority, target := m.idx.outputGenerationAuthority(), m.idx.legacyOutputTarget()
	if m.lane == "multi_indexer" {
		authority = m.f.mi.outputGenerationAuthority()
		target = legacyOutputTargetFor(outputStoreIdentity(m.f.mi.graph), "fixture", m.f.mi.repoRootPath("fixture"), "prefix:fixture")
	}
	newer := make(chan *OutputMutationReceipt, 1)
	issued := authority.Stats().Issued
	go func() {
		receipt, err := authority.Begin(context.Background(), OutputEntryIndexFile, target)
		if err != nil {
			receipt = nil
		}
		newer <- receipt
	}()
	for deadline := time.Now().Add(10 * time.Second); authority.Stats().Issued == issued && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	return func() {
		if receipt := <-newer; receipt != nil {
			receipt.Abandon()
		}
	}
}

func (m *contractLaneMutation) run(ctx context.Context, body func(func(*OutputSourceContent)) error) error {
	if m.lane == "multi_indexer" {
		return m.f.mi.withRepositoryOutputGenerationSource(ctx, "fixture", OutputEntryRepositoryReconcileLane, body)
	}
	return m.idx.withOutputGenerationSource(ctx, OutputEntryRepositoryReconcileLane, body)
}

// patch rewrites the fixture file name and applies it in the lane's body.
func (m *contractLaneMutation) patch(t *testing.T, name, text string) (string, func() error) {
	t.Helper()
	path := filepath.Join(m.f.root, name)
	writeFile(t, path, text)
	future := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, future, future))
	return path, func() error {
		_, err := m.idx.incrementalPointWatcherPath(m.idx.rootPath, path)
		return err
	}
}
