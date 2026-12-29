package rustparams

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReturnBoolEvidence(t *testing.T) {
	for _, tc := range []struct {
		sig                            string
		async                          bool
		boolEv, awaited, neg, awaitNeg BoolEvidence
	}{
		{"fn f() -> bool", false, BoolEvidenceYes, BoolEvidenceNo, BoolEvidenceYes, BoolEvidenceNo},
		{"async fn f() -> bool", true, BoolEvidenceYes, BoolEvidenceNo, BoolEvidenceYes, BoolEvidenceNo},
		{"fn f() -> &bool", false, BoolEvidenceNo, BoolEvidenceNo, BoolEvidenceYes, BoolEvidenceNo},
		{"fn f() -> &'static bool", false, BoolEvidenceNo, BoolEvidenceNo, BoolEvidenceYes, BoolEvidenceNo},
		{"fn f() -> &mut bool", false, BoolEvidenceNo, BoolEvidenceNo, BoolEvidenceUnknown, BoolEvidenceNo},
		{"fn f() -> &&bool", false, BoolEvidenceNo, BoolEvidenceNo, BoolEvidenceUnknown, BoolEvidenceNo},
		{"fn f() -> &i32", false, BoolEvidenceNo, BoolEvidenceNo, BoolEvidenceNo, BoolEvidenceNo},
		{"fn f() -> &Flag", false, BoolEvidenceNo, BoolEvidenceUnknown, BoolEvidenceUnknown, BoolEvidenceUnknown},
		{"fn f() -> !", false, BoolEvidenceYes, BoolEvidenceYes, BoolEvidenceYes, BoolEvidenceYes},
		{"fn f() -> Result<bool, String>", false, BoolEvidenceNo, BoolEvidenceNo, BoolEvidenceNo, BoolEvidenceNo},
		{"fn f() -> Flag", false, BoolEvidenceUnknown, BoolEvidenceUnknown, BoolEvidenceUnknown, BoolEvidenceUnknown},
		{"fn f() -> impl Future<Output = bool>", false, BoolEvidenceUnknown, BoolEvidenceYes, BoolEvidenceUnknown, BoolEvidenceYes},
		{"fn f() -> impl Future<Output = &'static bool>", false, BoolEvidenceUnknown, BoolEvidenceNo, BoolEvidenceUnknown, BoolEvidenceYes},
	} {
		t.Run(tc.sig, func(t *testing.T) {
			shape, ok := Parse(tc.sig, false)
			require.True(t, ok, tc.sig)
			require.Equal(t, tc.async, shape.Return.Async, tc.sig)
			require.Equal(t, tc.boolEv, shape.Return.Bool, tc.sig)
			require.Equal(t, tc.awaited, shape.Return.AwaitedBool, tc.sig)
			require.Equal(t, tc.neg, shape.Return.NegatedBool, tc.sig)
			require.Equal(t, tc.awaitNeg, shape.Return.AwaitedNegatedBool, tc.sig)
		})
	}
}
