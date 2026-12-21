package mcp

import (
	"strings"
	"testing"

	wire "github.com/gortexhq/gcx-go"
	"github.com/stretchr/testify/require"
)

// gcxSections decodes every section of a GCX payload into (header, rows).
func gcxSections(t *testing.T, payload string) []struct {
	Header wire.Header
	Rows   []map[string]string
} {
	t.Helper()
	dec := wire.NewDecoder(strings.NewReader(payload))
	var out []struct {
		Header wire.Header
		Rows   []map[string]string
	}
	h, err := dec.Header()
	require.NoError(t, err, "GCX payload must decode")
	for {
		rows, err := dec.All()
		require.NoError(t, err)
		out = append(out, struct {
			Header wire.Header
			Rows   []map[string]string
		}{h, rows})
		next, err := dec.NextSection()
		if err != nil {
			break
		}
		h = next
	}
	return out
}
