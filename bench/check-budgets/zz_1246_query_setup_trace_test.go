package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMicrobenchQuerySetupTraceScopesEachMeasuredSample(t *testing.T) {
	const collectorSwitch = "GORTEX_MICROBENCH_QUERY_SETUP_TRACE"
	const childPrefix = "GORTEX_BENCH_QUERY_SETUP_TRACE"
	t.Setenv(childPrefix, "")
	if err := os.Unsetenv(childPrefix); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []struct {
		name    string
		enabled bool
	}{{"default", false}, {"enabled", true}} {
		t.Run(profile.name, func(t *testing.T) {
			t.Setenv(collectorSwitch, "1")
			if !profile.enabled {
				if err := os.Unsetenv(collectorSwitch); err != nil {
					t.Fatal(err)
				}
			}
			c := syntheticMicroConfig(t)
			out := filepath.Join(t.TempDir(), "evidence")
			queryDir := filepath.Join(c.Fixture, "internal/query")
			queryPair := c.Binaries["internal/query"]
			preflights, samples, queries := 0, 0, 0
			prefixes := map[string]bool{}
			type setupLeaf struct {
				Sample string `json:"sample"`
				Phase  string `json:"phase"`
			}
			leaves := map[string]setupLeaf{}
			process := func(_ context.Context, binary string, args []string, cwd string, env []string) ([]byte, []byte, error) {
				var temp, fixtureCheck string
				var trace []string
				for _, entry := range env {
					key, value, _ := strings.Cut(entry, "=")
					switch key {
					case "TMPDIR":
						temp = value
					case "GORTEX_BENCHMARK_FIXTURE_CHECK":
						fixtureCheck = value
					case childPrefix:
						trace = append(trace, value)
					}
				}
				if data, preflight := syntheticMicroFixtureResponse(args); preflight {
					preflights++
					if len(trace) != 0 || cwd != queryDir || fixtureCheck != "1" || !strings.HasPrefix(filepath.Base(temp), "fixture-preflight-") {
						t.Fatalf("query fixture preflight changed: cwd=%s temp=%s marker=%s trace=%v", cwd, temp, fixtureCheck, trace)
					}
					return data, nil, nil
				}
				if binary == c.Benchstat {
					if len(trace) != 0 {
						t.Fatalf("benchstat received setup trace: %v", trace)
					}
					return []byte("synthetic comparison table\n"), nil, nil
				}
				samples++
				sample := []byte("BenchmarkSynthetic-2 1 100 ns/op 8 B/op 1 allocs/op\n")
				if cwd != queryDir {
					if len(trace) != 0 {
						t.Fatalf("non-query sample received setup trace: cwd=%s trace=%v", cwd, trace)
					}
					return sample, nil, nil
				}
				queries++
				if !profile.enabled || len(trace) == 0 {
					if len(trace) != 0 {
						t.Fatalf("query sample received setup trace with collector switch unset: %v", trace)
					}
					return sample, nil, nil
				}
				var role string
				switch binary {
				case queryPair.Main:
					role = "main"
				case queryPair.Candidate:
					role = "candidate"
				default:
					t.Fatalf("unexpected query executable: %s", binary)
				}
				name := fmt.Sprintf("internal-query-%03d-%s", (queries+1)/2, role)
				want := filepath.Join(out, name, "query-setup")
				if filepath.Dir(want) != temp || len(trace) != 1 || trace[0] != want || prefixes[want] {
					t.Fatalf("query setup prefix was not unique to the measured sample: trace=%v temp=%s want=%s", trace, temp, want)
				}
				prefixes[want] = true
				for _, phase := range []string{"start", "finish"} {
					leaf := setupLeaf{Sample: name, Phase: phase}
					data, err := json.Marshal(leaf)
					if err != nil {
						t.Fatal(err)
					}
					path := want + "." + phase + ".json"
					if err := os.WriteFile(path, data, 0o600); err != nil {
						t.Fatal(err)
					}
					leaves[path] = leaf
				}
				return sample, nil, nil
			}
			if err := collectMicrobench(context.Background(), c, out, workflowProvenance{}, nil, process); err != nil {
				t.Fatal(err)
			}
			if preflights != 4 || samples != 18 || queries != 6 {
				t.Fatalf("unexpected collection census: preflights=%d measured=%d measured_query=%d", preflights, samples, queries)
			}
			wantPrefixes := 0
			if profile.enabled {
				wantPrefixes = queries
			}
			if len(prefixes) != wantPrefixes {
				t.Fatalf("measured query setup prefixes: got %d, want %d", len(prefixes), wantPrefixes)
			}
			for _, phase := range []string{"start", "finish"} {
				paths, err := filepath.Glob(filepath.Join(out, "internal-query-*", "query-setup."+phase+".json"))
				if err != nil {
					t.Fatal(err)
				}
				if len(paths) != wantPrefixes {
					t.Fatalf("%s artifact path matched %d query samples, want %d", phase, len(paths), wantPrefixes)
				}
				for _, path := range paths {
					data, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					var got setupLeaf
					want, exists := leaves[path]
					if err := json.Unmarshal(data, &got); err != nil || !exists || got != want {
						t.Fatalf("artifact path lost its sample or phase: path=%s got=%+v err=%v", path, got, err)
					}
				}
			}
		})
	}
}
