// Package quality provides measurement helpers for the retrieval
// pipeline: the confidence of one search call, and weight-tuning
// analysis. Both work only on what the caller passes in; neither
// reads or writes files.
package quality

import (
	"math"
	"sort"
	"time"
)

// ConfidenceRecord captures the candidate-score distribution for
// one search call. The distribution shape (top-1 vs top-2 gap,
// std-dev, ratio) tells you how confident the ranker was — a sharp
// top-1 with a long tail is a high-confidence answer; a flat
// distribution is the ranker shrugging.
type ConfidenceRecord struct {
	TS      time.Time `json:"ts"`
	Query   string    `json:"query"`
	Top1    float64   `json:"top1"`
	Top2    float64   `json:"top2,omitempty"`
	Mean    float64   `json:"mean"`
	StdDev  float64   `json:"std_dev"`
	Ratio12 float64   `json:"ratio_top1_top2,omitempty"` // top1 / top2; >>1 = confident
	K       int       `json:"k"`                         // number of scored candidates
}

// ConfidenceFromScores derives a ConfidenceRecord from a slice of
// per-candidate scores. Negative / zero K returns a zero record so
// the caller can opt out by passing an empty slice.
func ConfidenceFromScores(query string, scores []float64) ConfidenceRecord {
	r := ConfidenceRecord{
		TS:    time.Now().UTC(),
		Query: query,
		K:     len(scores),
	}
	if len(scores) == 0 {
		return r
	}
	sorted := make([]float64, len(scores))
	copy(sorted, scores)
	sort.Sort(sort.Reverse(sort.Float64Slice(sorted)))
	r.Top1 = sorted[0]
	if len(sorted) > 1 {
		r.Top2 = sorted[1]
		if r.Top2 != 0 {
			r.Ratio12 = r.Top1 / r.Top2
		}
	}
	var sum float64
	for _, v := range scores {
		sum += v
	}
	r.Mean = sum / float64(len(scores))
	var ss float64
	for _, v := range scores {
		ss += (v - r.Mean) * (v - r.Mean)
	}
	r.StdDev = math.Sqrt(ss / float64(len(scores)))
	return r
}
