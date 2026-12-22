package indexer

import (
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func dedicatedDrainOwner() store_sqlite.DedicatedBaseOwner {
	return store_sqlite.DedicatedBaseOwner{CheckoutID: "owner", Incarnation: "incarnation"}
}

func awaitDedicatedDrain(t testing.TB, drained <-chan struct{}) {
	t.Helper()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime drain did not complete")
	}
}
