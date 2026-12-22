//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRepoNotTrackedError(t *testing.T) {
	const cwd = "/work/missing"
	err := RepoNotTrackedError(cwd)

	assert.Equal(t, ErrCodeRepoNotTracked, err.ErrorCode)
	assert.Equal(t, cwd, err.Data["path"])
	assert.Contains(t, err.Message, "repository not tracked: "+cwd)
	assert.Contains(t, err.Message, "gortex repos")
	assert.Contains(t, err.Data["suggestion"], "gortex track "+cwd)
}
