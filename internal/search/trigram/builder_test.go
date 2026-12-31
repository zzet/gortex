package trigram

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A built index and one filled by Add must stay the same index, also after
// documents change and leave.
func TestBuilderMatchesAdd(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	text := func(n int) []byte {
		out := make([]byte, n)
		for i := range out {
			out[i] = "abcdefg \n\xff"[rng.IntN(10)]
		}
		return out
	}
	added, b := New(), newBuilder()
	for doc := range uint32(40) {
		content := text(rng.IntN(300))
		added.Add(doc, content)
		b.add(doc, content)
	}
	built := b.finish()
	same := func() {
		t.Helper()
		require.Equal(t, added.docs, built.docs)
		require.Equal(t, added.pairs, built.pairs)
		require.Equal(t, added.packedBytes, built.packedBytes)
		require.Equal(t, len(added.post), len(built.post))
		for tg, want := range added.post {
			got := slices.Sorted(slices.Values(built.post[tg]))
			require.Equal(t, slices.Sorted(slices.Values(want)), got)
		}
		for doc, packed := range added.perDoc {
			require.Equal(t, packed, built.perDoc[doc])
		}
	}
	same()
	for range 200 {
		doc := uint32(rng.IntN(45))
		if rng.IntN(3) == 0 {
			added.Remove(doc)
			built.Remove(doc)
			continue
		}
		content := text(rng.IntN(300))
		added.Add(doc, content)
		built.Add(doc, content)
	}
	same()
}

func TestBuilderReadsFilesThatChangedSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.txt")
	want := strings.Repeat("grown ", 1000)
	require.NoError(t, os.WriteFile(path, []byte(want), 0o600))
	b := newBuilder()
	for _, size := range []int64{0, 10, int64(len(want)), 100_000} {
		got, err := b.read(path, size)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
}
