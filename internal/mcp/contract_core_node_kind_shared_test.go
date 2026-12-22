package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func installContractCoreKindTestRuntime(t *testing.T, srv *Server) {
	t.Helper()
	// An ordinary core request never schedules or waits on contract work.
	installForbiddenContractRuntime(t, srv)
	require.NotNil(t, srv.contractAnalysisRuntime)
}
