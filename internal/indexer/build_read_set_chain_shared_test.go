package indexer

import (
	"context"
	"testing"
)

func coordinatorReadSetCapability(t *testing.T, c *CheckoutCoordinator) bool {
	t.Helper()
	sample, err := c.sampler.Sample(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	proof, err := c.sampler.ConfirmReadSet(context.Background(), sample, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !proof.Confirmed && proof.Reason != "the checkout's filesystem gives no change stamps" {
		t.Fatalf("fixture cannot establish read-set capability: %+v", proof)
	}
	return proof.Confirmed
}
