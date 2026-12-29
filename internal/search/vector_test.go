package search

import (
	"cmp"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVectorBackend_AddAndSearch(t *testing.T) {
	v := NewVector(4)

	v.Add("func-a", []float32{1, 0, 0, 0})
	v.Add("func-b", []float32{0, 1, 0, 0})
	v.Add("func-c", []float32{0.9, 0.1, 0, 0})

	assert.Equal(t, 3, v.Count())

	// Search for vector close to func-a.
	results := v.Search([]float32{1, 0, 0, 0}, 2)
	require.Len(t, results, 2)
	assert.Equal(t, "func-a", results[0], "nearest should be func-a (exact match)")
	assert.Equal(t, "func-c", results[1], "second should be func-c (closest)")
}

func TestVectorBackend_EmptySearch(t *testing.T) {
	v := NewVector(4)
	results := v.Search([]float32{1, 0, 0, 0}, 5)
	assert.Nil(t, results)
}

func TestVectorBackend_Dims(t *testing.T) {
	v := NewVector(384)
	assert.Equal(t, 384, v.Dims())
}

// randomVector returns a vector of dims values around zero.
func randomVector(r *rand.Rand, dims int) []float32 {
	v := make([]float32, dims)
	for i := range v {
		v[i] = float32(r.NormFloat64())
	}
	return v
}

// nearestByScan is the expected answer of a search, worked out the plain way:
// every cosine distance, sorted by distance and then by id.
func nearestByScan(vectors map[string][]float32, query []float32, k int) []string {
	length := func(v []float32) float64 {
		var sum float64
		for _, x := range v {
			sum += float64(x) * float64(x)
		}
		return math.Sqrt(sum)
	}
	distances := make(map[string]float64, len(vectors))
	ids := make([]string, 0, len(vectors))
	for id, v := range vectors {
		var product float64
		for i := range v {
			product += float64(v[i]) * float64(query[i])
		}
		distances[id] = 1 - product/(length(v)*length(query))
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(distances[a], distances[b]), cmp.Compare(a, b))
	})
	return ids[:min(k, len(ids))]
}

func TestVectorBackend_SearchIsExact(t *testing.T) {
	const dims = 19 // not a multiple of four
	r := rand.New(rand.NewPCG(1, 2))
	v := NewVector(dims)
	vectors := map[string][]float32{}
	for _, n := range r.Perm(500) {
		id := fmt.Sprintf("sym-%03d", n)
		vector := randomVector(r, dims)
		if n%10 != 0 && len(vectors) > 0 {
			vectors[id] = vector
		} else {
			// Every tenth id shares one vector, so that the order by id shows.
			vectors[id] = slices.Repeat([]float32{1}, dims)
		}
		v.Add(id, vectors[id])
	}

	queries := [][]float32{slices.Repeat([]float32{1}, dims)}
	for range 20 {
		queries = append(queries, randomVector(r, dims))
	}
	for _, query := range queries {
		for _, k := range []int{1, 7, 40, 500} {
			require.Equal(t, nearestByScan(vectors, query, k), v.Search(query, k), "k=%d", k)
		}
	}
}

func TestVectorBackend_AddReplacesAKnownID(t *testing.T) {
	v := NewVector(2)
	v.Add("a", []float32{1, 0})
	v.Add("b", []float32{1, 1})
	require.Equal(t, []string{"a", "b"}, v.Search([]float32{1, 0}, 2))

	v.Add("a", []float32{0, 1})

	assert.Equal(t, 2, v.Count())
	assert.Equal(t, []string{"b", "a"}, v.Search([]float32{1, 0}, 2))
	assert.Equal(t, []string{"a", "b"}, v.Search([]float32{0, 1}, 2))
}

func TestVectorBackend_UnusableVectorsMatchNothing(t *testing.T) {
	v := NewVector(2)
	v.Add("zero", []float32{0, 0})
	v.Add("nan", []float32{float32(math.NaN()), 1})
	v.Add("inf", []float32{float32(math.Inf(1)), 1})
	v.Add("near", []float32{1, 0})
	v.Add("far", []float32{-1, 0})

	assert.Equal(t, []string{"near", "far"}, v.Search([]float32{1, 0}, 5))
	assert.Empty(t, v.Search([]float32{0, 0}, 5))
	assert.Empty(t, v.Search([]float32{float32(math.NaN()), 0}, 5))
}

func TestVectorBackend_WrongWidth(t *testing.T) {
	v := NewVector(3)
	v.Add("short", []float32{1, 0})
	v.Add("long", []float32{1, 0, 0, 0})
	assert.Equal(t, 0, v.Count())

	v.Add("a", []float32{1, 0, 0})
	assert.Nil(t, v.Search([]float32{1, 0}, 1))
	assert.Nil(t, v.Search([]float32{1, 0, 0, 0}, 1))
	assert.Nil(t, v.Search(nil, 1))
}

func TestVectorBackend_KLargerThanCount(t *testing.T) {
	v := NewVector(2)
	v.Add("b", []float32{0, 1})
	v.Add("a", []float32{1, 0})

	assert.Equal(t, []string{"a", "b"}, v.Search([]float32{1, 0}, 100))
	assert.Equal(t, []string{"a", "b"}, v.Search([]float32{1, 0}, math.MaxInt))
	assert.Nil(t, v.Search([]float32{1, 0}, 0))
}

func TestVectorBackend_SizeBytes(t *testing.T) {
	const dims, count = 64, 100
	v := NewVector(dims)
	assert.Zero(t, v.SizeBytes())

	r := rand.New(rand.NewPCG(3, 4))
	for i := range count {
		v.Add(fmt.Sprintf("sym-%d", i), randomVector(r, dims))
	}

	values := uint64(count * dims * 4)
	assert.Greater(t, v.SizeBytes(), values)
	assert.Less(t, v.SizeBytes(), 3*values)
	v.Close()
	assert.Zero(t, v.SizeBytes())
}

func TestVectorBackend_SearchBesideAdd(t *testing.T) {
	const dims = 8
	v := NewVector(dims)
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(worker), 5))
			for i := range 200 {
				// The workers share ids, so adds also replace.
				v.Add(fmt.Sprintf("sym-%d", i%50), randomVector(r, dims))
				v.Search(randomVector(r, dims), 5)
				v.SizeBytes()
			}
		})
	}
	wg.Wait()

	assert.Equal(t, 50, v.Count())
	assert.Len(t, v.Search(slices.Repeat([]float32{1}, dims), 100), 50)
}

// BenchmarkVectorBackend_Search is one query against 50,000 vectors of 256
// values, asking for the 40 nearest.
func BenchmarkVectorBackend_Search(b *testing.B) {
	const dims, count = 256, 50_000
	r := rand.New(rand.NewPCG(6, 7))
	v := NewVector(dims)
	for i := range count {
		v.Add(fmt.Sprintf("sym-%d", i), randomVector(r, dims))
	}
	query := randomVector(r, dims)

	b.ReportAllocs()
	for b.Loop() {
		v.Search(query, 40)
	}
}
