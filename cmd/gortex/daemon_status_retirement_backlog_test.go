package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/indexer"
)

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
			GraphEmptyGenerations: 1,
			UnknownGenerations:    0,
			EligibleDebt: indexer.RetirementDebtSummary{
				Generations:           10,
				GraphEmptyGenerations: 1,
				SourceBytes:           32 << 20,
				Nodes:                 900,
				Edges:                 2600,
				IndexedBytesEstimate:  4_505_600,
				Accounting:            "known",
			},
			ParkedDebt: indexer.RetirementDebtSummary{
				Generations:          2,
				SourceBytes:          16 << 20,
				Nodes:                300,
				Edges:                800,
				IndexedBytesEstimate: 1_433_600,
				Accounting:           "known",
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
		RetirementBacklogAccounting: &daemon.RetirementBacklogAccounting{
			Eligible:              10,
			SourceBytes:           48 << 20,
			Nodes:                 1200,
			Edges:                 3400,
			IndexedBytesEstimate:  5_939_200,
			Accounting:            "known",
			GraphEmptyGenerations: 1,
			UnknownGenerations:    0,
			EligibleDebt: daemon.RetirementDebtSummary{
				Generations:           10,
				GraphEmptyGenerations: 1,
				SourceBytes:           32 << 20,
				Nodes:                 900,
				Edges:                 2600,
				IndexedBytesEstimate:  4_505_600,
				Accounting:            "known",
			},
			ParkedDebt: daemon.RetirementDebtSummary{
				Generations:          2,
				SourceBytes:          16 << 20,
				Nodes:                300,
				Edges:                800,
				IndexedBytesEstimate: 1_433_600,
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
		`"indexed_bytes_estimate":5939200`, `"accounting":"known"`,
		`"graph_empty_generations":1`, `"unknown_generations":0`,
		`"eligible_debt"`, `"parked_debt"`,
	} {
		require.Contains(t, string(body), key)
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
					Eligible:              3,
					SourceBytes:           4 << 20,
					Nodes:                 2048,
					Edges:                 4096,
					IndexedBytesEstimate:  8 << 20,
					Accounting:            "known",
					GraphEmptyGenerations: 1,
					EligibleDebt: daemon.RetirementDebtSummary{
						Generations:          3,
						IndexedBytesEstimate: 5 << 20,
						Accounting:           "known",
					},
					ParkedDebt: daemon.RetirementDebtSummary{
						Generations:          2,
						IndexedBytesEstimate: 3 << 20,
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
					Eligible:             2,
					SourceBytes:          1 << 20,
					Nodes:                500,
					Edges:                1000,
					IndexedBytesEstimate: 2 << 20,
					Accounting:           "partial",
					UnknownGenerations:   1,
					EligibleDebt: daemon.RetirementDebtSummary{
						Generations:          2,
						IndexedBytesEstimate: 2 << 20,
						Accounting:           "known",
					},
					ParkedDebt: daemon.RetirementDebtSummary{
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

	t.Run("unknown accounting never fabricates zero", func(t *testing.T) {
		st := daemon.StatusResponse{Views: &daemon.ViewsStatus{
			Families: 1,
			RetirementBacklog: &daemon.RetirementBacklog{
				Generations: 2,
				RetirementBacklogAccounting: &daemon.RetirementBacklogAccounting{
					Eligible:           2,
					SourceBytes:        0,
					Accounting:         "unknown",
					UnknownGenerations: 2,
					EligibleDebt: daemon.RetirementDebtSummary{
						Generations:        2,
						UnknownGenerations: 2,
						Accounting:         "unknown",
					},
				},
			},
		}}
		var buf bytes.Buffer
		renderDaemonViews(&buf, st)
		out := buf.String()
		require.Contains(t, out, "indexed_est=unknown")
		require.Contains(t, out, "unknown=2")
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
