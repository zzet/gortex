package indexer

import (
	"testing"

	"github.com/zzet/gortex/internal/gitstate"
)

// requireTrustedChangeStamps skips a test that pins the content-pinned
// fence's liveness (a build published as its sample while the tree moves on)
// when the checkout's filesystem gives no change stamps the sampler trusts —
// Windows, and any filesystem outside darwin's APFS and linux's
// ext4/xfs/btrfs/tmpfs. There the fence keeps main's full-sample decision
// (build_content_proof.go, residual (d)), which
// TestASaveAfterTheParseWithoutChangeStampsTearsAndPublishesTheSave pins on
// every platform. Any other unconfirmed verdict fails the test: the fixture
// should have been provable.
func requireTrustedChangeStamps(t *testing.T, sampler *gitstate.DirtySampler) {
	t.Helper()
	if !trustedChangeStamps(t, sampler) {
		t.Skipf("%s: the content proof needs trusted change stamps (APFS; ext4, xfs, btrfs or tmpfs), and this checkout keeps the full-sample fence", gitstate.ReadSetNoChangeStamps)
	}
}

// requireTrustedChangeStampsUpFront is requireTrustedChangeStamps asked before
// a test builds its fixture, so a platform without trusted change stamps
// (Windows among them) skips without first paying for a family, a corpus index
// and the coordinator's cycles. The verdict is the filesystem's
// (changeStampsTrusted asks the checkout root's filesystem type), so a probe
// checkout under the same temporary root gets the fixture's own; the test
// still asks again on its fixture's sampler, which is then the check that
// counts.
func requireTrustedChangeStampsUpFront(t *testing.T) {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "change-stamp-probe")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderGit(t, dir, "commit", "--allow-empty", "-m", "probe")
	sampler, err := gitstate.NewDirtySampler(dir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	requireTrustedChangeStamps(t, sampler)
}

// trustedChangeStamps reports whether the checkout's filesystem gives change
// stamps the sampler trusts; any unconfirmed verdict other than the
// platform's fails the test.
func trustedChangeStamps(t *testing.T, sampler *gitstate.DirtySampler) bool {
	t.Helper()
	sample, err := sampler.Sample(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	proof, err := sampler.ConfirmReadSet(t.Context(), sample, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if proof.Reason == gitstate.ReadSetNoChangeStamps {
		return false
	}
	if !proof.Confirmed {
		t.Fatalf("fixture cannot prove its read set: %s", proof.Reason)
	}
	return true
}
