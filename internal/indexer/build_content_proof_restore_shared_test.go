package indexer

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/gitstate"
)

// sampleOf takes repoDir's sample through a sampler of its own.
func sampleOf(t *testing.T, repoDir string) (*gitstate.DirtySampler, gitstate.DirtySnapshot) {
	t.Helper()
	sampler, err := gitstate.NewDirtySampler(repoDir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	before, err := sampler.Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return sampler, before
}

// sampleStampsTrusted reports whether the checkout's filesystem gives the
// change stamps the fence proves unrecorded reads by.
func sampleStampsTrusted(t *testing.T, sampler *gitstate.DirtySampler, before gitstate.DirtySnapshot) bool {
	t.Helper()
	_, proven, err := sampler.ConfirmReadSetSettled(context.Background(), before, nil, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	return proven
}
