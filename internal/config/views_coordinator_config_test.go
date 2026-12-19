package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The coordinator keys load from the daemon config's views block and are
// known keys there.
func TestViewsCoordinatorKeysLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".gortex.yaml")
	require.NoError(t, os.WriteFile(path, []byte("views:\n  max_live_coordinators: 4\n  coordinator_memory_budget: 2147483648\n  coordinator_parking: off\n"), 0o644))
	assert.Empty(t, UnknownWorkspaceKeys(path))
	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, 4, cfg.Views.MaxLiveCoordinators)
	assert.Equal(t, int64(2147483648), cfg.Views.CoordinatorMemoryBudget)
	enabled, recognized := cfg.Views.CoordinatorParkingSetting()
	assert.False(t, enabled)
	assert.True(t, recognized)

	enabled, recognized = Default().Views.CoordinatorParkingSetting()
	assert.True(t, enabled, "parking ships on")
	assert.True(t, recognized)
}

func TestCoordinatorParkingSetting(t *testing.T) {
	cases := map[string]struct{ enabled, recognized bool }{
		"":      {true, true},
		"on":    {true, true},
		" ON ":  {true, true},
		"true":  {true, true},
		"1":     {true, true},
		"off":   {false, true},
		"Off":   {false, true},
		"false": {false, true},
		"no":    {false, true},
		"0":     {false, true},
		"maybe": {true, false},
	}
	for value, want := range cases {
		enabled, recognized := ViewsConfig{CoordinatorParking: value}.CoordinatorParkingSetting()
		assert.Equal(t, want.enabled, enabled, "%q", value)
		assert.Equal(t, want.recognized, recognized, "%q", value)
	}
}

// A YAML boolean reaches the string field through the loader's weak typing.
func TestCoordinatorParkingAcceptsAYAMLBoolean(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".gortex.yaml")
	require.NoError(t, os.WriteFile(path, []byte("views:\n  coordinator_parking: false\n"), 0o644))
	cfg, err := Load(path)
	require.NoError(t, err)
	enabled, recognized := cfg.Views.CoordinatorParkingSetting()
	assert.False(t, enabled)
	assert.True(t, recognized)
}
