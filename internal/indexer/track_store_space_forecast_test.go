//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

// writeForecastSource adds files of Go source to dir, each size bytes.
func writeForecastSource(t *testing.T, dir string, files, size int) {
	t.Helper()
	line := "// forecast padding line for the disk headroom test\n"
	body := "package main\n\n" + strings.Repeat(line, size/len(line)+1)
	body = body[:size]
	for i := 0; i < files; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "pad_"+string(rune('a'+i))+".go"), []byte(body), 0o644))
	}
}

func setForecastXDG(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

// Issue #1837: a new index that is forecast to need more space than the
// store's volume has free is refused before it starts, with the typed
// exhaustion error, and leaves nothing behind. With room for it, the same
// repository indexes.
func TestTrackRepoForecastRefusesAnIndexThatWouldExhaustTheVolume(t *testing.T) {
	setForecastXDG(t)
	store := openTrackSpaceTestStore(t, filepath.Join(t.TempDir(), "graph.sqlite"))
	mi := newTrackSpaceTestIndexer(t, store)
	entry := config.RepoEntry{Path: setupRepoDir(t, "large"), Name: "large"}
	// 5 MiB of admitted source, forecast at 320 MiB. With 1.25 GiB free the
	// forecast refuses from (1.25 GiB - 1 GiB reserve) / 64, about 4 MiB of
	// source.
	writeForecastSource(t, entry.Path, 20, 256<<10)

	available := uint64(1)<<30 + uint64(256)<<20
	mi.trackDiskAvail = func(string) (uint64, error) { return available, nil }

	result, err := mi.TrackRepoCtx(t.Context(), entry)
	require.ErrorIs(t, err, ErrTrackStoreSpace, "every exhaustion surface must report the forecast refusal")
	assert.ErrorIs(t, err, ErrTrackStoreSpaceForecast)
	assert.Contains(t, err.Error(), "forecast to need")
	assert.Nil(t, result)
	assert.Nil(t, mi.GetMetadata(entry.Name))
	assert.Nil(t, mi.configMgr.Global().FindRepoByPath(entry.Path))
	assert.Nil(t, store.GetNode("large/main.go::Hello"), "refused before the index wrote anything")

	available = uint64(64) << 30
	result, err = mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.NotNil(t, store.GetNode("large/main.go::Hello"))
}

// The forecast counts only what the index walk would admit: bytes no
// extractor claims do not count toward it.
func TestTrackRepoForecastCountsOnlyAdmittedSource(t *testing.T) {
	setForecastXDG(t)
	store := openTrackSpaceTestStore(t, filepath.Join(t.TempDir(), "graph.sqlite"))
	mi := newTrackSpaceTestIndexer(t, store)
	entry := config.RepoEntry{Path: setupRepoDir(t, "blobs"), Name: "blobs"}
	require.NoError(t, os.WriteFile(filepath.Join(entry.Path, "blob.bin"), make([]byte, 8<<20), 0o644))
	// About 4 MiB of admitted source would be refused at this free space.
	mi.trackDiskAvail = func(string) (uint64, error) { return uint64(1)<<30 + uint64(256)<<20, nil }

	result, err := mi.TrackRepoCtx(t.Context(), entry)
	require.NoError(t, err, "an 8 MiB blob no extractor reads is not forecast source")
	require.NotNil(t, result)
}

// The refusal size: a forecast must reach the minimum, and the forecast plus
// the reserve must exceed what is free.
func TestTrackForecastRefusalSourceBytes(t *testing.T) {
	minimum := (trackForecastMinimum + trackForecastBytesPerSourceByte - 1) / trackForecastBytesPerSourceByte
	assert.Equal(t, minimum, trackForecastRefusalSourceBytes(1), "an almost full volume still needs a forecast above the minimum")
	assert.Equal(t, minimum, trackForecastRefusalSourceBytes(trackForecastReserve))
	free := uint64(64) << 30
	assert.Equal(t, (free-trackForecastReserve)/trackForecastBytesPerSourceByte+1, trackForecastRefusalSourceBytes(free))
	assert.Equal(t, "1.5 GiB", forecastBytes(uint64(3)<<29))
	assert.Equal(t, "512 B", forecastBytes(512))
}
