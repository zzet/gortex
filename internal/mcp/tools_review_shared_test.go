package mcp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// siblingDiffGitRepo creates a git repo with a base commit and a HEAD commit
// that mutates three Go files in two packages, so the changeset has several
// changed files. Returns the repo root and the relative paths of the changed
// files (focus + two siblings).
func siblingDiffGitRepo(t *testing.T) (root, fileA, fileB, fileC string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	run("config", "diff.mnemonicPrefix", "false")
	run("config", "diff.noprefix", "false")

	// '/'-spelled on every platform: these are repo-relative paths, which is
	// what git prints, what the graph keys file nodes under, and what the
	// review handlers compare. filepath.Join here would build a third
	// spelling that matches neither on Windows.
	fileA = "internal/alpha/a.go"
	fileB = "internal/alpha/b.go"
	fileC = "internal/beta/c.go"
	write := func(rel, src string) {
		abs := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
	}
	write(fileA, "package alpha\n\nfunc Alpha() int {\n\treturn 1\n}\n")
	write(fileB, "package alpha\n\nfunc Beta() int {\n\treturn 2\n}\n")
	write(fileC, "package beta\n\nfunc Gamma() int {\n\treturn 3\n}\n")
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	// HEAD commit mutates the body of every function so all three files change.
	write(fileA, "package alpha\n\nfunc Alpha() int {\n\tx := 1\n\treturn x\n}\n")
	write(fileB, "package alpha\n\nfunc Beta() int {\n\ty := 2\n\treturn y\n}\n")
	write(fileC, "package beta\n\nfunc Gamma() int {\n\tz := 3\n\treturn z\n}\n")
	run("add", ".")
	run("commit", "-m", "change")
	return dir, fileA, fileB, fileC
}

// indexedSiblingServer indexes the repo and builds a server over it.
func indexedSiblingServer(t *testing.T, dir string) *Server {
	t.Helper()
	g := graph.New()
	reg := testRegistry()
	idx := indexer.New(g, reg, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()
	return srv
}

// reviewGitRepo creates a git repo whose HEAD commit introduces a function with
// a planted review-rule violation: an inverted error check
// (`if err == nil { return err }`) that the go-inverted-err-check detector flags
// at error severity. Returns the repo root and the changed file path.
func reviewGitRepo(t *testing.T) (root, file string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "t@t")
	run("config", "user.name", "t")
	run("config", "diff.noprefix", "false")

	file = "internal/svc/handler.go"
	write := func(rel, src string) {
		abs := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o755))
		require.NoError(t, os.WriteFile(abs, []byte(src), 0o644))
	}
	write(file, "package svc\n\nfunc Load() error {\n\treturn nil\n}\n")
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")

	// HEAD commit rewrites Load to carry the inverted err-check bug.
	write(file, "package svc\n\nimport \"errors\"\n\n"+
		"func Load() error {\n"+
		"\terr := errors.New(\"boom\")\n"+
		"\tif err == nil {\n"+
		"\t\treturn err\n"+
		"\t}\n"+
		"\treturn nil\n"+
		"}\n")
	run("add", ".")
	run("commit", "-m", "change")
	return dir, file
}

func callReview(t *testing.T, srv *Server, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "review"
	req.Params.Arguments = args
	res, err := srv.handleReview(t.Context(), req)
	require.NoError(t, err)
	return res
}

type reviewOut struct {
	Verdict  string `json:"verdict"`
	Summary  string `json:"summary"`
	Total    int    `json:"total"`
	Comments []struct {
		File        string `json:"file"`
		Line        int    `json:"line"`
		Severity    string `json:"severity"`
		Message     string `json:"message"`
		Rule        string `json:"rule"`
		Category    string `json:"category"`
		Source      string `json:"source"`
		IdentityKey string `json:"identity_key"`
	} `json:"comments"`
	FileRisk []struct {
		File     string `json:"file"`
		Risk     string `json:"risk"`
		Findings int    `json:"findings"`
	} `json:"file_risk"`
	Depth string `json:"depth"`
	Gate  struct {
		Input           int `json:"input"`
		Kept            int `json:"kept"`
		BelowConfidence int `json:"below_confidence"`
		BelowSeverity   int `json:"below_severity"`
	} `json:"gate"`
	Cost *struct {
		InputTokens  int     `json:"input_tokens"`
		OutputTokens int     `json:"output_tokens"`
		USD          float64 `json:"usd"`
		Estimated    bool    `json:"estimated"`
		ElapsedMs    int64   `json:"elapsed_ms"`
	} `json:"cost"`
}

func decodeReview(t *testing.T, res *mcplib.CallToolResult) reviewOut {
	t.Helper()
	require.False(t, res.IsError, "errored: %v", res)
	var out reviewOut
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
	return out
}

func callReviewPack(t *testing.T, srv *Server, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = "review_pack"
	req.Params.Arguments = args
	res, err := srv.handleReviewPack(t.Context(), req)
	require.NoError(t, err)
	return res
}

type reviewPackOut struct {
	Verdict        string `json:"verdict"`
	Summary        string `json:"summary"`
	Total          int    `json:"total"`
	ChangedSymbols []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Class string `json:"class"`
		Risk  string `json:"risk"`
	} `json:"changed_symbols"`
	FileRisk []struct {
		File     string `json:"file"`
		Risk     string `json:"risk"`
		Findings int    `json:"findings"`
	} `json:"file_risk"`
	Findings []struct {
		File     string `json:"file"`
		Line     int    `json:"line"`
		Severity string `json:"severity"`
		Rule     string `json:"rule"`
		Source   string `json:"source"`
	} `json:"findings"`
	Guards []struct {
		RuleName string `json:"rule_name"`
		Kind     string `json:"kind"`
	} `json:"guards"`
	TestTargets         []string `json:"test_targets"`
	VerificationCommand string   `json:"verification_command"`
	Receipt             struct {
		RiskTier       string `json:"risk_tier"`
		NextSafeAction string `json:"next_safe_action"`
		MergeBlocker   bool   `json:"merge_blocker"`
		BlockerReason  string `json:"blocker_reason"`
		AffectedCount  int    `json:"affected_count"`
		TopFactors     []struct {
			Axis  string  `json:"axis"`
			Score float64 `json:"score"`
		} `json:"top_factors"`
	} `json:"receipt"`
	Pack *struct {
		Changed []struct {
			ID   string `json:"id"`
			Diff string `json:"diff"`
		} `json:"changed"`
	} `json:"pack"`
}

func decodeReviewPack(t *testing.T, res *mcplib.CallToolResult) reviewPackOut {
	t.Helper()
	require.False(t, res.IsError, "errored: %v", res)
	var out reviewPackOut
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].(mcplib.TextContent).Text), &out))
	return out
}
