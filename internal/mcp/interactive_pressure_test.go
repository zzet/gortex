package mcp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
)

type pressureDispatchFunc func(context.Context) ([]byte, error)

func (fn pressureDispatchFunc) Dispatch(ctx context.Context, _ *daemon.Session, _ []byte) ([]byte, error) {
	return fn(ctx)
}

func TestUnifiedInteractivePressureSignal(t *testing.T) {
	t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
	pool := daemon.MCPDispatchSnapshot()
	require.GreaterOrEqual(t, pool.Limit-pool.MutationReserve, 3, "fixture requires the ordinary default-capacity dispatch pool")
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := newMutationServer()
		s.mutationReceiptAfterFunc = func(time.Duration, func()) {} // Keep terminal receipts for the assertions.
		sess := &daemon.Session{ID: "pressure-fixture", LogicalSessionID: "pressure-fixture"}
		nextID := 0
		startDispatch := func(ctx context.Context, method, name string, work func(context.Context) error) <-chan error {
			nextID++
			frame := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":{"name":%q,"arguments":{}}}`, nextID, method, name))
			if method == "initialize" {
				frame = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"pressure-fixture","version":"1"}}}`, nextID))
			}
			reply := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{}}`, nextID))
			done := make(chan error, 1)
			go func() {
				_, err := daemon.DispatchMCPFrame(ctx, sess, frame, pressureDispatchFunc(func(ctx context.Context) ([]byte, error) {
					if method == "tools/call" {
						beginMCPToolCall()
						defer endMCPToolCall(nil, name)
					}
					return reply, work(ctx)
				}))
				done <- err
			}()
			return done
		}
		holdDispatch := func(method string) (func(), <-chan error) {
			entered := make(chan struct{})
			release := make(chan struct{})
			open := sync.OnceFunc(func() { close(release) })
			t.Cleanup(open)
			done := startDispatch(t.Context(), method, "get_symbol", func(context.Context) error {
				close(entered)
				<-release
				return nil
			})
			synctest.Wait()
			select {
			case <-entered:
			default:
				t.Fatal("dispatch never reached its granted body")
			}
			return open, done
		}
		expectFast := func(active, draining int) {
			t.Helper()
			fast := daemon.MCPDispatchSnapshot().Lanes[daemon.MCPDispatchFast.String()]
			require.Equal(t, active, fast.InFlight)
			require.Equal(t, draining, fast.Draining)
		}
		expectYield := func(label string, want bool) {
			t.Helper()
			assert.Equal(t, want, s.ContractAnalysisShouldYield(), label)
		}

		expectFast(0, 0)
		expectYield("idle", false)
		releaseFirst, first := holdDispatch("tools/call")
		expectFast(1, 0)
		expectYield("one ordinary grant", false)
		releaseSecond, second := holdDispatch("tools/call")
		expectFast(2, 0)
		expectYield("two ordinary grants", false)
		releaseProtocol, protocol := holdDispatch("initialize")
		expectFast(3, 0)
		expectYield("a protocol grant shares capacity without adding interactive pressure", false)
		releaseProtocol()
		require.NoError(t, <-protocol)

		for _, timeout := range []bool{false, true} {
			ctx, cancel := context.WithCancel(t.Context())
			wantErr := context.Canceled
			if timeout {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				wantErr = context.DeadlineExceeded
			}
			t.Cleanup(cancel)
			entered := make(chan struct{})
			handoff := make(chan struct{})
			retain := sync.OnceFunc(func() { close(handoff) })
			t.Cleanup(retain)
			retained := make(chan func(), 1)
			third := startDispatch(ctx, "tools/call", "get_symbol", func(ctx context.Context) error {
				close(entered)
				select {
				case <-handoff:
				case <-ctx.Done():
					return ctx.Err()
				}
				release := daemon.RetainMCPDispatchCompletion(daemon.WithMCPDispatchCompletionOwner(ctx))
				retained <- release
				<-ctx.Done()
				return ctx.Err()
			})
			synctest.Wait()
			select {
			case <-entered:
			default:
				t.Fatal("third dispatch never reached its granted body")
			}
			expectFast(3, 0)
			expectYield("three ordinary grants", true)
			assert.Zero(t, testing.AllocsPerRun(20, func() { s.ContractAnalysisShouldYield() }), "hot pressure read")
			retain()
			synctest.Wait()
			var release func()
			select {
			case release = <-retained:
				require.NotNil(t, release)
				t.Cleanup(release)
			default:
				t.Fatal("third dispatch never captured its real completion owner")
			}
			expectFast(2, 1)
			if timeout {
				time.Sleep(time.Second) // synctest advances only after the grants are held.
			} else {
				cancel()
			}
			require.ErrorIs(t, <-third, wantErr)
			synctest.Wait()
			expectFast(2, 1)
			expectYield("transport ended while its retained handler is still draining", true)
			release()
			release()
			expectFast(2, 0)
			expectYield("physical completion and duplicate cleanup returned exactly one grant", false)
		}
		releaseFirst()
		require.NoError(t, <-first)
		releaseSecond()
		require.NoError(t, <-second)
		expectFast(0, 0)
		expectYield("all transport work ended", false)

		newTicket := func(path string, generation uint64) (*indexer.MutationTicket, chan indexer.MutationResult, func()) {
			ch := make(chan indexer.MutationResult, 2)
			closeTicket := sync.OnceFunc(func() { close(ch) })
			t.Cleanup(closeTicket)
			return &indexer.MutationTicket{Path: filepath.Join(root, path), Generation: generation, Done: ch}, ch, closeTicket
		}
		recoveryTicket, _, finishRecovery := newTicket(".", 1)
		recovery := s.trackCheckoutRecoveryTicket(&indexer.CheckoutRefreshTicket{
			CheckoutID: "checkout", Incarnation: "fixture", Root: root, Ticket: recoveryTicket,
		}, nil)
		expectYield("root recovery is background", false)
		finishRecovery()
		<-recovery.done

		primaryTicket, primaryDone, finishPrimary := newTicket("primary.go", 2)
		checkoutTicket, _, finishCheckout := newTicket("checkout.go", 3)
		var primary *mutationReceipt
		edit := startDispatch(t.Context(), "tools/call", "edit", func(ctx context.Context) error {
			primary = s.trackMutationTicket(primaryTicket)
			outcome := s.awaitSourceMutations(ctx, sourceMutationAdmission{
				receipt: primary, policy: sourceAckPolicy{owner: s, mode: config.EditAckLocal},
			})
			if outcome.Err != nil || !outcome.Pending || outcome.Receipt != primary.id {
				return errors.New("local ACK did not deliver the already admitted pending receipt")
			}
			return nil
		})
		require.NoError(t, <-edit)
		require.Zero(t, daemon.MCPDispatchSnapshot().Lanes[daemon.MCPDispatchMutating.String()].InFlight)
		expectYield("primary edit receipt survived local ACK", true)

		ackCtx, cancelACK := context.WithTimeout(t.Context(), time.Second)
		t.Cleanup(cancelACK)
		refreshAdmitted := make(chan *mutationReceipt, 1)
		refresh := startDispatch(ackCtx, "tools/call", "edit", func(ctx context.Context) error {
			refreshAdmitted <- s.trackCheckoutRefreshTicket(&indexer.CheckoutRefreshTicket{
				CheckoutID: "checkout", Incarnation: "fixture", Root: root, ContentHash: "fixture", Ticket: checkoutTicket,
			})
			<-ctx.Done() // Model a lost ACK after the real receipt owns publication.
			return ctx.Err()
		})
		synctest.Wait()
		var checkout *mutationReceipt
		select {
		case checkout = <-refreshAdmitted:
		default:
			t.Fatal("checkout edit did not admit its publication receipt")
		}
		time.Sleep(time.Second)
		require.ErrorIs(t, <-refresh, context.DeadlineExceeded)
		synctest.Wait()
		require.Zero(t, daemon.MCPDispatchSnapshot().Lanes[daemon.MCPDispatchMutating.String()].InFlight)
		expectYield("both edit receipts remain after the checkout ACK times out", true)

		primaryDone <- indexer.MutationResult{RequestedGeneration: 2, AppliedGeneration: 2, Reindexed: true}
		primaryDone <- indexer.MutationResult{RequestedGeneration: 2, AppliedGeneration: 99, Reindexed: true}
		finishPrimary()
		<-primary.done
		require.EqualValues(t, 2, primary.outcome(false).AppliedGeneration)
		expectYield("duplicate primary delivery cannot release the pending checkout receipt", true)
		finishCheckout()
		<-checkout.done
		require.ErrorContains(t, checkout.outcome(false).Err, "closed without a result")
		expectYield("the last terminal edit consumer finished", false)

		_, before := s.ContractAnalysisDemand()
		pulseTicket, _, finishPulse := newTicket("pulse.go", 4)
		pulse := s.trackMutationTicket(pulseTicket)
		finishPulse()
		<-pulse.done
		busy, after := s.ContractAnalysisDemand()
		assert.False(t, busy)
		assert.Greater(t, after, before, "a complete edit-receipt pulse between samples still advances demand")
	})
}
