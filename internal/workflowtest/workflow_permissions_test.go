package workflowtest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Every workflow starts from a read-only GITHUB_TOKEN. A job that needs a
// write scope asks for it in its own permissions block, so a new job never
// inherits write access it does not use.
func TestWorkflowsDeclareReadOnlyTopLevelPermissions(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yml"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var workflow struct {
				Permissions yaml.Node `yaml:"permissions"`
			}
			require.NoError(t, yaml.Unmarshal(data, &workflow))
			switch workflow.Permissions.Kind {
			case yaml.ScalarNode:
				require.Equal(t, "read-all", workflow.Permissions.Value)
			case yaml.MappingNode:
				var scopes map[string]string
				require.NoError(t, workflow.Permissions.Decode(&scopes))
				for scope, level := range scopes {
					require.Contains(t, []string{"read", "none"}, level, "top-level %s: %s", scope, level)
				}
			default:
				t.Fatal("no top-level permissions block; the token would get the repository default")
			}
		})
	}
}
