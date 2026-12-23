package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/pathkey"
)

// offDefaultFamily is a family whose primary was chosen automatically on a
// feature branch while the default branch is main. checkouts and epoch vary
// per case.
func offDefaultFamily(epoch int64, checkouts string) string {
	return `{"families":[{
		"family_id":"family-1","common_dir":"/r/.bare","state":"family_ready",
		"primary_epoch":` + jsonInt(epoch) + `,"primary_graph_id":"graph-f","primary_repo_prefix":"feature-x",
		"default_branch":"main","primary_branch":"feature-x","primary_off_default_branch":true,
		"graphs":[{"graph_id":"graph-f","repo_prefix":"feature-x","is_primary":true,"state":"graph_ready","served":true}],
		"checkouts":[` + checkouts + `]}]}`
}

func jsonInt(v int64) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

const (
	featureCheckout = `{"checkout_id":"cf","admin_name":"feature-x","root_path":"/r/feature-x",
		"state":"checkout_ready","effective_mode":"dedicated","head_ref":"refs/heads/feature-x","graph_id":"graph-f"}`
	dedicatedMainCheckout = `{"checkout_id":"cm","admin_name":"main","root_path":"/r/main",
		"state":"checkout_ready","effective_mode":"dedicated","head_ref":"refs/heads/main","graph_id":"graph-m"}`
	automaticMainCheckout = `{"checkout_id":"cm","admin_name":"main","root_path":"/r/main",
		"state":"checkout_ready","effective_mode":"automatic","head_ref":"refs/heads/main"}`
	automaticOtherCheckout = `{"checkout_id":"co","admin_name":"feature-y","root_path":"/r/feature-y",
		"state":"checkout_ready","effective_mode":"automatic","head_ref":"refs/heads/feature-y"}`
)

// The families listing flags an automatically chosen primary that is not on
// the default branch and names the set-primary command that moves it — the
// default-branch corpus when one is tracked, else the checkout to track
// first. An explicit set-primary choice (nonzero epoch), a primary on the
// default branch and a repository with one checkout draw no warning.
func TestRenderFamiliesWarnsWhenThePrimaryIsOffTheDefaultBranch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		want    []string
	}{
		{
			name:    "default branch tracked later",
			payload: offDefaultFamily(0, featureCheckout+","+dedicatedMainCheckout),
			want: []string{
				"warning: primary feature-x is on branch feature-x, not the default branch main",
				"`gortex repos set-primary /r/main`", "--confirm",
			},
		},
		{
			name:    "default branch only observed",
			payload: offDefaultFamily(0, featureCheckout+","+automaticMainCheckout),
			want:    []string{"warning: primary feature-x", "track /r/main", "`gortex repos set-primary /r/main`"},
		},
		{
			name:    "no default-branch checkout",
			payload: offDefaultFamily(0, featureCheckout+","+automaticOtherCheckout),
			want:    []string{"warning: primary feature-x", "`gortex repos set-primary <path>`"},
		},
		{
			name:    "a single checkout",
			payload: offDefaultFamily(0, featureCheckout),
		},
		{
			name:    "explicit set-primary",
			payload: offDefaultFamily(1, featureCheckout+","+dedicatedMainCheckout),
		},
		{
			name: "primary on the default branch",
			payload: `{"families":[{"family_id":"family-1","common_dir":"/r/.git","state":"family_ready",
				"primary_graph_id":"graph-m","primary_repo_prefix":"main","default_branch":"main","primary_branch":"main",
				"checkouts":[` + dedicatedMainCheckout + `]}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload familiesPayload
			require.NoError(t, json.Unmarshal([]byte(tc.payload), &payload))
			var buf bytes.Buffer
			renderFamilies(&buf, payload)
			out := buf.String()
			if len(tc.want) == 0 {
				assert.NotContains(t, out, "warning:")
				return
			}
			for _, want := range tc.want {
				assert.Contains(t, out, want)
			}
		})
	}
}

// A track that leaves the family's primary off the default branch says so
// and points to set-primary, reading the family the daemon now holds for the
// tracked path. The track itself still succeeds.
func TestRunTrackWarnsWhenTheFamilyPrimaryIsOffTheDefaultBranch(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GORTEX_DAEMON_SOCKET", filepath.Join(t.TempDir(), "absent.sock"))
	root := pathkey.CanonicalExistingRoot(t.TempDir())

	oldName, oldWait, oldAs := trackName, trackWait, trackAsWorktree
	oldEnsure, oldNotify, oldOverview := trackEnsureDaemonReadyFn, trackNotifyDaemonTrackFn, trackFamilyOverviewFn
	t.Cleanup(func() {
		trackName, trackWait, trackAsWorktree = oldName, oldWait, oldAs
		trackEnsureDaemonReadyFn, trackNotifyDaemonTrackFn, trackFamilyOverviewFn = oldEnsure, oldNotify, oldOverview
	})
	trackName, trackWait, trackAsWorktree = "", false, false
	trackEnsureDaemonReadyFn = func(bool) daemonDecision { return daemonReady }
	trackNotifyDaemonTrackFn = func(string, string, time.Time) error { return nil }
	var asked string
	trackFamilyOverviewFn = func(path string) (json.RawMessage, error) {
		asked = path
		return json.RawMessage(offDefaultFamily(0, featureCheckout+","+dedicatedMainCheckout)), nil
	}

	cmd := &cobra.Command{}
	stderr := &bytes.Buffer{}
	cmd.SetErr(stderr)
	require.NoError(t, runTrack(cmd, []string{root}))

	assert.Equal(t, root, asked, "the warning reads the tracked path's family")
	assert.Contains(t, stderr.String(), "[gortex] warning: primary feature-x is on branch feature-x, not the default branch main")
	assert.Contains(t, stderr.String(), "`gortex repos set-primary /r/main`")
}
