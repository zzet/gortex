// Command load measures a private Gortex daemon over its public socket protocol.
package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"time"
)

const reportVersion = 1

// Metric never represents missing observations as zero. Zero is a measurement;
// unavailable values have a reason and encode as JSON null.
type Metric struct {
	Value  *float64 `json:"value"`
	Unit   string   `json:"unit"`
	Reason string   `json:"reason"`
}

func measured(value float64, unit string) Metric { return Metric{Value: &value, Unit: unit} }
func unavailable(unit, reason string) Metric     { return Metric{Unit: unit, Reason: reason} }

type Distribution struct {
	Count int    `json:"count"`
	P50   Metric `json:"p50"`
	P95   Metric `json:"p95"`
	P99   Metric `json:"p99"`
	Max   Metric `json:"max"`
}

func distribution(values []float64, unit string) Distribution {
	d := Distribution{Count: len(values)}
	if len(values) == 0 {
		d.P50 = unavailable(unit, "no completed observations")
		d.P95, d.P99, d.Max = d.P50, d.P50, d.P50
		return d
	}
	v := slices.Clone(values)
	slices.Sort(v)
	quantile := func(p float64) Metric {
		return measured(v[max(0, int(math.Ceil(p*float64(len(v))))-1)], unit)
	}
	d.P50, d.P95, d.P99, d.Max = quantile(.50), quantile(.95), quantile(.99), quantile(1)
	return d
}

type Corpus struct {
	Label                  string `json:"label"`
	Source                 string `json:"source"`
	Commit                 string `json:"commit"`
	File                   string `json:"file"`
	Symbol                 string `json:"symbol"`
	Query                  string `json:"query"`
	EditTemplate           string `json:"edit_template"`
	EditAnchor             string `json:"edit_anchor"`
	EditTool               string `json:"edit_tool,omitempty"`
	EditOutput             string `json:"edit_output,omitempty"`
	EditExpect             string `json:"edit_expect,omitempty"`
	EditSender             string `json:"edit_sender,omitempty"`
	EditKind               string `json:"edit_kind,omitempty"`
	EditCallee             string `json:"edit_callee,omitempty"`
	EditBeforeTemplate     string `json:"edit_before_template,omitempty"`
	EditDestination        string `json:"edit_destination,omitempty"`
	EditDestinationContent string `json:"edit_destination_content,omitempty"`
	EditInitialContent     string `json:"edit_initial_content,omitempty"`
	ProposedSignature      string `json:"proposed_signature"`
}

type Host struct {
	Machine      string            `json:"machine"`
	OS           string            `json:"os"`
	Arch         string            `json:"arch"`
	Kernel       string            `json:"kernel"`
	Profile      string            `json:"profile"`
	Validated    bool              `json:"validated"`
	Limits       map[string]Metric `json:"limits"`
	Availability map[string]string `json:"availability"`
}

// Every attempt is retained, including busy refusals and phase-censored calls.
// Workload and readiness/visibility probes have distinct Role denominators.
type Attempt struct {
	ReadMetadataState string                     `json:"read_metadata_state,omitempty"` // partial_pending only; absent is UNOBSERVED
	ReadSummaryEmpty  bool                       `json:"read_summary_empty,omitempty"`  // get_file_summary answered with an empty node list
	FailureRPC        *readSourceFailureEvidence `json:"failure_rpc,omitempty"`
	ResponseBodySeq   int64                      `json:"response_body_seq,omitempty"` // line in the retained bodies file; absent when not retained
	NightlySeed       string                     `json:"nightly_workload_seed,omitempty"`
	NightlyDelayNS    int64                      `json:"nightly_delay_ns,omitempty"`
	CWD               string                     `json:"cwd,omitempty"`
	ErrorData         map[string]any             `json:"error_data,omitempty"`
	Tool              string                     `json:"tool"`
	Role              string                     `json:"role"`
	Request           string                     `json:"request_sha256"`
	Agent             int                        `json:"agent"`
	Step              int                        `json:"step"`
	Slot              int                        `json:"slot"`
	Retry             int                        `json:"retry"`
	Started           time.Time                  `json:"started"`
	DurationMS        float64                    `json:"duration_ms"`
	LogicalMS         float64                    `json:"logical_ms"` // includes earlier refusals and backoff, excludes think time
	Code              int                        `json:"code"`
	Error             string                     `json:"error"`
	ExpectedOutcome   string                     `json:"expected_outcome,omitempty"`
	Outcome           string                     `json:"outcome"` // success, error, busy, product_deadline, phase_censored
	// Redialed marks a call that went through a re-dial of its session after
	// an earlier write on it was given up. RedialNS is the time it spent
	// doing so, inside duration_ms and logical_ms; it is absent when it
	// measured zero, as a re-dial quicker than the clock's resolution can.
	// Both are absent when the call found its stream open.
	Redialed bool  `json:"redialed,omitempty"`
	RedialNS int64 `json:"redial_ns,omitempty"`
}

type ToolMetrics struct {
	// This is a count of explicit observations, not missing/complete metadata.
	// nil is historical UNOBSERVED; nonnil0 means zero explicit partials.
	PartialPending    *int           `json:"partial_pending,omitempty"`
	Latency           Distribution   `json:"latency_ms"`
	SuccessPerSec     Metric         `json:"successful_calls_per_second"`
	Successes         int            `json:"successes"` // RPC success, not proof of complete metadata
	ExpectedRefusals  int            `json:"expected_refusals,omitempty"`
	BusyRefusals      int            `json:"busy_refusals"`
	RetryableRefusals int            `json:"retryable_refusals,omitempty"`
	HarnessIncomplete int            `json:"harness_incomplete,omitempty"`
	Errors            map[string]int `json:"errors"`
	PhaseCensored     int            `json:"phase_censored"`
	ProductExpired    int            `json:"product_expired"`
	// get_file_summary successes whose node list was empty. nil is
	// historical UNOBSERVED or another tool; nonnil0 means none was empty.
	EmptySummaries *int `json:"empty_summaries,omitempty"`
}

type SweepEntry struct {
	Tool      string `json:"tool"`
	Operation string `json:"operation"`
	Status    string `json:"status"` // planned, measured, missing, unsupported, error
	Reason    string `json:"reason"`
}

type EditObservation struct {
	Repo            string          `json:"repo"`
	Marker          string          `json:"marker"`
	WriteMS         float64         `json:"write_ms"`
	VisibilityMS    Metric          `json:"visibility_ms"`
	Outcome         string          `json:"outcome"`
	Started         time.Time       `json:"started"`
	Acknowledgement json.RawMessage `json:"acknowledgement"`
}

type Phase struct {
	EditProbe        *editProbeReport `json:"edit_probe,omitempty"`
	editProbeRuntime *editProbeRuntime
	SessionModel     string                     `json:"session_model"`
	Operations       []request                  `json:"operations"`
	Name             string                     `json:"name"`
	Started          time.Time                  `json:"started"`
	DurationSec      float64                    `json:"duration_seconds"`
	Gate             map[string]json.RawMessage `json:"gate"`
	Tools            map[string]ToolMetrics     `json:"tools"`
	Probes           map[string]ToolMetrics     `json:"probes"`
	Attempts         []Attempt                  `json:"attempts"`
	Edits            []EditObservation          `json:"edits"`
	EditLatency      Distribution               `json:"edit_latency_ms"`
	Visibility       Distribution               `json:"visible_latency_ms"`
	NeverSeen        int                        `json:"never_visible"`
	Censored         int                        `json:"visibility_censored"`
	Metrics          map[string]Metric          `json:"metrics"`
	Status           []json.RawMessage          `json:"daemon_status"`
	Stats            []json.RawMessage          `json:"graph_stats"`
	Errors           []string                   `json:"errors"`

	// The contract-freshness scenario's witness edits.
	ContractFreshness *contractFreshnessReport `json:"contract_freshness,omitempty"`

	// Worktree cells only: the workload tools again, per checkout role
	// (primary, worktree), from each attempt's session CWD.
	ToolsByCheckoutRole map[string]map[string]ToolMetrics `json:"tools_by_checkout_role,omitempty"`
}

type Report struct {
	FailureCapture *readSourceFailureConfig `json:"read_source_failure_capture,omitempty"`
	ResponseBodies *responseBodyConfig      `json:"response_body_capture,omitempty"`
	NightlySeed    string                   `json:"nightly_workload_seed,omitempty"`
	SchemaVersion  int                      `json:"schema_version"`
	RunID          string                   `json:"run_id"`
	GitSHA         string                   `json:"git_sha"`
	Binary         string                   `json:"binary"`
	DaemonVersion  string                   `json:"daemon_version"`
	Started        time.Time                `json:"started"`
	Profile        string                   `json:"profile"`
	Seed           int64                    `json:"seed"`
	Workload       Workload                 `json:"workload"`
	Host           Host                     `json:"host"`
	Corpus         []Corpus                 `json:"corpus"`
	RequestPlan    string                   `json:"request_plan_sha256"`
	Phases         []Phase                  `json:"phases"`
	Sweep          []SweepEntry             `json:"tool_sweep"`
	Metrics        map[string]Metric        `json:"metrics"`
	Artifacts      map[string]string        `json:"artifacts"`
	Crashes        map[string]int           `json:"crashes"`
	Errors         []string                 `json:"errors"`
	Complete       bool                     `json:"complete"` // execution completion; response freshness is independent
}

func writeReport(path string, report Report) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("encode report: %w", err)
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func summarize(attempts []Attempt, seconds float64, role string) map[string]ToolMetrics {
	result := make(map[string]ToolMetrics)
	latencies := make(map[string][]float64)
	for _, a := range attempts {
		if a.Role != role {
			continue
		}
		m := result[a.Tool]
		if m.Errors == nil {
			m.Errors = make(map[string]int)
		}
		if role == "workload" && metadataObservationTool(a.Tool) {
			if m.PartialPending == nil {
				m.PartialPending = new(int)
			}
			if a.Outcome == "success" && a.ReadMetadataState == partialPendingMetadata {
				*m.PartialPending++
			}
		}
		if role == "workload" && a.Tool == "read.summary" {
			if m.EmptySummaries == nil {
				m.EmptySummaries = new(int)
			}
			if a.Outcome == "success" && a.ReadSummaryEmpty {
				*m.EmptySummaries++
			}
		}
		switch a.Outcome {
		case "success":
			m.Successes++
			latencies[a.Tool] = append(latencies[a.Tool], a.LogicalMS)
		case "expected_refusal":
			m.ExpectedRefusals++
		case "busy":
			m.BusyRefusals++
		case "retryable":
			m.RetryableRefusals++
		case "harness_incomplete":
			m.HarnessIncomplete++
		case "phase_censored":
			m.PhaseCensored++
		case "product_deadline":
			m.ProductExpired++
		default:
			m.Errors[fmt.Sprintf("%d:%s", a.Code, a.Error)]++
		}
		result[a.Tool] = m
	}
	for tool, m := range result {
		m.Latency = distribution(latencies[tool], "ms")
		m.SuccessPerSec = unavailable("calls/s", "phase has no measured duration")
		if role == "probe" {
			m.SuccessPerSec = unavailable("calls/s", "intermittent setup/visibility probes do not have a continuous offered-load interval")
		} else if seconds > 0 {
			m.SuccessPerSec = measured(float64(m.Successes)/seconds, "calls/s")
		}
		result[tool] = m
	}
	return result
}
