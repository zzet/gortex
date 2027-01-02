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

// Every workflow that runs for pull requests drops the run of an older commit
// once a new one is pushed, and cancel-closed.yml drops the runs of a pull
// request that is merged or closed. For that it has to list their groups.
func TestPullRequestRunsAreCancelledOnceOutdated(t *testing.T) {
	type concurrency struct {
		Group  string `yaml:"group"`
		Cancel string `yaml:"cancel-in-progress"`
	}
	read := func(path string, into any) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(data, into); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	dir := filepath.Join("..", "..", ".github", "workflows")
	paths, err := filepath.Glob(filepath.Join(dir, "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var groups []string
	for _, path := range paths {
		var workflow struct {
			Name        string               `yaml:"name"`
			On          map[string]yaml.Node `yaml:"on"`
			Concurrency concurrency          `yaml:"concurrency"`
		}
		read(path, &workflow)
		if _, ok := workflow.On["pull_request"]; !ok {
			continue
		}
		if got, want := workflow.Concurrency.Cancel, "${{ github.event_name == 'pull_request' }}"; got != want {
			t.Errorf("%s cancel-in-progress = %q, want %q", path, got, want)
		}
		name, key, _ := strings.Cut(workflow.Concurrency.Group, "-${{ ")
		if name == "${{ github.workflow }}" {
			name = workflow.Name
		}
		// In ci.yml the group of unrelated labels comes before the number.
		key = strings.TrimPrefix(key, ciUnrelatedLabel+" && format('label-{0}', github.run_id) || ")
		if name == "" || !strings.HasPrefix(key, "github.event.pull_request.number ") {
			t.Errorf("%s concurrency group = %q, want one group per pull request", path, workflow.Concurrency.Group)
		}
		groups = append(groups, name)
	}

	var closed struct {
		On map[string]struct {
			Types []string `yaml:"types"`
		} `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Permissions map[string]string `yaml:"permissions"`
			Concurrency concurrency       `yaml:"concurrency"`
			Strategy    struct {
				Matrix map[string][]string `yaml:"matrix"`
			} `yaml:"strategy"`
			Steps []map[string]string `yaml:"steps"`
		} `yaml:"jobs"`
	}
	read(filepath.Join(dir, "cancel-closed.yml"), &closed)
	if len(closed.On) != 1 || !slices.Equal(closed.On["pull_request_target"].Types, []string{"closed"}) {
		t.Errorf("cancel-closed.yml must run for closed pull requests only: %+v", closed.On)
	}
	job := closed.Jobs["cancel"]
	if want := (concurrency{"${{ matrix.group }}-${{ github.event.pull_request.number }}", "true"}); job.Concurrency != want {
		t.Errorf("cancel-closed.yml concurrency = %+v, want %+v", job.Concurrency, want)
	}
	listed := job.Strategy.Matrix["group"]
	slices.Sort(groups)
	slices.Sort(listed)
	if !slices.Equal(listed, groups) {
		t.Errorf("cancel-closed.yml lists the groups %q, the pull request workflows use %q", listed, groups)
	}
	// This event runs with the repository's rights: take none, and run nothing
	// that comes from the pull request.
	if len(closed.Jobs) != 1 || closed.Permissions == nil || len(closed.Permissions)+len(job.Permissions) != 0 {
		t.Errorf("cancel-closed.yml must have one job and no token permissions: %v, %+v", closed.Permissions, closed.Jobs)
	}
	for _, step := range job.Steps {
		if len(step) != 1 || step["run"] == "" || strings.Contains(step["run"], "${{") {
			t.Errorf("cancel-closed.yml must only run fixed text: %v", step)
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
	Env         map[string]string `yaml:"env"`
	Concurrency struct {
		Group string `yaml:"group"`
	} `yaml:"concurrency"`
	Jobs map[string]struct {
		Name  string            `yaml:"name"`
		Uses  string            `yaml:"uses"`
		With  map[string]string `yaml:"with"`
		If    string            `yaml:"if"`
		Needs yaml.Node         `yaml:"needs"`
		Steps []struct {
			If   string            `yaml:"if"`
			Uses string            `yaml:"uses"`
			With map[string]string `yaml:"with"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

func readCIJobs(t *testing.T) workflowJobs {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow workflowJobs
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow
}

func TestCICacheWriters(t *testing.T) {
	workflow := readCIJobs(t)
	const trusted = "${{ github.ref == 'refs/heads/main' && (github.event_name == 'push' || github.event_name == 'schedule') }}"
	if got := workflow.Env["CI_CACHE_WRITE"]; got != trusted {
		t.Errorf("cache writes must be restricted to pushes and schedules on main, got %q", got)
	}

	// Inspect every action after resolving YAML aliases. A guarded save in one
	// job does not prevent setup-go or another job from saving on a PR miss.
	writers := make(map[string]string)
	for name, job := range workflow.Jobs {
		var restoreKey string
		for _, step := range job.Steps {
			action, _, _ := strings.Cut(step.Uses, "@")
			switch action {
			case "actions/setup-go":
				if step.With["cache"] != "false" {
					t.Errorf("%s: setup-go can save a PR cache on a miss", name)
				}
			case "actions/cache":
				t.Errorf("%s: combined restore/save can publish a PR cache", name)
			case "actions/cache/restore":
				restoreKey = step.With["key"]
			case "actions/cache/save":
				family, _, _ := strings.Cut(restoreKey, "${{")
				writers[name] = family
				want := "success() && env.CI_CACHE_WRITE == 'true' && steps.restore-go-cache.outputs.cache-hit != 'true'"
				if name == "test" {
					want = "!cancelled() && steps.test.outcome != 'skipped' && steps.restore-test-cache.outputs.cache-hit != 'true' && env.CI_CACHE_WRITE == 'true' && (matrix.partition == 'mcp' || matrix.partition == 'mcp:1/2')"
				}
				if step.If != want {
					t.Errorf("%s: unsafe cache save condition %q", name, step.If)
				}
			case "golangci/golangci-lint-action":
				if step.With["skip-cache"] != "true" && step.With["skip-save-cache"] != "${{ env.CI_CACHE_WRITE != 'true' || job.status != 'success' }}" {
					t.Errorf("%s: lint can publish from an untrusted or unsuccessful job", name)
				}
			}
		}
	}
	want := map[string]string{"plan": "go-plan-", "build-native": "go-build-", "build-linux-static": "go-build-", "test": "go-test-"}
	if !maps.Equal(writers, want) {
		t.Errorf("Go cache producers = %v, want %v", writers, want)
	}
}

func TestUnrelatedLabelsDoNoCIWorkAndCannotCancelOrMaskTheRun(t *testing.T) {
	workflow := readCIJobs(t)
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
	// always() would keep a cancelled run waiting for a machine, and with it the
	// next run of the pull request.
	if gate.If != "${{ !cancelled() }}" || len(gate.Steps) < 2 || gate.Steps[0].If != "${{ !("+ciLabelGate+") }}" {
		t.Fatalf("gate job must run and announce skipped label runs: %+v", gate)
	}
	if len(gate.Steps) < 3 || gate.Steps[1].If != "("+ciLabelGate+") && needs.security-preflight.result != 'success'" {
		t.Fatal("the aggregate must refuse failed security before running candidate code")
	}
	for i, step := range gate.Steps[2:] {
		if step.If != "("+ciLabelGate+") && needs.security-preflight.result == 'success'" {
			t.Errorf("gate step %d must follow security and skip unrelated labels: if=%q", i+2, step.If)
		}
	}
}

func TestTestWorkflowsRequireSecurityPreflight(t *testing.T) {
	executors := map[string][]string{
		"ci.yml":             {"plan", "parser-stress"},
		"skill-drift.yml":    {"skill-drift"},
		"init-smoke.yml":     {"dry-run"},
		"install-script.yml": {"posix-syntax", "powershell-syntax"},
		"homebrew-cask.yml":  {"validate"},
		"perf-gate.yml":      {"readiness", "smoke", "nightly-reference", "nightly-mac"},
		"perf-main.yml":      {"main-linux-arm64"},
		"edit-loop-gate.yml": {"smoke", "nightly"},
		"bench-arm.yml":      {"bench-arm64", "bench-amd64", "performance", "acceptance-helpers", "acceptance-native", "acceptance-native-windows"},
	}
	for name, jobs := range executors {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
			if err != nil {
				t.Fatal(err)
			}
			var workflow workflowJobs
			if err := yaml.Unmarshal(data, &workflow); err != nil {
				t.Fatal(err)
			}
			if got := workflow.Jobs["security-preflight"].Uses; got != "./.github/workflows/test-security-preflight.yml" {
				t.Errorf("preflight workflow = %q", got)
			}
			for _, key := range jobs {
				if got := workflow.Jobs[key].Needs.Value; got != "security-preflight" {
					t.Errorf("%s needs %q, want security-preflight", key, got)
				}
			}
		})
	}
}

func TestRevisionComparisonRequiresSecurityOnBothInputs(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "prefix-bench-arm.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow workflowJobs
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var goVersion string
	for _, step := range workflow.Jobs["compare"].Steps {
		if strings.HasPrefix(step.Uses, "actions/setup-go@") {
			goVersion = step.With["go-version"]
		}
	}
	if goVersion == "" {
		t.Fatal("comparison must pin its Go version")
	}
	for _, side := range []string{"before", "after"} {
		job := workflow.Jobs["security-"+side]
		if job.Uses != "./.github/workflows/test-security-preflight.yml" || job.With["revision"] != "${{ inputs."+side+"_sha }}" {
			t.Errorf("the %s revision must go through security", side)
		}
		if job.With["go_version"] != goVersion {
			t.Errorf("the %s revision must use Go %s for security and comparison", side, goVersion)
		}
	}
	var needs []string
	requirements := workflow.Jobs["compare"].Needs
	if err := requirements.Decode(&needs); err != nil || !slices.Equal(needs, []string{"security-before", "security-after"}) {
		t.Fatalf("comparison must wait for both security checks: needs=%v err=%v", needs, err)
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

// A default pull request plans no macOS rows, so the macOS build must not
// run either: build-native takes its macOS row from the plan's decision.
func TestCIMacOSBuildFollowsThePlanDecision(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			If       string    `yaml:"if"`
			Needs    yaml.Node `yaml:"needs"`
			RunsOn   yaml.Node `yaml:"runs-on"`
			Strategy struct {
				// The test job's matrix is an expression, not a map.
				Matrix yaml.Node `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	build := workflow.Jobs["build-native"]
	if build.Needs.Value != "plan" {
		t.Fatalf("build-native must wait for the plan's macOS decision: needs=%q", build.Needs.Value)
	}
	// A fixed runner here would ignore the matrix and allocate macOS anyway.
	if build.RunsOn.Value != "${{ matrix.os }}" {
		t.Fatalf("build-native runs on %q, not on its matrix OS", build.RunsOn.Value)
	}
	var matrix struct {
		OS yaml.Node `yaml:"os"`
	}
	if err := build.Strategy.Matrix.Decode(&matrix); err != nil {
		t.Fatal(err)
	}
	want := `${{ fromJSON(needs.plan.outputs.macos == 'true' && '["macos-latest", "windows-latest"]' || '["windows-latest"]') }}`
	if matrix.OS.Kind != yaml.ScalarNode || matrix.OS.Value != want {
		t.Fatalf("build-native OS matrix = %q, want %q", matrix.OS.Value, want)
	}
	// Skipping with the plan replaces the label gate: an unrelated label
	// skips the plan, and with it this job. Its own condition only leaves out
	// changes that no product build covers.
	if build.If != "needs.plan.outputs.scope != 'docs-only' && needs.plan.outputs.scope != 'bench-only'" {
		t.Fatalf("build-native has its own condition: %q", build.If)
	}
}
