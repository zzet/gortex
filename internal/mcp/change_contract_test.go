//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/analysis"
)

func TestVerdictEscalation(t *testing.T) {
	require.Equal(t, verdictRefuse, escalate(verdictWarn, verdictRefuse))
	require.Equal(t, verdictWarn, escalate(verdictAllow, verdictWarn))
	require.Equal(t, verdictWarn, escalate(verdictWarn, verdictAllow))
	require.Equal(t, verdictRefuse, escalate(verdictRefuse, verdictWarn))

	require.Equal(t, verdictRefuse, verdictForSeverity("error"))
	require.Equal(t, verdictRefuse, verdictForSeverity("critical"))
	require.Equal(t, verdictWarn, verdictForSeverity("warn"))
	require.Equal(t, verdictAllow, verdictForSeverity("info"))
}

func TestClassifyChange(t *testing.T) {
	// rename-only with no broken callers -> structural
	structural := &prediction{step: &simulationStep{
		symbolsRenamed: []map[string]string{{"old": "a", "new": "b"}},
	}}
	require.Equal(t, "structural", classifyChange(structural))

	// config-only touched files -> runtime_drift
	cfg := &prediction{touchedFiles: []string{"deploy/values.yaml", "Dockerfile"}, changedIDs: []string{"x"}}
	require.Equal(t, "runtime_drift", classifyChange(cfg))

	// docs-only, no symbols -> metadata_only
	docs := &prediction{touchedFiles: []string{"README.md"}}
	require.Equal(t, "metadata_only", classifyChange(docs))

	// code change with symbols -> behavioral
	code := &prediction{touchedFiles: []string{"pkg/svc.go"}, changedIDs: []string{"pkg/svc.go::Foo"}}
	require.Equal(t, "behavioral", classifyChange(code))
}

func TestIsConfigFile(t *testing.T) {
	require.True(t, isConfigFile("a/b/values.yaml"))
	require.True(t, isConfigFile("Dockerfile"))
	require.True(t, isConfigFile("infra/main.tf"))
	require.False(t, isConfigFile("pkg/svc.go"))
	require.True(t, isDocFile("README.md"))
	require.False(t, isDocFile("svc.go"))
}

func TestBuildVerificationCommand(t *testing.T) {
	tests := []struct {
		name        string
		prediction  *prediction
		wantCommand string
		wantErr     string
	}{
		{
			name: "repo-relative Go file",
			prediction: &prediction{
				touchedFiles: []string{"internal/svc/svc.go"},
			},
			wantCommand: "go build ./internal/svc/... && go test -race ./internal/svc/...",
		},
		{
			name: "graph-qualified Go file",
			prediction: &prediction{
				touchedFiles: []string{"gortex/internal/mcp/change_contract.go"},
				verificationFiles: []verificationFile{{
					repoPrefix: "gortex",
					path:       "internal/mcp/change_contract.go",
				}},
			},
			wantCommand: "go build ./internal/mcp/... && go test -race ./internal/mcp/...",
		},
		{
			name: "graph-qualified Windows path",
			prediction: &prediction{
				touchedFiles: []string{`gortex\internal\mcp\change_contract.go`},
				verificationFiles: []verificationFile{{
					repoPrefix: "gortex",
					path:       `internal\mcp\change_contract.go`,
				}},
			},
			wantCommand: "go build ./internal/mcp/... && go test -race ./internal/mcp/...",
		},
		{
			name: "covering test path",
			prediction: &prediction{
				touchedFiles: []string{"gortex/internal/mcp/change_contract.go"},
				repoPrefixes: []string{"gortex"},
				impact: &analysis.ImpactResult{
					TestFiles: []string{"gortex/internal/mcp/change_contract_test.go"},
				},
			},
			wantCommand: "go test -race ./internal/mcp",
		},
		{
			name: "cross-repo impact keeps source repository command",
			prediction: &prediction{
				touchedFiles: []string{"internal/mcp/change_contract.go"},
				repoPrefixes: []string{"gortex"},
				impact: &analysis.ImpactResult{
					ByRepo: map[string][]analysis.ImpactEntry{
						"gortex":       {{RepoPrefix: "gortex"}},
						"gortex-cloud": {{RepoPrefix: "gortex-cloud"}},
					},
					TestFiles: []string{
						"gortex/internal/mcp/change_contract_test.go",
						"gortex-cloud/internal/client/client_test.go",
					},
				},
			},
			wantCommand: "go test -race ./internal/mcp",
		},
		{
			name: "repo-relative path starts with repository prefix",
			prediction: &prediction{
				touchedFiles: []string{"web/handler/handler.go"},
				repoPrefixes: []string{"web"},
			},
			wantCommand: "go build ./web/handler/... && go test -race ./web/handler/...",
		},
		{
			name: "multiple repositories",
			prediction: &prediction{
				touchedFiles: []string{"api/internal/api.go", "worker/internal/worker.go"},
				verificationFiles: []verificationFile{
					{repoPrefix: "api", path: "internal/api.go"},
					{repoPrefix: "worker", path: "internal/worker.go"},
				},
			},
			wantErr: "cannot synthesize one verification command for multiple repositories: api, worker",
		},
		{
			name:        "documentation only",
			prediction:  &prediction{touchedFiles: []string{"docs/guide.md"}},
			wantCommand: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, err := buildVerificationCommand(tt.prediction, nil)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantCommand, cmd)
		})
	}
}

func TestChangeContractRiskFloorPreservesStrongerEvidence(t *testing.T) {
	srv := &Server{}
	for _, tc := range []struct {
		risk       analysis.RiskLevel
		lowerBound bool
		want       string
	}{
		{riskUnknown, false, "medium"},
		{analysis.RiskLow, true, "medium"},
		{analysis.RiskHigh, true, "high"},
		{analysis.RiskCritical, true, "high"},
	} {
		p := &prediction{impact: &analysis.ImpactResult{Risk: tc.risk, LowerBound: tc.lowerBound}}
		got := srv.scoreChangeRisk(p)
		require.Equal(t, tc.want, got.Tier, "risk=%s lower_bound=%v", tc.risk, tc.lowerBound)
		require.Zero(t, got.Score, "a tier floor is not evidence of more callers")
	}
}

func TestChangeContractRiskScoreGrowsWithBlast(t *testing.T) {
	srv := &Server{}
	for _, tc := range []struct {
		blast, score int
		tier         string
	}{
		{1, 1, "low"},
		{30, 30, "low"},
		{90, 45, "medium"},
	} {
		p := &prediction{impact: &analysis.ImpactResult{Risk: analysis.RiskLow, TotalAffected: tc.blast}}
		got := srv.scoreChangeRisk(p)
		require.Equal(t, tc.score, got.Score, "blast %d", tc.blast)
		require.Equal(t, tc.tier, got.Tier, "blast %d", tc.blast)
	}
}

func TestChangeContractInferredSignaturesDoNotRaiseRisk(t *testing.T) {
	srv := &Server{}
	p := &prediction{source: "symbols", impact: &analysis.ImpactResult{
		Risk: analysis.RiskLow, TotalAffected: 40, InferredCount: 40, UnverifiedParameterType: true,
	}}
	env := srv.assembleEnvelope(t.Context(), p, nil)
	require.Equal(t, verdictAllow, env.Verdict)
	require.Equal(t, "low", env.Risk.Tier)
	require.False(t, env.Risk.LowerBound)
	require.Zero(t, env.Risk.Score)
	require.Zero(t, env.Risk.BlastSize)
	require.Equal(t, 40, env.Blast["total_affected"])
	require.Equal(t, 40, env.Blast["inferred_count"])
	require.Equal(t, true, env.Blast["unverified_parameter_type"])
	require.NotContains(t, env.StopCondition, "unverified parameter types")
	require.Len(t, env.Reasons, 1)
	require.Equal(t, "unverified_parameter_type", env.Reasons[0].Family)
	require.Equal(t, "info", env.Reasons[0].Severity)
}

func TestAssembleEnvelopeKeepsSingleRepoVerificationWithCrossRepoImpact(t *testing.T) {
	srv := &Server{}
	p := &prediction{
		source:       "diff",
		touchedFiles: []string{"internal/mcp/change_contract.go"},
		repoPrefixes: []string{"gortex"},
		impact: &analysis.ImpactResult{
			ByRepo: map[string][]analysis.ImpactEntry{
				"gortex":       {{RepoPrefix: "gortex"}},
				"gortex-cloud": {{RepoPrefix: "gortex-cloud"}},
			},
			TestFiles: []string{
				"gortex/internal/mcp/change_contract_test.go",
				"gortex-cloud/internal/client/client_test.go",
			},
		},
	}

	env := srv.assembleEnvelope(context.Background(), p, nil)
	require.Equal(t, verdictAllow, env.Verdict)
	require.Equal(t, "go test -race ./internal/mcp", env.VerificationCommand)
	require.Contains(t, env.StopCondition, "`go test -race ./internal/mcp` exits 0")
	for _, reason := range env.Reasons {
		require.NotEqual(t, "verification", reason.Family)
	}
}

func TestAssembleEnvelopeReportsMultiRepoVerificationRefusal(t *testing.T) {
	srv := &Server{}
	p := &prediction{
		source:       "symbols",
		touchedFiles: []string{"api/internal/api.go", "worker/internal/worker.go"},
		verificationFiles: []verificationFile{
			{repoPrefix: "api", path: "internal/api.go"},
			{repoPrefix: "worker", path: "internal/worker.go"},
		},
	}

	env := srv.assembleEnvelope(context.Background(), p, nil)
	require.Equal(t, verdictWarn, env.Verdict)
	require.Empty(t, env.VerificationCommand)

	var verificationReason *changeReason
	for i := range env.Reasons {
		if env.Reasons[i].Family == "verification" {
			verificationReason = &env.Reasons[i]
			break
		}
	}
	require.NotNil(t, verificationReason)
	require.Equal(t, "cannot synthesize one verification command for multiple repositories: api, worker", verificationReason.Message)
	require.Contains(t, env.StopCondition, "repository-scoped verification commands")
	require.Contains(t, env.StopCondition, "all commands exit 0")
}

func TestChangeContractTruncatedImpactWarnsWithoutHighRisk(t *testing.T) {
	srv, _ := setupNavServer(t)
	p := &prediction{source: "symbols", impact: &analysis.ImpactResult{
		Risk: analysis.RiskMedium, LowerBound: true, Truncated: true,
	}}
	env := srv.assembleEnvelope(t.Context(), p, nil)
	require.Equal(t, verdictWarn, env.Verdict)
	require.Equal(t, true, env.Blast["lower_bound"])
	require.NotContains(t, env.Blast, "pending")
	require.Len(t, env.Reasons, 1)
	require.Equal(t, "impact_incomplete", env.Reasons[0].Family)
	require.Equal(t, "warn", env.Reasons[0].Severity)
	require.NotContains(t, env.Reasons[0].Message, "save")
}

func TestChangeContractSymbolSource(t *testing.T) {
	srv, g := setupNavServer(t)
	startID := navFindMethod(t, g, "Start")

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"source":  "symbols",
		"symbols": startID,
	}
	res, err := srv.handleChangeContract(context.Background(), req)
	require.NoError(t, err)
	require.False(t, res.IsError, "change_contract errored: %s", toolResultText(res))

	var env changeEnvelope
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &env))

	require.Equal(t, "symbols", env.Source)
	require.Equal(t, "behavioral", env.Classification)
	require.NotEmpty(t, env.ChangedSymbols)
	require.Equal(t, startID, env.ChangedSymbols[0].ID)
	// A symbol set with no signature change and no guard rules never refuses
	// (refuse is reserved for correctness breakage); it may warn on risk.
	require.NotEqual(t, verdictRefuse, env.Verdict)
	require.NotEmpty(t, env.StopCondition)
	require.NotEmpty(t, env.Risk.Tier)
}

func TestChangeContractDiffSourceCleanTree(t *testing.T) {
	srv, _ := setupNavServer(t)
	// The temp repo isn't a git repo; the diff source should fail gracefully
	// (an error result, not a panic).
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"source": "symbols", "symbols": ""}
	res, err := srv.handleChangeContract(context.Background(), req)
	require.NoError(t, err)
	require.True(t, res.IsError, "empty symbol set should be a clean error")
}
