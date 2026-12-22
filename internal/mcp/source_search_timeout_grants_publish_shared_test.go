package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graphview"
)

func sourceGrantView(repo string) *requestView {
	return &requestView{
		rider:                 graphview.NewViewRider(graphview.Selector{Kind: graphview.SelectorAuto}),
		selectedAutomatically: true, sourceScope: "text", viewRoot: repo,
	}
}

func configureTimeoutGrants(t *testing.T, server *Server, repo string, bodies ...string) {
	t.Helper()
	dir := t.TempDir()
	grants := make([]config.FileGrant, 0, len(bodies))
	for i, body := range bodies {
		path := filepath.Join(dir, "note-"+string(rune('0'+i))+".md")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		grant, err := config.InspectFileGrant(path)
		require.NoError(t, err)
		grants = append(grants, grant)
	}
	configureTestFileGrants(t, server, repo, "notes", grants)
}
