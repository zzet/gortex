package mcp

import (
	"errors"
	"fmt"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

type projectionLatencyProbe struct {
	Tool  string `json:"tool"`
	Query string `json:"query"`
	ID    string `json:"expected_id"`
	File  string `json:"expected_file"`
	Line  int    `json:"expected_line"`
}

type projectionLatencySample struct {
	Pair      int                    `json:"pair"`
	Entries   int                    `json:"entries"`
	Probe     projectionLatencyProbe `json:"probe"`
	ElapsedNS *int64                 `json:"elapsed_ns"`
	Error     string                 `json:"error,omitempty"`
}

// Each adjacent pair uses the identical request; population order rotates within
// each tool and reverses for that probe on the next repetition. Fixture
// setup, population switching and validation sit outside the timed call. The
// call includes per-request deadline/request assembly, registered-tool lookup
// and the public handler equally for both populations. Every refusal, error
// and wrong answer retains its offered sample.
func sampleProjectionHandlers(probes []projectionLatencyProbe, repeats int, selectPopulation func(int) (func() error, error), call func(int, projectionLatencyProbe) (*mcplib.CallToolResult, error), validate func(projectionLatencyProbe, *mcplib.CallToolResult) error, emitters ...func(projectionLatencySample) error) ([]projectionLatencySample, error) {
	if len(probes) == 0 || repeats < 1 {
		return nil, errors.New("matched projection comparison requires probes and positive repetitions")
	}
	var samples []projectionLatencySample
	var failures []error
	// Keep tool position separate from the alternating tool list. Using the
	// global pair parity fixes every symbol at 0-first and every text at
	// 512-first. Repetition parity also balances each repeated query.
	withinTool := make(map[string]int)
	probeOrdinals := make([]int, len(probes))
	for i, probe := range probes {
		probeOrdinals[i] = withinTool[probe.Tool]
		withinTool[probe.Tool]++
	}
	pair := 0
	for repetition := range repeats {
		for probeIndex, probe := range probes {
			order := []int{0, 512}
			if (repetition+probeOrdinals[probeIndex])%2 != 0 {
				order[0], order[1] = order[1], order[0]
			}
			for _, entries := range order {
				sample := projectionLatencySample{Pair: pair, Entries: entries, Probe: probe}
				verify, err := selectPopulation(entries)
				if err != nil || verify == nil {
					if err == nil {
						err = errors.New("missing population verification")
					}
					sample.Error = "population unavailable: " + err.Error()
				} else {
					start := time.Now()
					result, err := call(entries, probe)
					end := time.Now()
					elapsed := end.Sub(start).Nanoseconds()
					sample.ElapsedNS = &elapsed
					switch {
					case err != nil:
						sample.Error = err.Error()
					case result == nil:
						sample.Error = "missing handler response"
					case result.IsError:
						sample.Error = "handler refused the request"
					default:
						if err := validate(probe, result); err != nil {
							sample.Error = err.Error()
						}
					}
					if err := verify(); err != nil {
						sample.Error = "population changed: " + err.Error()
					}
					if elapsed < 0 {
						sample.Error = "invalid handler clock order"
					}
				}
				if sample.Error != "" {
					failures = append(failures, fmt.Errorf("pair%d population%d: %s", pair, entries, sample.Error))
				}
				for _, emit := range emitters {
					if err := emit(sample); err != nil {
						failures = append(failures, err)
					}
				}
				samples = append(samples, sample)
			}
			pair++
		}
	}
	return samples, errors.Join(failures...)
}
