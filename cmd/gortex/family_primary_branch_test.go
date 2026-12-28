package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/textsafe"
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
	mainFolderCheckout = `{"checkout_id":"cm","admin_name":"@main","root_path":"/r/repo",
		"state":"checkout_ready","effective_mode":"automatic","head_ref":"refs/heads/main"}`
	automaticOtherCheckout = `{"checkout_id":"co","admin_name":"feature-y","root_path":"/r/feature-y",
		"state":"checkout_ready","effective_mode":"automatic","head_ref":"refs/heads/feature-y"}`
)

// The families listing flags an automatically chosen primary that is not on
// the default branch and names the commands that move it: set-primary alone
// when the default-branch checkout has a graph, else the track that gives it
// one first. A linked worktree needs --as-worktree there, because a plain track
// of it is a no-op. A bare repository's own directory is never named. An
// explicit set-primary choice (nonzero epoch), a primary on the default branch
// and a repository with one checkout draw no warning.
func TestRenderFamiliesWarnsWhenThePrimaryIsOffTheDefaultBranch(t *testing.T) {
	const spaced = "/r/my repo/main"
	bareRoot := filepath.Join(t.TempDir(), "repo.git")
	out, err := exec.Command("git", "init", "-q", "--bare", bareRoot).CombinedOutput()
	require.NoError(t, err, "%s", out)
	bareCheckout := `{"checkout_id":"cb","admin_name":"@main","root_path":` + strconv.Quote(filepath.ToSlash(bareRoot)) + `,
		"state":"checkout_ready","effective_mode":"automatic","head_ref":"refs/heads/main"}`

	for _, tc := range []struct {
		name    string
		payload string
		want    []string
		not     []string
	}{
		{
			name:    "default branch tracked later",
			payload: offDefaultFamily(0, featureCheckout+","+dedicatedMainCheckout),
			want: []string{
				"warning: primary feature-x is on branch feature-x, not the default branch main",
				"to serve them from main, preview `gortex repos set-primary /r/main` and rerun it with --confirm",
			},
			not: []string{"gortex track"},
		},
		{
			name:    "default branch only observed",
			payload: offDefaultFamily(0, featureCheckout+","+automaticMainCheckout),
			want: []string{"warning: primary feature-x", "to serve them from main, run `gortex track --as-worktree --wait /r/main`, " +
				"preview `gortex repos set-primary /r/main` and rerun it with --confirm"},
		},
		{
			name:    "main folder on the default branch only observed",
			payload: offDefaultFamily(0, featureCheckout+","+mainFolderCheckout),
			want: []string{"to serve them from main, run `gortex track --wait /r/repo`, " +
				"preview `gortex repos set-primary /r/repo` and rerun it with --confirm"},
			not: []string{"--as-worktree"},
		},
		{
			name:    "main folder before a linked worktree",
			payload: offDefaultFamily(0, automaticMainCheckout+","+mainFolderCheckout),
			want:    []string{"`gortex repos set-primary /r/repo`"},
		},
		{
			name:    "checkout with a graph before all others",
			payload: offDefaultFamily(0, automaticMainCheckout+","+mainFolderCheckout+","+strings.Replace(dedicatedMainCheckout, "/r/main", "/r/graph", 1)),
			want:    []string{"to serve them from main, preview `gortex repos set-primary /r/graph`"},
			not:     []string{"gortex track"},
		},
		{
			name:    "path with a space",
			payload: offDefaultFamily(0, featureCheckout+","+strings.Replace(automaticMainCheckout, "/r/main", spaced, 1)),
			want: []string{"`gortex track --as-worktree --wait " + textsafe.ShellArg(spaced, "") + "`",
				"`gortex repos set-primary " + textsafe.ShellArg(spaced, "") + "`"},
			not: []string{" " + spaced},
		},
		{
			name:    "bare repository with a worktree on the default branch",
			payload: offDefaultFamily(0, bareCheckout+","+featureCheckout+","+automaticMainCheckout),
			want:    []string{"run `gortex track --as-worktree --wait /r/main`", "`gortex repos set-primary /r/main`"},
		},
		{
			name:    "bare repository without a worktree on the default branch",
			payload: offDefaultFamily(0, bareCheckout+","+featureCheckout),
			want:    []string{"no checkout is on main", "`gortex repos set-primary <path>`"},
		},
		{
			name:    "no default-branch checkout",
			payload: offDefaultFamily(0, featureCheckout+","+automaticOtherCheckout),
			want: []string{"warning: primary feature-x", "; no checkout is on main; to serve them from main, add a worktree for main, " +
				"run `gortex track --as-worktree --wait <path>`, preview `gortex repos set-primary <path>` and rerun it with --confirm"},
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
			warning := ""
			for _, line := range strings.Split(buf.String(), "\n") {
				if strings.Contains(line, "warning:") {
					warning = line
				}
			}
			if len(tc.want) == 0 {
				assert.Empty(t, warning)
				return
			}
			for _, want := range tc.want {
				assert.Contains(t, warning, want)
			}
			for _, not := range append(tc.not, filepath.ToSlash(bareRoot)) {
				assert.NotContains(t, warning, not)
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
