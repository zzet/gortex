package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/citest"
)

// A push to main whose macOS rows GitHub never handed a runner.
func mainPushNeeds() map[string]ciNeed {
	needs := affectedPRNeeds()
	needs["plan"].Outputs["mode"] = "full"
	needs["plan"].Outputs["macos"] = "true"
	needs["plan"].Outputs["benchmark"] = "skip"
	needs["plan"].Outputs["benchmark_reason"] = citest.BenchmarkNonPRReason
	needs["smoke"] = ciNeed{Result: "skipped"}
	needs["benchmark"] = ciNeed{Result: "skipped"}
	return needs
}

func ranJob(name, conclusion string) runJob {
	j := runJob{Name: name, Conclusion: conclusion, RunnerName: "GitHub Actions 1"}
	j.Steps = append(j.Steps, struct {
		Name string `json:"name"`
	}{"Set up job"})
	return j
}

func unacquiredJob(name string) runJob {
	return runJob{Name: name, Conclusion: "cancelled", Labels: []string{"macos-latest"}}
}

func gate(t *testing.T, needs map[string]ciNeed, jobs listJobs) (int, string, string) {
	t.Helper()
	payload, err := json.Marshal(needs)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := runWithJobs(string(payload), "push", jobs, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestCIResultToleratesOnlyMacOSRowsThatNeverGotARunner(t *testing.T) {
	healthy := []runJob{
		ranJob("test (ubuntu-24.04, rest)", "success"),
		ranJob("test (windows-latest, rest)", "success"),
		ranJob("test (macos-latest, rest)", "success"),
		ranJob("build-native (windows-latest)", "success"),
	}
	for _, tc := range []struct {
		name    string
		needs   func(map[string]ciNeed)
		extra   []runJob
		listErr error
		want    string // empty: the gate passes with a warning
	}{
		{name: "test and build-native rows never acquired",
			needs: func(n map[string]ciNeed) {
				n["test"] = ciNeed{Result: "cancelled"}
				n["build-native"] = ciNeed{Result: "failure"}
			},
			extra: []runJob{unacquiredJob("test (macos-latest, store)"), unacquiredJob("build-native (macos-latest)")}},
		{name: "a macOS row that ran and failed",
			needs: func(n map[string]ciNeed) { n["test"] = ciNeed{Result: "failure"} },
			extra: []runJob{unacquiredJob("test (macos-latest, store)"), ranJob("test (macos-latest, mcp)", "failure")},
			want:  "test must be success"},
		{name: "a macOS row cancelled after it started",
			needs: func(n map[string]ciNeed) { n["test"] = ciNeed{Result: "cancelled"} },
			extra: []runJob{ranJob("test (macos-latest, mcp)", "cancelled")},
			want:  "test must be success"},
		{name: "a Linux row that never got a runner",
			needs: func(n map[string]ciNeed) { n["test"] = ciNeed{Result: "cancelled"} },
			extra: []runJob{{Name: "test (ubuntu-24.04, store)", Conclusion: "cancelled", Labels: []string{"ubuntu-24.04"}}},
			want:  "test must be success"},
		{name: "a failed need with no unacquired row",
			needs: func(n map[string]ciNeed) { n["test"] = ciNeed{Result: "failure"} },
			want:  "test must be success"},
		{name: "other gated jobs stay strict",
			needs: func(n map[string]ciNeed) { n["lint"] = ciNeed{Result: "cancelled"} },
			extra: []runJob{unacquiredJob("lint")},
			want:  "lint must be success"},
		{name: "an unreadable job list",
			needs:   func(n map[string]ciNeed) { n["test"] = ciNeed{Result: "cancelled"} },
			listErr: errors.New("HTTP 403"),
			want:    "test must be success (job list unavailable: HTTP 403)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			needs := mainPushNeeds()
			tc.needs(needs)
			jobs := append(append([]runJob{}, healthy...), tc.extra...)
			code, stdout, stderr := gate(t, needs, func() ([]runJob, error) { return jobs, tc.listErr })
			if tc.want == "" {
				if code != 0 || stderr != "" || !strings.Contains(stdout, "::warning::") || !strings.Contains(stdout, "All required CI checks passed") {
					t.Fatalf("gate must pass with a warning: exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
				}
				for _, row := range []string{"test (macos-latest, store)", "build-native (macos-latest)"} {
					if !strings.Contains(stdout, row) {
						t.Errorf("warning does not name %q:\n%s", row, stdout)
					}
				}
				return
			}
			if code == 0 || !strings.Contains(stderr, "CI result: "+tc.want) {
				t.Fatalf("gate must reject for %q: exit=%d\nstdout=%s\nstderr=%s", tc.want, code, stdout, stderr)
			}
		})
	}
}

func TestActionsJobsPagesTheCurrentAttempt(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		if r.Header.Get("Authorization") != "Bearer tkn" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		page := r.URL.Query().Get("page")
		jobs := []runJob{{Name: "job-" + page}}
		if err := json.NewEncoder(w).Encode(map[string]any{"total_count": 2, "jobs": jobs}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	env := map[string]string{"GITHUB_API_URL": srv.URL, "GITHUB_REPOSITORY": "o/r", "GITHUB_RUN_ID": "7", "GITHUB_RUN_ATTEMPT": "2", "GITHUB_TOKEN": "tkn"}
	list := actionsJobs(func(k string) string { return env[k] }, srv.Client())
	jobs, err := list()
	if err != nil || len(jobs) != 2 || jobs[0].Name != "job-1" || jobs[1].Name != "job-2" {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	if want := "/repos/o/r/actions/runs/7/attempts/2/jobs?per_page=100&page=1"; paths[0] != want {
		t.Fatalf("first request %q, want %q", paths[0], want)
	}
	env["GITHUB_TOKEN"] = "bad"
	if _, err := actionsJobs(func(k string) string { return env[k] }, srv.Client())(); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("unauthorized list must fail, got %v", err)
	}
	delete(env, "GITHUB_TOKEN")
	if actionsJobs(func(k string) string { return env[k] }, srv.Client()) != nil {
		t.Fatal("without a token the gate must stay strict")
	}
}
