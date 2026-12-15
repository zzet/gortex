package mcp

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func callerRetryRequest(legacy, surface string, fresh bool) (string, map[string]any) {
	target := "main.go::Target"
	facadeTool, facadeOp := "relations", "callers"
	if legacy == "get_call_chain" {
		target = "main.go::Caller"
		facadeTool, facadeOp = "trace", "call_chain"
	}
	if surface == "facade" {
		args := map[string]any{
			"operation": facadeOp,
			"target":    map[string]any{"symbol": target},
			"output":    map[string]any{"format": "json", "max_bytes": 0},
		}
		if fresh {
			args["require_fresh"] = true
			args["freshness_scope"] = "relations"
		}
		return facadeTool, args
	}
	args := map[string]any{"id": target, "format": "json", "max_bytes": 0}
	if fresh {
		args["require_fresh"] = true
		args["freshness_scope"] = "relations"
	}
	return legacy, args
}

// Isolate a checked canonical retirement from physical peer replacement. This
// fixture does not identify the transition behind a retained paired refusal.
func TestRegisteredCallersProjectionTransitionBoundary(t *testing.T) {
	for _, legacy := range []string{"get_callers", "get_call_chain"} {
		for _, surface := range []string{"raw", "facade"} {
			for _, transition := range []string{"unchanged", "canonical_retirement", "read_cow", "source_event", "peer_same_bytes", "changed_bytes", "changed_bytes_expired_allowance", "external_bytes", "expired_allowance", "active_enrichment"} {
				if legacy == "get_call_chain" && transition == "active_enrichment" {
					continue
				}
				t.Run(legacy+"/"+surface+"/"+transition, func(t *testing.T) {
					// The process-wide idle-heap release outlives a request; inside the bubble it
					// would be a goroutine left running when the bubble ends.
					t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
					// The bubble clock moves only when every goroutine in it waits, so a runner
					// stall during real work cannot spend the 150ms window.
					synctest.Test(t, func(t *testing.T) {
						selectedProjectionRegistry(t)
						s, store, path := canonicalPromotionReadFixture(t)
						before, err := os.ReadFile(path)
						require.NoError(t, err)
						before = append(before, []byte("\nfunc Caller() int { return Target() }\n")...)
						require.NoError(t, os.WriteFile(path, before, 0600))
						require.NoError(t, s.indexer.IndexFile(path))
						require.NotNil(t, store.GetNode("main.go::Caller"))
						_, _, entry, raw := acknowledgedCanonicalFileOnFixture(t, s, path)
						callerOffset := strings.Index(string(raw), "func Caller()")
						require.NotEqual(t, -1, callerOffset)
						callerLine := strings.Count(string(raw[:callerOffset]), "\n") + 1
						requireCallerEdge := func(result *mcplib.CallToolResult) {
							t.Helper()
							var body struct {
								Edges []struct {
									From     string `json:"from"`
									To       string `json:"to"`
									Kind     string `json:"kind"`
									FilePath string `json:"file_path"`
									Line     int    `json:"line"`
								} `json:"edges"`
							}
							require.NoError(t, json.Unmarshal([]byte(resultText(result)), &body))
							found := false
							for _, edge := range body.Edges {
								if edge.From == "main.go::Caller" && edge.To == "main.go::Target" && edge.Kind == "calls" {
									found = true
									require.Equal(t, "main.go", edge.FilePath)
									require.Equal(t, callerLine, edge.Line)
								}
							}
							require.True(t, found, "the real caller edge must survive the publication")
						}
						retirement := s.canonicalProjectionRetirement(path)
						require.NotNil(t, retirement)
						const session = "caller-retirement-readback"
						require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
						t.Cleanup(func() { s.DisconnectSession(session) })
						base := s.WithClientSession(WithSessionID(t.Context(), session), session)
						s.NoteSessionToolPolicy(session, "all", "defer")
						if surface == "facade" {
							s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
						}
						require.NotNil(t, s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"caller-retirement","version":"1"}}}`)))
						captured, found := s.facades.legacy(legacy)
						require.True(t, found)
						if transition == "active_enrichment" {
							// Real output admission before a passive provider startup failure
							// must preserve the existing no-replay veto.
							registerFailingLSPCandidate(t, s)
						}
						// Retain the production projection allowance; no test-only extension.
						deadline := time.Now().Add(projectedReadBudget)
						ctx := context.WithValue(base, projectedSourceDeadlineKey{}, deadline)
						// Spend fake time before dispatch: a restart that took a fresh budget
						// instead of the original deadline would then carry a later deadline
						// and fail the deadline Equal check.
						time.Sleep(time.Millisecond)
						var first context.Context
						var onOwner func(func()) bool
						calls := 0
						s.addTool(captured.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
							var result *mcplib.CallToolResult
							var readErr error
							if !onOwner(func() {
								calls++
								require.Equal(t, deadline, ctx.Value(projectedSourceDeadlineKey{}))
								result, readErr = captured.handler(ctx, req)
								require.NoError(t, readErr)
								require.False(t, result.IsError, resultText(result))
								requireCallerEdge(result)
								if transition == "active_enrichment" {
									require.True(t, ctx.Value(freshSymbolAttemptKey{}).(*freshSymbolAttempt).replayUnsafe)
								}
								if calls != 1 {
									return
								}
								first = ctx
								require.True(t, s.hasRequestProjectionFact(ctx, "main.go"))
								switch transition {
								case "unchanged":
									return
								case "source_event":
									pendingFileProjections.markSuspect(path)
								case "read_cow":
									pendingFileProjections.markSuspect(path)
									abs, graphPath, resolveErr := s.resolveFilePath(t.Context(), "main.go")
									require.NoError(t, resolveErr)
									_, rel := s.indexerForRel(graphPath)
									current, projectErr := s.projectCurrentTrackedFile(t.Context(), t.Context(), abs, graphPath, rel)
									require.NoError(t, projectErr)
									require.NotNil(t, current)
									require.NotSame(t, entry, current)
									require.Same(t, entry.layer, current.layer)
								case "canonical_retirement", "expired_allowance", "active_enrichment":
									require.NoError(t, s.indexer.IndexFile(path))
									retirement.run()
									require.Nil(t, liveEntry(pendingFileProjections, path))
									require.True(t, entry.checkedRetired.Load())
									require.False(t, entry.suspect.Load())
									require.True(t, time.Now().Before(deadline), "controlled publication must fit the original allowance")
									if transition == "expired_allowance" {
										timer := time.NewTimer(time.Until(deadline))
										defer timer.Stop()
										<-timer.C
									}
								case "external_bytes":
									// A write with no commit record. A later read publishes
									// the new bytes as a read-built owner, not a commit.
									after := []byte(strings.Replace(string(raw), "value := 7", "value := 77", 1))
									require.NoError(t, os.WriteFile(path, after, 0600))
									abs, graphPath, resolveErr := s.resolveFilePath(t.Context(), "main.go")
									require.NoError(t, resolveErr)
									_, rel := s.indexerForRel(graphPath)
									current, projectErr := s.projectCurrentTrackedFile(t.Context(), t.Context(), abs, graphPath, rel)
									require.NoError(t, projectErr)
									require.NotNil(t, current)
									require.NotSame(t, entry, current)
									require.Zero(t, current.commitSeq, "an external write must not gain a commit record")
								default:
									after := raw
									if transition != "peer_same_bytes" {
										after = []byte(strings.Replace(string(raw), "value := 7", "value := 8", 1))
									}
									held, release, lockErr := acquireMutationPath(t.Context(), path)
									require.NoError(t, lockErr)
									commit, commitErr := s.commitFileMutation(held, "write_file", "", "", "main.go", path, after, 0600)
									release()
									require.NoError(t, commitErr)
									require.Greater(t, commit.commitSeq, entry.commitSeq)
									current := liveEntry(pendingFileProjections, path)
									require.NotSame(t, entry, current)
									require.NotNil(t, current, "the peer must publish a live replacement")
									require.Equal(t, commit.commitSeq, current.sourceCommitSeq)
									if transition == "peer_same_bytes" {
										require.Equal(t, entry.rawHash, current.rawHash, "the physical owner changed with identical bytes")
									} else {
										require.NotEqual(t, entry.rawHash, current.rawHash, "the physical owner changed the bytes")
									}
									if transition == "changed_bytes_expired_allowance" {
										timer := time.NewTimer(time.Until(deadline))
										defer timer.Stop()
										<-timer.C
									}
								}
								require.ErrorIs(t, validateRequestProjections(ctx), projectionSuperseded)
							}) {
								return mcplib.NewToolResultError("fixture callback aborted"), nil
							}
							return result, readErr
						})
						tool, args := callerRetryRequest(legacy, surface, false)
						result, err := canonicalReadWithOwner(t, func(dispatch func(func()) bool) (*mcplib.CallToolResult, error) {
							onOwner = dispatch
							return externalVersionRegisteredCall(s, ctx, 20, tool, args)
						})
						require.NoError(t, err)
						require.NotNil(t, first)
						require.NotNil(t, result)
						t.Logf("tool=%s surface=%s transition=%s leaf_calls=%d result=%s", legacy, surface, transition, calls, resultText(result))
						if transition == "unchanged" || transition == "canonical_retirement" || transition == "read_cow" {
							require.False(t, result.IsError, "an unchanged canonical publication should remain available: %s", resultText(result))
							requireCallerEdge(result)
							if transition == "canonical_retirement" || transition == "read_cow" {
								require.Equal(t, 2, calls, "a fresh whole attempt must replace the retired selection")
							} else {
								require.Equal(t, 1, calls)
							}
						} else {
							require.True(t, result.IsError, "physical supersession or expired allowance must refuse")
							require.Equal(t, 1, calls)
						}
						if transition != "unchanged" {
							require.ErrorIs(t, validateRequestProjections(context.WithoutCancel(first)), projectionSuperseded, "completion must not revive the old selection")
						}
						if transition != "unchanged" && transition != "canonical_retirement" && transition != "read_cow" {
							// Whatever superseded the selection (a newer commit, an
							// unrecorded write, a retirement after the allowance expired
							// or an enrichment that vetoes internal replay), nothing was
							// served, so a fresh client request may select the current
							// owner. The refusal is typed and never carries the refused
							// graph, whatever allowance is left.
							require.NoError(t, ctx.Err())
							if transition == "peer_same_bytes" || transition == "changed_bytes" {
								require.True(t, time.Now().Before(deadline), "the refusal must arrive inside the original projection allowance")
							}
							require.NotContains(t, resultText(result), `"edges"`, "refusal must not carry a successful graph")
							require.NotContains(t, resultText(result), "main.go::Caller", "refusal must not leak the refused edge")
							requireReadFreshnessContract(t, result, string(ErrCodeProjectionSuperseded))
						}
					})
				})
			}
		}
	}
}

// The ordinary-call repair must not replace the existing opt-in freshness
// controller's deadline or replay policy with the projection allowance.
func TestCallersProjectionBudgetPreservesExplicitFreshness(t *testing.T) {
	for _, legacy := range []string{"get_callers", "get_call_chain"} {
		for _, surface := range []string{"raw", "facade"} {
			for _, mode := range []string{"ordinary", "fresh", "exact", "fresh_exact", "deadline"} {
				t.Run(legacy+"/"+surface+"/"+mode, func(t *testing.T) {
					s, _, _ := canonicalPromotionReadFixture(t)
					options := map[string]any{}
					if mode == "fresh" || mode == "fresh_exact" {
						options[requireFreshArgName] = true
					}
					if mode == "exact" || mode == "fresh_exact" {
						options[requireExactArgName] = true
					}
					if mode == "deadline" {
						options[waitDeadlineArgName] = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
					}
					req := makeReq(legacy, options)
					if surface == "facade" {
						facadeTool, facadeOp := "relations", "callers"
						if legacy == "get_call_chain" {
							facadeTool, facadeOp = "trace", "call_chain"
						}
						req = makeReq(facadeTool, map[string]any{"operation": facadeOp, "options": options})
					}
					original := time.Now().Add(time.Minute)
					ctx := context.WithValue(t.Context(), projectedSourceDeadlineKey{}, original)
					called := false
					handler := s.withProjectedSourceReadBudget(func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
						called = true
						allowance, exists := ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
						switch mode {
						case "ordinary":
							require.True(t, exists)
							require.Equal(t, legacy, allowance.tool)
							require.True(t, ctx.Value(projectedSourceDeadlineKey{}).(time.Time).Before(original))
						case "fresh":
							require.True(t, exists)
							require.True(t, allowance.afterFreshness)
							require.True(t, allowance.deadline.IsZero(), "the watcher wait must not spend the projection window")
							require.Equal(t, original, ctx.Value(projectedSourceDeadlineKey{}))
						default:
							require.False(t, exists, "explicit freshness keeps its existing controller")
							require.Equal(t, original, ctx.Value(projectedSourceDeadlineKey{}))
						}
						return mcplib.NewToolResultText("ok"), nil
					})
					result, err := handler(ctx, req)
					require.NoError(t, err)
					require.True(t, called)
					require.False(t, result.IsError)
				})
			}
		}
	}
}
