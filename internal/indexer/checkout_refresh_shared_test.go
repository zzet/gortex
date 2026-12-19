package indexer

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func queueCheckoutSourceEdit(t *testing.T, f *coordinatorFixture, l *CheckoutLifecycle, text string) *CheckoutRefreshTicket {
	t.Helper()
	m, err := l.BeginCheckoutMutation(context.Background(), f.checkoutID, f.worktree, f.route().RouteEpoch)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	builderWriteFile(t, f.worktree, "helper.go", text)
	ticket, err := m.EnqueueRefresh(context.Background(), filepath.Join(f.worktree, "helper.go"))
	if err != nil {
		t.Fatal(err)
	}
	return ticket
}

func assertCheckoutRefreshPending(t testing.TB, ticket *CheckoutRefreshTicket) {
	t.Helper()
	select {
	case result := <-ticket.Ticket.Done:
		t.Fatalf("ticket completed before requested publication: %+v", result)
	default:
	}
}

func awaitCheckoutRefresh(t testing.TB, ticket *CheckoutRefreshTicket) MutationResult {
	t.Helper()
	select {
	case result, ok := <-ticket.Ticket.Done:
		if !ok {
			t.Fatal("ticket closed without a result")
		}
		return result
	case <-time.After(10 * time.Second):
		t.Fatal("refresh ticket never completed")
		return MutationResult{}
	}
}
