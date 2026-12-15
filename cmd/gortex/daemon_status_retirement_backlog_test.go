package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
)

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }

// The deferred retirement backlog reaches `daemon status` through
// viewsStatusFromHealth with every preserved and accounting field; a census
// with nothing owed renders no retirement_backlog key.
func TestViewsStatusCarriesTheRetirementBacklog(t *testing.T) {
	health := indexer.ViewsHealth{
		Families:     1,
		Coordinators: 1,
		RetirementBacklog: &indexer.RetirementBacklog{
			Generations:           12,
			Retiring:              3,
			Parked:                2,
			Eligible:              10,
			BytesEstimate:         48 << 20,
			SourceBytes:           48 << 20,
			Nodes:                 1200,
			Edges:                 3400,
			IndexedBytesEstimate:  5_939_200,
			Accounting:            "known",
			SplitAccounting:       "known",
			GraphEmptyGenerations: 1,
			UnknownGenerations:    0,
			EligibleDebt: &indexer.RetirementDebtSummary{
				Generations:           10,
				GraphEmptyGenerations: 1,
				SourceBytes:           32 << 20,
				Nodes:                 900,
				Edges:                 2600,
				IndexedBytesEstimate:  4_505_600,
				Accounting:            "known",
			},
			ParkedDebt: &indexer.RetirementDebtSummary{
				Generations:          2,
				SourceBytes:          16 << 20,
				Nodes:                300,
				Edges:                800,
				IndexedBytesEstimate: 1_433_600,
				Accounting:           "known",
			},
			RetainedScratch: 1,
			RetainedScratchPayload: &indexer.RetirementDebtSummary{
				Generations: 1, UnknownGenerations: 1, Accounting: "unknown",
			},
			DebtAgeSeconds: 95.5,
			LastRemovedAt:  1_800_000_123,
		},
	}
	status := viewsStatusFromHealth(health)
	require.Equal(t, &daemon.RetirementBacklog{
		Generations:    12,
		Retiring:       3,
		Parked:         2,
		BytesEstimate:  48 << 20,
		DebtAgeSeconds: 95.5,
		LastRemovedAt:  1_800_000_123,
		RetainedScratch: 1,
		RetainedScratchPayload: &daemon.RetirementDebtSummary{
			Generations: 1, UnknownGenerations: 1, Accounting: "unknown",
		},
		RetirementBacklogAccounting: &daemon.RetirementBacklogAccounting{
			Eligible:              intPtr(10),
			SourceBytes:           48 << 20,
			Nodes:                 int64Ptr(1200),
			Edges:                 int64Ptr(3400),
			IndexedBytesEstimate:  int64Ptr(5_939_200),
			Accounting:            "known",
			SplitAccounting:       "known",
			GraphEmptyGenerations: 1,
			UnknownGenerations:    0,
			EligibleDebt: &daemon.RetirementDebtSummary{
				Generations:           10,
				GraphEmptyGenerations: 1,
				SourceBytes:           32 << 20,
				Nodes:                 int64Ptr(900),
				Edges:                 int64Ptr(2600),
				IndexedBytesEstimate:  int64Ptr(4_505_600),
				Accounting:            "known",
			},
			ParkedDebt: &daemon.RetirementDebtSummary{
				Generations:          2,
				SourceBytes:          16 << 20,
				Nodes:                int64Ptr(300),
				Edges:                int64Ptr(800),
				IndexedBytesEstimate: int64Ptr(1_433_600),
				Accounting:           "known",
			},
		},
	}, status.RetirementBacklog)
	body, err := json.Marshal(status)
	require.NoError(t, err)
	for _, key := range []string{
		`"retirement_backlog"`, `"generations":12`, `"retiring":3`, `"parked":2`,
		`"bytes_estimate":50331648`, `"debt_age_s":95.5`, `"last_removed_at":1800000123`,
		`"eligible":10`, `"source_bytes":50331648`, `"nodes":1200`, `"edges":3400`,
		`"indexed_bytes_estimate":5939200`, `"accounting":"known"`, `"split_accounting":"known"`,
		`"graph_empty_generations":1`, `"unknown_generations":0`,
		`"eligible_debt"`, `"parked_debt"`, `"retained_scratch":1`, `"retained_scratch_payload"`,
	} {
		require.Contains(t, string(body), key)
	}

	// Known empty reservation serializes explicit 0 counts; unknown accounting omits them from JSON.
	knownEmpty := viewsStatusFromHealth(indexer.ViewsHealth{
		Families: 1,
		RetirementBacklog: &indexer.RetirementBacklog{
			Generations: 1, Eligible: 1, Accounting: "known", SplitAccounting: "known",
			GraphEmptyGenerations: 1,
			EligibleDebt:          &indexer.RetirementDebtSummary{Generations: 1, GraphEmptyGenerations: 1, Accounting: "known"},
			ParkedDebt:            &indexer.RetirementDebtSummary{Accounting: "known"},
		},
	})
	knownEmptyJSON, err := json.Marshal(knownEmpty)
	require.NoError(t, err)
	for _, key := range []string{`"nodes":0`, `"edges":0`, `"indexed_bytes_estimate":0`, `"eligible":1`} {
		require.Contains(t, string(knownEmptyJSON), key)
	}

	unknownPreSweep := viewsStatusFromHealth(indexer.ViewsHealth{
		Families: 1,
		RetirementBacklog: &indexer.RetirementBacklog{
			Generations: 2, Retiring: 1, Accounting: "unknown", AccountingError: "deadline_exceeded",
			SplitAccounting: "unknown", UnknownGenerations: 2,
		},
	})
	unknownJSON, err := json.Marshal(unknownPreSweep)
	require.NoError(t, err)
	require.Contains(t, string(unknownJSON), `"accounting":"unknown"`)
	require.Contains(t, string(unknownJSON), `"accounting_error":"deadline_exceeded"`)
	require.Contains(t, string(unknownJSON), `"split_accounting":"unknown"`)
	for _, absent := range []string{`"nodes"`, `"edges"`, `"indexed_bytes_estimate"`, `"eligible"`, `"eligible_debt"`, `"parked_debt"`} {
		require.NotContains(t, string(unknownJSON), absent)
	}

	idle := viewsStatusFromHealth(indexer.ViewsHealth{Families: 1})
	require.Nil(t, idle.RetirementBacklog)
	body, err = json.Marshal(idle)
	require.NoError(t, err)
	require.NotContains(t, string(body), "retirement_backlog")
}

func TestRenderDaemonViewsRetirementBacklog(t *testing.T) {
	t.Run("idle omits backlog line", func(t *testing.T) {
		st := daemon.StatusResponse{Views: &daemon.ViewsStatus{Families: 1, Coordinators: 1}}
		var buf bytes.Buffer
		renderDaemonViews(&buf, st)
		require.NotContains(t, buf.String(), "retirement backlog:")
	})

	t.Run("known accounting with parked split and graph empty", func(t *testing.T) {
		st := daemon.StatusResponse{Views: &daemon.ViewsStatus{
			Families: 1,
			RetirementBacklog: &daemon.RetirementBacklog{
				Generations:   5,
				Retiring:      1,
				Parked:        2,
				BytesEstimate: 4 << 20,
				RetirementBacklogAccounting: &daemon.RetirementBacklogAccounting{
					Eligible:              intPtr(3),
					SourceBytes:           4 << 20,
					Nodes:                 int64Ptr(2048),
					Edges:                 int64Ptr(4096),
					IndexedBytesEstimate:  int64Ptr(8 << 20),
					Accounting:            "known",
					SplitAccounting:       "known",
					GraphEmptyGenerations: 1,
					EligibleDebt: &daemon.RetirementDebtSummary{
						Generations:          3,
						IndexedBytesEstimate: int64Ptr(5 << 20),
						Accounting:           "known",
					},
					ParkedDebt: &daemon.RetirementDebtSummary{
						Generations:          2,
						IndexedBytesEstimate: int64Ptr(3 << 20),
						Accounting:           "known",
					},
				},
			},
		}}
		var buf bytes.Buffer
		renderDaemonViews(&buf, st)
		out := buf.String()
		for _, want := range []string{
			"retirement backlog:",
			"generations=5", "eligible=3", "parked=2", "retiring=1",
			"source=4.0 MiB", "indexed_est=8.0 MiB",
			"nodes=2048", "edges=4096", "graph_empty=1",
			"eligible_indexed_est=5.0 MiB", "parked_indexed_est=3.0 MiB",
		} {
			require.Contains(t, out, want)
		}
	})

	t.Run("partial accounting qualifies explicitly", func(t *testing.T) {
		st := daemon.StatusResponse{Views: &daemon.ViewsStatus{
			Families: 1,
			RetirementBacklog: &daemon.RetirementBacklog{
				Generations:   3,
				Parked:        1,
				BytesEstimate: 1 << 20,
				RetirementBacklogAccounting: &daemon.RetirementBacklogAccounting{
					Eligible:             intPtr(2),
					SourceBytes:          1 << 20,
					Nodes:                int64Ptr(500),
					Edges:                int64Ptr(1000),
					IndexedBytesEstimate: int64Ptr(2 << 20),
					Accounting:           "partial",
					SplitAccounting:      "known",
					UnknownGenerations:   1,
					EligibleDebt: &daemon.RetirementDebtSummary{
						Generations:          2,
						IndexedBytesEstimate: int64Ptr(2 << 20),
						Accounting:           "known",
					},
					ParkedDebt: &daemon.RetirementDebtSummary{
						Generations:        1,
						UnknownGenerations: 1,
						Accounting:         "unknown",
					},
				},
			},
		}}
		var buf bytes.Buffer
		renderDaemonViews(&buf, st)
		out := buf.String()
		require.Contains(t, out, "indexed_est=2.0 MiB (partial, unknown=1)")
		require.Contains(t, out, "nodes=500")
		require.Contains(t, out, "edges=1000")
		require.Contains(t, out, "eligible_indexed_est=2.0 MiB")
		require.Contains(t, out, "parked_indexed_est=unknown")
	})

	t.Run("unknown accounting with error reason and pre-sweep split never fabricates zero", func(t *testing.T) {
		st := daemon.StatusResponse{Views: &daemon.ViewsStatus{
			Families: 1,
			RetirementBacklog: &daemon.RetirementBacklog{
				Generations: 2,
				RetirementBacklogAccounting: &daemon.RetirementBacklogAccounting{
					SourceBytes:        0,
					Accounting:         "unknown",
					AccountingError:    "deadline_exceeded",
					SplitAccounting:    "unknown",
					UnknownGenerations: 2,
				},
			},
		}}
		var buf bytes.Buffer
		renderDaemonViews(&buf, st)
		out := buf.String()
		require.Contains(t, out, "split=unknown (pre-sweep)")
		require.Contains(t, out, "indexed_est=unknown (deadline_exceeded)")
		require.Contains(t, out, "unknown=2")
		require.NotContains(t, out, "eligible=0")
		require.NotContains(t, out, "indexed_est=0")
		require.NotContains(t, out, "nodes=0")
		require.NotContains(t, out, "edges=0")
	})

	t.Run("legacy daemon version skew preserves bytes_estimate without fabricating accounting", func(t *testing.T) {
		const legacyJSON = `{"generations":12,"retiring":3,"parked":2,"bytes_estimate":50331648,"debt_age_s":95.5,"last_removed_at":1800000123}`
		var decoded daemon.RetirementBacklog
		require.NoError(t, json.Unmarshal([]byte(legacyJSON), &decoded))
		require.Nil(t, decoded.RetirementBacklogAccounting)
		require.Equal(t, int64(50331648), decoded.BytesEstimate)

		reencoded, err := json.Marshal(decoded)
		require.NoError(t, err)
		require.NotContains(t, string(reencoded), "source_bytes")
		require.NotContains(t, string(reencoded), "indexed_bytes_estimate")
		require.NotContains(t, string(reencoded), "accounting")

		var buf bytes.Buffer
		renderDaemonViews(&buf, daemon.StatusResponse{Views: &daemon.ViewsStatus{
			RetirementBacklog: &decoded,
		}})
		out := buf.String()
		require.Contains(t, out, "retirement backlog:")
		require.Contains(t, out, "source=48.0 MiB")
		require.Contains(t, out, "indexed_est=unavailable")
		require.NotContains(t, out, "indexed_est=0")
	})
}
