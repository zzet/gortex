package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// drift, confidence and replay read files nothing writes, or only print
// instructions, so they stay out until something feeds them.
func TestEvalQualityCmd_OffersOnlyTune(t *testing.T) {
	var names []string
	for _, c := range evalQualityCmd.Commands() {
		names = append(names, c.Name())
	}
	require.Equal(t, []string{"tune"}, names)
}
