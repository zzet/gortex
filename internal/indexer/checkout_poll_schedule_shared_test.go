package indexer

import (
	"context"
	"time"
)

func scheduleOnlyCoordinator(checkoutID, root string, poll, quiet time.Duration, cycleDone func()) *CheckoutCoordinator {
	c := &CheckoutCoordinator{
		checkoutID: checkoutID,
		root:       root,
		quiet:      quiet,
		poll:       poll,
		signal:     make(chan struct{}, 1),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
		cyclePreflight: func(context.Context) (CheckoutCycle, bool) {
			return CheckoutCycle{}, true
		},
		cycleDone: func(CheckoutCycle) {
			if cycleDone != nil {
				cycleDone()
			}
		},
	}
	go c.run()
	return c
}
