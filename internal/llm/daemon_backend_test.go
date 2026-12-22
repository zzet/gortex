package llm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseGetCallersPayloadUsesResolvedSeedID(t *testing.T) {
	payload := []byte(`{
		"seed_id":"repo/pkg/target.go::Target",
		"nodes":[
			{"id":"repo/pkg/target.go::Target","file_path":"repo/pkg/target.go"},
			{"id":"repo/use.go::Use","file_path":"repo/use.go"}
		],
		"edges":[{"from":"repo/use.go::Use","to":"repo/pkg/target.go::Target","kind":"calls"}]
	}`)
	callers, err := parseGetCallersPayload(payload, "Target")
	require.NoError(t, err)
	require.Len(t, callers, 1)
	assert.Equal(t, "repo/use.go::Use", callers[0].ID)
	assert.Equal(t, "repo/use.go", callers[0].File)
}

func TestParseGetCallersPayloadLegacyFallsBackToRequestedID(t *testing.T) {
	payload := []byte(`{
		"nodes":[
			{"id":"repo/pkg/target.go::Target","file_path":"repo/pkg/target.go"},
			{"id":"repo/use.go::Use","file_path":"repo/use.go"}
		],
		"edges":[{"from":"repo/use.go::Use","to":"repo/pkg/target.go::Target","kind":"calls"}]
	}`)
	callers, err := parseGetCallersPayload(payload, "repo/pkg/target.go::Target")
	require.NoError(t, err)
	require.Len(t, callers, 1)
	assert.Equal(t, "repo/use.go::Use", callers[0].ID)
}
