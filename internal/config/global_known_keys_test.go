package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnknownGlobalKeys_EditAndAgents checks that the honoured top-level
// edit: and agents: blocks are not reported as unrecognised (#2313).
func TestUnknownGlobalKeys_EditAndAgents(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`edit:
    ack: local
agents:
    auto_refresh: false
`), 0o644))

	assert.Empty(t, UnknownGlobalKeys(cfgPath))
}

// TestKnownGlobalTopLevelKeysMatchGlobalConfig keeps knownGlobalTopLevelKeys
// in step with the yaml tags on GlobalConfig, so a new top-level block is not
// warned about as unrecognised while LoadGlobal honours it.
func TestKnownGlobalTopLevelKeysMatchGlobalConfig(t *testing.T) {
	typ := reflect.TypeFor[GlobalConfig]()
	for i := range typ.NumField() {
		field := typ.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if name == "" || name == "-" {
			continue
		}

		assert.Truef(t, knownGlobalTopLevelKeys[name],
			"GlobalConfig.%s has yaml key %q, which knownGlobalTopLevelKeys does not list", field.Name, name)
	}
}
