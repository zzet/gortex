package indexer

import (
	"testing"
	"time"

	"github.com/zzet/gortex/internal/search/trigram"
)

// searcherCoordinator registers a bare coordinator holding a built index
// last used `ago` before the lifecycle's clock.
func (tl *capTestLifecycle) searcherCoordinator(t *testing.T, id string, ago time.Duration) *CheckoutCoordinator {
	t.Helper()
	c := tl.add(id, ago)
	c.textIndex = trigram.Build(t.TempDir(), nil)
	c.textKey = "key"
	c.textLive.Store(true)
	c.noteTextUse(tl.clockNow.Add(-ago))
	return c
}
