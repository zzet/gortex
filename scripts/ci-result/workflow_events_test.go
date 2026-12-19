package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflowEventContract struct {
	On          map[string]yaml.Node `yaml:"on"`
	Permissions map[string]string    `yaml:"permissions"`
	Jobs        map[string]struct {
		Permissions map[string]string `yaml:"permissions"`
	} `yaml:"jobs"`
	Concurrency struct {
		Group  string `yaml:"group"`
		Cancel string `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
}

func readWorkflowEvents(t *testing.T, name string) workflowEventContract {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	var workflow workflowEventContract
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow
}

func TestCodeChecksRunForEveryPullRequestBase(t *testing.T) {
	for _, name := range []string{"ci.yml", "security.yml"} {
		t.Run(name, func(t *testing.T) {
			workflow := readWorkflowEvents(t, name)
			event, ok := workflow.On["pull_request"]
			if !ok {
				t.Fatal("normal pull request checks are absent")
			}
			var filters map[string]yaml.Node
			if err := event.Decode(&filters); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"branches", "branches-ignore"} {
				if _, filtered := filters[key]; filtered {
					t.Errorf("%s restricts PR bases with %s; dependency-base PR heads receive no checks", name, key)
				}
			}
		})
	}
}

// Pushes to one branch share a group, so a newer push replaces the older
// pending run instead of queueing another full matrix. Only pull request runs
// are cancelled while running; a running main run always finishes.
func TestMainPushRunsShareOneGroupAndFinishOnceStarted(t *testing.T) {
	// ci.yml puts the unrelated-label group in front of the same
	// pull-request-or-branch fallback (see TestUnrelatedLabelsDoNoCIWork...).
	for name, want := range map[string]string{
		"ci.yml":       "${{ github.workflow }}-${{ " + ciUnrelatedLabel + " && format('label-{0}', github.run_id) || github.event.pull_request.number || github.event_name == 'schedule' && format('nightly-{0}', github.ref) || github.event_name == 'workflow_dispatch' && format('dispatch-{0}', github.run_id) || github.ref }}",
		"security.yml": "${{ github.workflow }}-${{ github.event.pull_request.number || github.ref }}",
	} {
		workflow := readWorkflowEvents(t, name)
		if got := workflow.Concurrency.Group; got != want {
			t.Errorf("%s concurrency group = %q, want %q", name, got, want)
		}
		if got, want := workflow.Concurrency.Cancel, "${{ github.event_name == 'pull_request' }}"; got != want {
			t.Errorf("%s cancel-in-progress = %q, want %q", name, got, want)
		}
	}
}

func TestCodeTriggerChangePreservesPushAndMeasurementBoundaries(t *testing.T) {
	for _, name := range []string{"ci.yml", "security.yml"} {
		workflow := readWorkflowEvents(t, name)
		event, ok := workflow.On["push"]
		if !ok {
			t.Fatal("missing main push checks")
		}
		var push struct {
			Branches []string `yaml:"branches"`
		}
		if err := event.Decode(&push); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(push.Branches, []string{"main"}) {
			t.Errorf("%s changed push scope: %v", name, push.Branches)
		}
		if _, trusted := workflow.On["pull_request_target"]; trusted {
			t.Fatal("untrusted PR source must not switch to target-context execution")
		}
		var request struct {
			Types []string `yaml:"types"`
		}
		event = workflow.On["pull_request"]
		if err := event.Decode(&request); err != nil {
			t.Fatal(err)
		}
		if name == "ci.yml" && !slices.Equal(request.Types, []string{"opened", "synchronize", "reopened", "labeled", "unlabeled"}) {
			t.Fatalf("CI PR activity types changed: %v", request.Types)
		}
		if name == "security.yml" {
			if len(request.Types) != 0 {
				t.Fatal("security must retain its default PR activity types")
			}
			if !maps.Equal(workflow.Permissions, map[string]string{"contents": "read"}) {
				t.Fatalf("security token permissions changed: %v", workflow.Permissions)
			}
			// Only the job that uploads SARIF may write security events.
			for job, contract := range workflow.Jobs {
				want := map[string]string(nil)
				if job == "trivy-fs" {
					want = map[string]string{"contents": "read", "security-events": "write"}
				}
				if !maps.Equal(contract.Permissions, want) {
					t.Fatalf("security job %s token permissions changed: %v", job, contract.Permissions)
				}
			}
		}
	}
	// Performance measurement keeps its separate opt-in main-base contract.
	perf := readWorkflowEvents(t, "perf-gate.yml")
	var request struct {
		Branches []string `yaml:"branches"`
	}
	event := perf.On["pull_request"]
	if err := event.Decode(&request); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(request.Branches, []string{"main"}) {
		t.Fatalf("performance trigger scope changed: %v", request.Branches)
	}
}

// ciLabelGate admits every non-label event and the two labels that change the
// plan. Each job that does work carries it or needs a job that does.
const (
	ciLabelGate      = "(github.event.action != 'labeled' && github.event.action != 'unlabeled') || github.event.label.name == 'ci:macos' || github.event.label.name == 'ci:full'"
	ciUnrelatedLabel = "(github.event.action == 'labeled' || github.event.action == 'unlabeled') && github.event.label.name != 'ci:macos' && github.event.label.name != 'ci:full'"
)

type workflowJobs struct {
	Concurrency struct {
		Group string `yaml:"group"`
	} `yaml:"concurrency"`
	Jobs map[string]struct {
		Name  string    `yaml:"name"`
		If    string    `yaml:"if"`
		Needs yaml.Node `yaml:"needs"`
		Steps []struct {
			If string `yaml:"if"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func TestUnrelatedLabelsDoNoCIWorkAndCannotCancelOrMaskTheRun(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow workflowJobs
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	// An unrelated label runs in a group of its own: it neither cancels the
	// PR's running CI nor replaces its pending run.
	wantGroup := "${{ github.workflow }}-${{ " + ciUnrelatedLabel + " && format('label-{0}', github.run_id) || github.event.pull_request.number || github.event_name == 'schedule' && format('nightly-{0}', github.ref) || github.event_name == 'workflow_dispatch' && format('dispatch-{0}', github.run_id) || github.ref }}"
	if workflow.Concurrency.Group != wantGroup {
		t.Errorf("concurrency group = %q, want %q", workflow.Concurrency.Group, wantGroup)
	}
	for name, job := range workflow.Jobs {
		var needs []string
		if job.Needs.Kind == yaml.SequenceNode {
			_ = job.Needs.Decode(&needs)
		} else if job.Needs.Value != "" {
			needs = []string{job.Needs.Value}
		}
		switch name {
		case "parser-stress", "ci-result":
			continue // manual-only, and the gate job checked below
		}
		if !strings.Contains(job.If, ciLabelGate) && !slices.Contains(needs, "plan") {
			t.Errorf("job %s does work for every label: if=%q needs=%v", name, job.If, needs)
		}
	}
	gate := workflow.Jobs["ci-result"]
	if want := "${{ " + ciUnrelatedLabel + " && 'CI label event (no work)' || 'CI result' }}"; gate.Name != want {
		t.Errorf("an unrelated label run must not post a CI result check: name=%q", gate.Name)
	}
	if gate.If != "always()" || len(gate.Steps) < 2 || gate.Steps[0].If != "${{ !("+ciLabelGate+") }}" {
		t.Fatalf("gate job must run and announce skipped label runs: %+v", gate)
	}
	for i, step := range gate.Steps[1:] {
		if step.If != ciLabelGate {
			t.Errorf("gate step %d runs for unrelated labels: if=%q", i+1, step.If)
		}
	}
}

// The nightly run is the deep run a plain push leaves to later: the macOS
// watcher race job and the bench harness tests.
func TestCINightlyDeepRunIsScheduled(t *testing.T) {
	workflow := readWorkflowEvents(t, "ci.yml")
	event, ok := workflow.On["schedule"]
	if !ok {
		t.Fatal("ci.yml has no nightly schedule")
	}
	var crons []struct {
		Cron string `yaml:"cron"`
	}
	if err := event.Decode(&crons); err != nil {
		t.Fatal(err)
	}
	if len(crons) != 1 || len(strings.Fields(crons[0].Cron)) != 5 {
		t.Fatalf("want one five-field cron, got %+v", crons)
	}
	if _, ok := workflow.On["workflow_dispatch"]; !ok {
		t.Fatal("manual deep runs are not available")
	}
}

type workflowStep struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

// The indexer shards compile their test binary in a prebuild step, share it
// before testing, and run the binary the step left. macOS logs its memory
// around the build and the tests.
func TestCITestJobSharesTheIndexerBinaryBeforeTesting(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Permissions map[string]string `yaml:"permissions"`
			Steps       []workflowStep    `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs["test"]
	// Polling this run's artifacts needs actions: read; checkout needs contents.
	if !maps.Equal(job.Permissions, map[string]string{"contents": "read", "actions": "read"}) {
		t.Fatalf("test job permissions = %v", job.Permissions)
	}
	index := func(match func(workflowStep) bool) int {
		return slices.IndexFunc(job.Steps, match)
	}
	prebuild := index(func(s workflowStep) bool { return s.ID == "prebuild" })
	upload := index(func(s workflowStep) bool { return s.If == "steps.prebuild.outputs.upload == 'true'" })
	test := index(func(s workflowStep) bool { return s.ID == "test" })
	if prebuild < 0 || prebuild >= upload || upload >= test {
		t.Fatalf("want prebuild, share, test in order: %d %d %d", prebuild, upload, test)
	}
	if got := job.Steps[prebuild].If; got != "startsWith(matrix.partition, 'indexer:')" {
		t.Errorf("prebuild runs outside the indexer shards: if=%q", got)
	}
	if job.Steps[prebuild].Env["GITHUB_TOKEN"] != "${{ github.token }}" {
		t.Error("the prebuild step cannot list this run's artifacts without the token")
	}
	share := job.Steps[upload]
	if !strings.HasPrefix(share.Uses, "actions/upload-artifact@") || share.With["path"] != "${{ steps.prebuild.outputs.dir }}" ||
		share.With["overwrite"] != "true" || share.With["retention-days"] != "1" || share.With["if-no-files-found"] != "error" {
		t.Errorf("share step = %+v", share)
	}
	if job.Steps[test].Env["TEST_PREBUILT"] != "${{ steps.prebuild.outputs.dir }}" {
		t.Error("the test step does not run the shared binary")
	}
	probes := []int{}
	for i, step := range job.Steps {
		if strings.Contains(step.Run, "scripts/ci-memory-probe.sh") {
			probes = append(probes, i)
			if !strings.Contains(step.If, "runner.os == 'macOS'") {
				t.Errorf("memory probe %q runs outside macOS: if=%q", step.Name, step.If)
			}
		}
	}
	if len(probes) != 3 || probes[0] > prebuild || probes[1] < upload || probes[1] > test || probes[2] < test ||
		!strings.Contains(job.Steps[probes[2]].If, "always()") {
		t.Fatalf("want memory probes before the build, after it and after the tests (even on failure): %v", probes)
	}
}
