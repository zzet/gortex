package indexer

import (
	"context"
	"time"
)

// Dispatch checks are advisory cancellation, not publication authorization.
// Throttle dispatch checks on all platforms: without usable HEAD metadata,
// each check launches Git. Phase boundaries and publication remain unthrottled.
func rateLimitedDispatchCheck(check func(context.Context) error, now func() time.Time) func(context.Context) error {
	if check == nil {
		return nil
	}
	var next time.Time
	return func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		at := now()
		if at.Before(next) {
			return nil
		}
		if err := check(ctx); err != nil {
			return err
		}
		next = now().Add(time.Second)
		return nil
	}
}
