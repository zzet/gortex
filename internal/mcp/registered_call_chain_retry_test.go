package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestRegisteredCallChainProjectionRetry(t *testing.T) {
	for _, surface := range []string{"raw", "facade"} {
		for _, transition := range []string{"retirement", "read_cow", "external_bytes", "expired", "spent", "fresh_retirement", "fresh_read_cow", "native_echo"} {
			t.Run(surface+"/"+transition, func(t *testing.T) {
				t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
				synctest.Test(t, func(t *testing.T) {
					selectedProjectionRegistry(t)
					s, _, path := canonicalPromotionReadFixture(t)
					before, err := os.ReadFile(path)
					require.NoError(t, err)
					before = append(before, []byte("\nfunc Caller() int { return Target() }\n")...)
					require.NoError(t, os.WriteFile(path, before, 0600))
					require.NoError(t, s.indexer.IndexFile(path))
					_, _, entry, raw := acknowledgedCanonicalFileOnFixture(t, s, path)
					retirement := s.canonicalProjectionRetirement(path)
					require.NotNil(t, retirement)
					const session = "chain-retry"
					require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
					t.Cleanup(func() { s.DisconnectSession(session) })
					base := s.WithClientSession(WithSessionID(t.Context(), session), session)
					s.NoteSessionToolPolicy(session, "all", "defer")
					if surface == "facade" {
						s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
					}
					require.NotNil(t, s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"chain-retry","version":"1"}}}`)))
					captured, found := s.facades.legacy("get_call_chain")
					require.True(t, found)
					deadline := time.Now().Add(projectedReadBudget)
					ctx := context.WithValue(base, projectedSourceDeadlineKey{}, deadline)
					if transition == "spent" {
						allowance := &projectedSourceAllowance{tool: "get_call_chain"}
						allowance.attempts.Store(1)
						ctx = context.WithValue(ctx, projectedSourceAllowanceKey{}, allowance)
					}
					var onOwner func(func()) bool
					calls := 0
					s.addTool(captured.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
						result, readErr := captured.handler(ctx, req)
						if !onOwner(func() {
							calls++
							require.NoError(t, readErr)
							require.NotNil(t, result)
							require.False(t, result.IsError, resultText(result))
							if calls != 1 {
								return
							}
							require.True(t, s.hasRequestProjectionFact(ctx, "main.go"))
							switch transition {
							case "retirement", "fresh_retirement", "expired", "spent":
								require.NoError(t, s.indexer.IndexFile(path))
								retirement.run()
								require.True(t, entry.checkedRetired.Load())
								if transition == "expired" {
									time.Sleep(time.Until(deadline))
								}
							case "native_echo":
								pendingFileProjections.markSuspect(path)
							case "read_cow", "fresh_read_cow", "external_bytes":
								if transition == "external_bytes" {
									changed := []byte(strings.Replace(string(raw), "value := 7", "value := 77", 1))
									require.NotEqual(t, raw, changed)
									require.NoError(t, os.WriteFile(path, changed, 0600))
								}
								pendingFileProjections.markSuspect(path)
								abs, graphPath, resolveErr := s.resolveFilePath(t.Context(), "main.go")
								require.NoError(t, resolveErr)
								_, rel := s.indexerForRel(graphPath)
								current, projectErr := s.projectCurrentTrackedFile(t.Context(), t.Context(), abs, graphPath, rel)
								require.NoError(t, projectErr)
								require.NotNil(t, current)
								require.NotSame(t, entry, current)
								if transition == "read_cow" || transition == "fresh_read_cow" {
									require.Same(t, entry.layer, current.layer)
								}
							}
							require.ErrorIs(t, validateRequestProjections(ctx), projectionSuperseded)
						}) {
							return mcplib.NewToolResultError("fixture callback aborted"), nil
						}
						return result, readErr
					})
					tool := "get_call_chain"
					args := map[string]any{"id": "main.go::Caller", "format": "json", "max_bytes": 0}
					if surface == "facade" {
						tool = "trace"
						args = map[string]any{"operation": "call_chain", "target": map[string]any{"symbol": "main.go::Caller"}, "output": map[string]any{"format": "json", "max_bytes": 0}}
					}
					if strings.HasPrefix(transition, "fresh_") {
						args["require_fresh"] = true
						args["freshness_scope"] = "relations"
					}
					result, err := canonicalReadWithOwner(t, func(dispatch func(func()) bool) (*mcplib.CallToolResult, error) {
						onOwner = dispatch
						return externalVersionRegisteredCall(s, ctx, 20, tool, args)
					})
					require.NoError(t, err)
					require.NotNil(t, result)
					if transition == "retirement" || transition == "fresh_retirement" || transition == "read_cow" {
						require.False(t, result.IsError, resultText(result))
						require.Equal(t, 2, calls)
						var body struct {
							Edges []struct{ From, To, Kind string }
						}
						require.NoError(t, json.Unmarshal([]byte(resultText(result)), &body))
						require.Contains(t, body.Edges, struct{ From, To, Kind string }{"main.go::Caller", "main.go::Target", "calls"})
					} else {
						require.Equal(t, 1, calls)
						requireReadFreshnessContract(t, result, string(ErrCodeProjectionSuperseded))
						require.NotContains(t, resultText(result), `"edges"`)
					}
				})
			})
		}
	}
}

func TestRegisteredCallChainEarlyBindRetirement(t *testing.T) {
	for _, surface := range []string{"raw", "facade"} {
		for _, boundary := range []string{"production", "binding_control"} {
			for _, transition := range []string{"unchanged", "canonical_retirement"} {
				t.Run(surface+"/"+boundary+"/"+transition, func(t *testing.T) {
					t.Setenv("GORTEX_DAEMON_MEMRELEASE", "0")
					synctest.Test(t, func(t *testing.T) {
						selectedProjectionRegistry(t)
						s, store, path := newAssemblyRetirementFixture(t)
						before, err := os.ReadFile(path)
						require.NoError(t, err)
						before = append(before, []byte("\nfunc Caller() int { return Target() }\n")...)
						require.NoError(t, os.WriteFile(path, before, 0600))
						require.NoError(t, s.indexer.IndexFile(path))
						oldCaller := store.GetNode("main.go::Caller")
						require.NotNil(t, oldCaller)
						_, _, entry, raw := acknowledgedCanonicalFileOnFixture(t, s, path)
						callerOffset := strings.Index(string(raw), "func Caller()")
						require.NotEqual(t, -1, callerOffset)
						callerLine := strings.Count(string(raw[:callerOffset]), "\n") + 1
						require.Less(t, oldCaller.StartLine, callerLine)
						retirement := s.canonicalProjectionRetirement(path)
						require.NotNil(t, retirement)
						const session = "caller-early-bind"
						require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
						t.Cleanup(func() { s.DisconnectSession(session) })
						base := s.WithClientSession(WithSessionID(t.Context(), session), session)
						s.NoteSessionToolPolicy(session, "all", "defer")
						if surface == "facade" {
							s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
						}
						require.NotNil(t, s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"caller-early-bind","version":"1"}}}`)))
						captured, found := s.facades.legacy("get_call_chain")
						require.True(t, found)
						var deadline time.Time
						var onOwner func(func()) bool
						var first context.Context
						var firstBindErr error
						calls, observations := 0, 0
						observer := checkedProjectionReadObserver(func(build context.Context, expected *projectionEntry) {
							onOwner(func() {
								observations++
								require.Equal(t, 1, observations)
								require.Same(t, entry, expected)
								require.Equal(t, deadline, build.Value(projectedSourceDeadlineKey{}))
								require.NoError(t, build.Err())
								if transition == "unchanged" {
									return
								}
								require.NoError(t, s.indexer.IndexFile(path))
								retirement.run()
								require.Nil(t, liveEntry(pendingFileProjections, path))
								require.True(t, entry.checkedRetired.Load())
								require.False(t, entry.suspect.Load())
								currentCaller := store.GetNode("main.go::Caller")
								require.NotNil(t, currentCaller)
								require.Equal(t, callerLine, currentCaller.StartLine)
								require.True(t, time.Now().Before(deadline), "real publication must fit the ORIGINAL allowance")
							})
						})
						s.addTool(captured.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
							calls++
							if calls == 1 {
								first = ctx
							}
							ctx = context.WithValue(ctx, checkedProjectionReadObserverKey{}, observer)
							if boundary == "binding_control" {
								bound, bindErr := s.bindPendingRelationReads(ctx)
								if calls == 1 {
									firstBindErr = bindErr
								}
								if bindErr != nil {
									return nil, bindErr
								}
								ctx = bound
							}
							return captured.handler(ctx, req)
						})
						tool := "get_call_chain"
						args := map[string]any{"id": "main.go::Caller", "format": "json", "max_bytes": 0}
						if surface == "facade" {
							tool = "trace"
							args = map[string]any{"operation": "call_chain", "target": map[string]any{"symbol": "main.go::Caller"}, "output": map[string]any{"format": "json", "max_bytes": 0}}
						}
						deadline = time.Now().Add(projectedReadBudget)
						ctx := context.WithValue(base, projectedSourceDeadlineKey{}, deadline)
						time.Sleep(time.Millisecond)
						result, err := canonicalReadWithOwner(t, func(dispatch func(func()) bool) (*mcplib.CallToolResult, error) {
							onOwner = dispatch
							return externalVersionRegisteredCall(s, ctx, 20, tool, args)
						})
						require.NoError(t, err)
						require.NotNil(t, result)
						require.NotNil(t, first)
						require.Equal(t, 1, observations, "the actual pre-live-owner checked read must execute")
						allowance := first.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
						t.Logf("surface=%s boundary=%s transition=%s leaf_calls=%d attempts=%d bind_moved=%v remaining=%s result=%s", surface, boundary, transition, calls, allowance.attempts.Load(), errors.Is(firstBindErr, errProjectedSourceMoved), time.Until(deadline), resultText(result))
						if boundary == "binding_control" {
							if transition == "canonical_retirement" {
								require.ErrorIs(t, firstBindErr, errProjectedSourceMoved)
							} else {
								require.NoError(t, firstBindErr)
							}
						}
						require.False(t, result.IsError, "the existing typed producer signal must reach the bounded whole-attempt controller: %s", resultText(result))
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
						foundEdge := false
						for _, edge := range body.Edges {
							if edge.From == "main.go::Caller" && edge.To == "main.go::Target" && edge.Kind == "calls" {
								foundEdge = true
								require.Equal(t, "main.go", edge.FilePath)
								require.Equal(t, callerLine, edge.Line)
							}
						}
						require.True(t, foundEdge, "current independently shifted caller edge must survive publication")
						if transition == "canonical_retirement" {
							require.Equal(t, 2, calls)
							require.Equal(t, int32(2), allowance.attempts.Load())
						} else {
							require.Equal(t, 1, calls)
							require.Equal(t, int32(1), allowance.attempts.Load())
						}
					})
				})
			}
		}
	}
}

func TestCallChainProjectionBudgetPreservesExplicitFreshness(t *testing.T) {
	for _, surface := range []string{"raw", "facade"} {
		for _, mode := range []string{"ordinary", "fresh", "exact", "fresh_exact", "deadline"} {
			t.Run(surface+"/"+mode, func(t *testing.T) {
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
				req := makeReq("get_call_chain", options)
				if surface == "facade" {
					req = makeReq("trace", map[string]any{"operation": "call_chain", "options": options})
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
						require.Equal(t, "get_call_chain", allowance.tool)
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
