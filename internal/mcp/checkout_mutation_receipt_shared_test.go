package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/indexer"
)

type receiptCheckoutMutation struct {
	ticket            *indexer.CheckoutRefreshTicket
	enqueueErr        error
	enqueueContextErr error
	enqueuedPath      string
}

func (m *receiptCheckoutMutation) Prepare(context.Context) error { return nil }
func (m *receiptCheckoutMutation) Refresh(context.Context) (indexer.CheckoutCycle, error) {
	panic("queued checkout mutations must not reconcile while holding the request lease")
}
func (m *receiptCheckoutMutation) Identity() (string, string) {
	return m.ticket.CheckoutID, m.ticket.Incarnation
}
func (m *receiptCheckoutMutation) EnqueueRefresh(ctx context.Context, path string) (*indexer.CheckoutRefreshTicket, error) {
	m.enqueueContextErr = ctx.Err()
	m.enqueuedPath = path
	return m.ticket, m.enqueueErr
}

func newReceiptCheckoutMutation(t *testing.T) (*receiptCheckoutMutation, chan indexer.MutationResult, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "edit.go")
	if err := os.WriteFile(path, []byte("package fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan indexer.MutationResult, 1)
	t.Cleanup(func() { close(done) })
	return &receiptCheckoutMutation{ticket: &indexer.CheckoutRefreshTicket{
		CheckoutID: "checkout-1", Incarnation: "incarnation-1", Root: root, RepoPrefix: "fixture",
		Ticket: &indexer.MutationTicket{Path: path, Generation: 7, Done: done},
	}}, done, path
}

func waitCheckoutReceipt(t *testing.T, s *Server, id string) *mutationReceipt {
	t.Helper()
	value, ok := s.mutationReceipts.Load(id)
	if !ok {
		t.Fatalf("missing freshness receipt %q", id)
	}
	receipt := value.(*mutationReceipt)
	select {
	case <-receipt.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("freshness receipt %q did not complete", id)
	}
	return receipt
}
