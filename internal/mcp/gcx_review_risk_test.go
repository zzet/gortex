package mcp

import (
	"bytes"
	"errors"
	"io"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/review"
)

func TestReviewRiskEvidenceGCXSections(t *testing.T) {
	risks := []review.FileRisk{
		{File: "app/a.rs", Risk: "CRITICAL", Affected: 42, Symbols: 3, Uncovered: 2,
			RiskDriver:      &review.FileRiskDriver{ID: "app/a.rs::read", Kind: "method", Line: 11, Direct: 10, SecondHop: 12, Affected: 22, TestFileCount: 2, LowerBound: true, Truncated: true},
			UncoveredByKind: map[string]int{"variable": 1, "method": 1}},
		{File: "README.md", Risk: "LOW"},
	}
	for _, tc := range []struct {
		tool    string
		payload map[string]any
		encode  func(map[string]any) ([]byte, error)
	}{
		{"review", reviewPayload(&review.ReviewReport{FileRisk: risks}), encodeReview},
		{"review_pack", reviewPackPayload(reviewEnvelope{FileRisk: risks}), encodeReviewPack},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			payload, err := tc.encode(tc.payload)
			require.NoError(t, err)
			decoder := wire.NewDecoder(bytes.NewReader(payload))
			rows := map[string][]map[string]string{}
			for header, err := decoder.Header(); !errors.Is(err, io.EOF); header, err = decoder.NextSection() {
				require.NoError(t, err)
				section, err := decoder.All()
				require.NoError(t, err)
				rows[header.Tool] = section
				if header.Tool == tc.tool+".file_risk" {
					require.Equal(t, []string{"file", "risk", "findings", "affected", "symbols", "uncovered"}, header.Fields)
				}
			}
			require.Len(t, rows[tc.tool+".file_risk"], 2)
			require.Equal(t, []map[string]string{{"file": "app/a.rs", "id": "app/a.rs::read", "kind": "method", "line": "11", "direct": "10", "second_hop": "12", "affected": "22", "test_file_count": "2", "lower_bound": "true", "truncated": "true"}}, rows[tc.tool+".risk_driver"])
			require.Equal(t, []map[string]string{{"file": "app/a.rs", "kind": "method", "count": "1"}, {"file": "app/a.rs", "kind": "variable", "count": "1"}}, rows[tc.tool+".uncovered_by_kind"])
		})
	}
}
