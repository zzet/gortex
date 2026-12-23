//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

type callersRetirementCarryStore struct {
	*store_sqlite.Store
	afterRead func(context.Context) bool
}

func (s *callersRetirementCarryStore) LayerContractFileNodesContext(ctx context.Context, repo string, paths []string) (map[string][]*graph.Node, error) {
	rows, err := s.Store.LayerContractFileNodesContext(ctx, repo, paths)
	if err == nil && !s.afterRead(ctx) {
		return nil, context.Canceled
	}
	return rows, err
}

// A pending file can lose its owner while a read is binding it, whatever the
// cause: the store caught up, with or without a file event since the edit, or
// another edit came first. The read serves nothing from that attempt and
// starts over while the caller's own wait lasts.
func TestRegisteredFreshCallersRetirementDuringProjectionBind(t *testing.T) {
	for _, legacy := range []string{"get_callers", "get_call_chain"} {
		for _, surface := range []string{"raw", "facade"} {
			for _, scenario := range []string{
				"canonical_retirement", "read_built_retirement", "suspect_retirement", "physical_peer", "changed_bytes", "source_event", "read_cow",
				"selection_canonical_retirement", "selection_read_built_retirement", "selection_suspect_retirement", "selection_physical_peer", "selection_event_then_retirement",
				"selection_repeated_edits",
			} {
				t.Run(legacy+"/"+surface+"/"+scenario, func(t *testing.T) {
					transition, atSelection := strings.CutPrefix(scenario, "selection_")
					selectedProjectionRegistry(t)
					if transition == "read_built_retirement" {
						t.Setenv("GORTEX_SEARCH_REFUSAL_EVIDENCE", "0")
					} else {
						t.Setenv("GORTEX_SEARCH_REFUSAL_EVIDENCE", "1")
					}
					s, store, path := canonicalPromotionReadFixture(t)
					before, err := os.ReadFile(path)
					require.NoError(t, err)
					before = append(before, []byte("\nfunc Caller() int { return Target() }\n")...)
					require.NoError(t, os.WriteFile(path, before, 0600))
					require.NoError(t, s.indexer.IndexFile(path))
					oldCaller := store.GetNode("main.go::Caller")
					require.NotNil(t, oldCaller)
					_, _, entry, raw := acknowledgedCanonicalFileOnFixture(t, s, path)
					if transition == "read_built_retirement" {
						sourceSeq := entry.sourceCommitSeq
						pendingFileProjections.markSuspect(path)
						entry, err = s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
						require.NoError(t, err)
						require.NotNil(t, entry)
						require.Zero(t, entry.commitSeq)
						require.Positive(t, sourceSeq)
						require.Equal(t, sourceSeq, entry.sourceCommitSeq)
						require.True(t, entry.readVersionChecked)
					}
					callerOffset := strings.Index(string(raw), "func Caller()")
					require.NotEqual(t, -1, callerOffset)
					callerLine := strings.Count(string(raw[:callerOffset]), "\n") + 1
					require.Less(t, oldCaller.StartLine, callerLine)
					retirement := s.canonicalProjectionRetirement(path)
					require.NotNil(t, retirement)

					const session = "fresh-callers-bind-retirement"
					require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
					t.Cleanup(func() { s.DisconnectSession(session) })
					base := s.WithClientSession(WithSessionID(t.Context(), session), session)
					s.NoteSessionToolPolicy(session, "all", "defer")
					if surface == "facade" {
						s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
					}
					require.NotNil(t, s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"callers-bind-retirement","version":"1"}}}`)))

					var onOwner func(func()) bool
					var allowance *projectedSourceAllowance
					var deadline time.Time
					moves, wanted := 0, 1
					if transition == "repeated_edits" {
						wanted = 3
					}
					moveOwner := func(ctx context.Context, selected *projectionEntry) bool {
						return onOwner(func() {
							if moves == wanted {
								require.NotNil(t, liveEntry(pendingFileProjections, path), "a new attempt must not carry the removed projection")
								return
							}
							moves++
							require.Same(t, entry, selected)
							allowance, _ = ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
							require.NotNil(t, allowance)
							require.True(t, allowance.afterFreshness)
							window := ctx.Value(projectedSourceDeadlineKey{}).(time.Time)
							require.True(t, window.After(deadline), "every attempt starts a projection window of its own")
							deadline = window
							require.EqualValues(t, moves, allowance.attempts.Load())
							require.Same(t, entry, liveEntry(pendingFileProjections, path))
							require.False(t, s.hasRequestProjectionFact(ctx, "main.go"))
							switch transition {
							case "canonical_retirement", "read_built_retirement", "event_then_retirement":
								if transition == "event_then_retirement" {
									pendingFileProjections.markSuspect(path)
									current, err := pendingFileProjections.lookup(path)
									require.NoError(t, err)
									require.Same(t, entry, current, "the same bytes clear suspect without removing the source event")
								}
								require.NoError(t, s.indexer.IndexFile(path))
								retirement.run()
								require.Nil(t, liveEntry(pendingFileProjections, path))
								require.True(t, entry.checkedRetired.Load())
								require.False(t, entry.suspect.Load())
								current := store.GetNode("main.go::Caller")
								require.NotNil(t, current)
								require.Equal(t, callerLine, current.StartLine)
							case "suspect_retirement":
								// The watcher reports the edit's own write as well. Once it
								// has, the retirement cannot vouch for the entry any more.
								pendingFileProjections.markSuspect(path)
								require.NoError(t, s.indexer.IndexFile(path))
								retirement.run()
								require.Nil(t, liveEntry(pendingFileProjections, path))
								require.False(t, entry.checkedRetired.Load())
							case "source_event":
								pendingFileProjections.markSuspect(path)
								require.Same(t, entry, liveEntry(pendingFileProjections, path))
								require.True(t, entry.suspect.Load())
							case "read_cow":
								pendingFileProjections.markSuspect(path)
								current, err := s.projectCurrentTrackedFile(ctx, ctx, path, "main.go", "main.go")
								require.NoError(t, err)
								require.NotNil(t, current)
								require.NotSame(t, entry, current)
								require.Zero(t, current.commitSeq)
							case "physical_peer", "changed_bytes", "repeated_edits":
								after := raw
								if transition != "physical_peer" {
									after = []byte(strings.Replace(string(raw), "value := 7", fmt.Sprintf("value := %d", 7+moves), 1))
								}
								held, release, err := acquireMutationPath(t.Context(), path)
								require.NoError(t, err)
								commit, err := s.commitFileMutation(held, "write_file", "", "", "main.go", path, after, 0600)
								release()
								require.NoError(t, err)
								require.Greater(t, commit.commitSeq, entry.commitSeq)
								require.NotSame(t, entry, liveEntry(pendingFileProjections, path))
								entry = liveEntry(pendingFileProjections, path)
							}
							require.True(t, time.Now().Before(deadline))
						})
					}
					if !atSelection {
						s.graph = &callersRetirementCarryStore{Store: store, afterRead: func(ctx context.Context) bool {
							return moveOwner(ctx, entry)
						}}
					}

					tool, args := callerRetryRequest(legacy, surface, true)
					ctx, cancel := context.WithTimeout(base, 10*time.Second)
					defer cancel()
					original, _ := ctx.Deadline()
					ctx = context.WithValue(ctx, projectedReadBudgetKey{}, freshCallersFixtureReadBudget)
					if atSelection {
						ctx = context.WithValue(ctx, checkedProjectionReadObserverKey{}, checkedProjectionReadObserver(func(ctx context.Context, selected *projectionEntry) {
							if !moveOwner(ctx, selected) {
								cancel()
							}
						}))
					}
					result, err := canonicalReadWithOwner(t, func(dispatch func(func()) bool) (*mcplib.CallToolResult, error) {
						onOwner = dispatch
						return externalVersionRegisteredCall(s, ctx, 20, tool, args)
					})
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Equal(t, wanted, moves, "the selected projection must move at the controlled binding stage")
					require.True(t, allowance.deadline.After(deadline), "the last attempt has a projection window of its own as well")
					require.True(t, allowance.deadline.Before(original))
					t.Logf("tool=%s surface=%s transition=%s attempts=%d response=%s meta=%v", legacy, surface, scenario, allowance.attempts.Load(), resultText(result), result.Meta)
					require.False(t, result.IsError, "a superseded fresh read starts over: %s", resultText(result))
					require.EqualValues(t, wanted+1, allowance.attempts.Load())
					var response struct {
						Edges []struct {
							From, To, Kind string
							Line           int
						}
					}
					require.NoError(t, json.Unmarshal([]byte(resultText(result)), &response))
					count := 0
					for _, edge := range response.Edges {
						if edge.From == "main.go::Caller" && edge.To == "main.go::Target" && edge.Kind == "calls" {
							require.Equal(t, callerLine, edge.Line)
							count++
						}
					}
					require.Equal(t, 1, count, "the last attempt must see the exact shifted caller")
				})
			}
		}
	}
}
