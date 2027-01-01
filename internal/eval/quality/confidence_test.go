package quality

import (
	"math"
	"testing"
)

func TestConfidenceFromScores_Basic(t *testing.T) {
	scores := []float64{0.95, 0.7, 0.5, 0.3}
	r := ConfidenceFromScores("q", scores)
	if r.Top1 != 0.95 || r.Top2 != 0.7 {
		t.Errorf("top1/top2 = %.2f/%.2f, want 0.95/0.7", r.Top1, r.Top2)
	}
	wantRatio := 0.95 / 0.7
	if math.Abs(r.Ratio12-wantRatio) > 1e-9 {
		t.Errorf("Ratio12 = %.4f, want %.4f", r.Ratio12, wantRatio)
	}
	if r.K != 4 {
		t.Errorf("K = %d, want 4", r.K)
	}
}

func TestConfidenceFromScores_Empty(t *testing.T) {
	r := ConfidenceFromScores("q", nil)
	if r.K != 0 || r.Top1 != 0 || r.Top2 != 0 {
		t.Errorf("empty input should yield zero record, got %+v", r)
	}
}

func TestConfidenceFromScores_SingleScore(t *testing.T) {
	r := ConfidenceFromScores("q", []float64{0.5})
	if r.Top1 != 0.5 || r.Top2 != 0 || r.Ratio12 != 0 {
		t.Errorf("single-score = %+v, want top1=0.5 others=0", r)
	}
}
