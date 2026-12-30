package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// No command under `eval quality` ever had data to show, so the group
// stays out until something feeds it.
func TestEvalCmd_HasNoQualityGroup(t *testing.T) {
	for _, c := range evalCmd.Commands() {
		require.NotEqual(t, "quality", c.Name())
	}
}
