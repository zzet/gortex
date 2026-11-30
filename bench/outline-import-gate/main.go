// Command outline-import-gate replays one MCP tool call against a running
// gortex daemon over its AF_UNIX socket and records raw latency samples.
// It measures the unbound outline import ranking through the daemon socket;
// the session CWD selects bound vs unbound sessions.
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

type sample struct {
	Tool               string    `json:"tool"`
	CWD                string    `json:"cwd"`
	Calls              int       `json:"calls"`
	FirstMS            float64   `json:"first_ms"`
	FirstSinceConnect  float64   `json:"first_since_connect_ms"`
	P50MS              float64   `json:"p50_ms"`
	P95MS              float64   `json:"p95_ms"`
	MaxMS              float64   `json:"max_ms"`
	P50AllMS           float64   `json:"p50_all_ms"`
	P95AllMS           float64   `json:"p95_all_ms"`
	MaxAllMS           float64   `json:"max_all_ms"`
	Discarded          int       `json:"discarded_calls"`
	WarmMS             []float64 `json:"warm_ms"`
	WarmSinceConnectMS []float64 `json:"warm_since_connect_ms"`
	ResponseSHA        string    `json:"response_sha256"`
	ResponseSize       int       `json:"response_bytes"`
	Error              string    `json:"error,omitempty"`
}

func main() {
	socket := flag.String("socket", "", "daemon socket path")
	cwd := flag.String("cwd", "", "session cwd; empty selects an unbound session")
	tool := flag.String("tool", "get_repo_outline", "tool name")
	argsJSON := flag.String("args", `{"format":"json"}`, "tool arguments JSON")
	calls := flag.Int("calls", 50, "warm calls")
	out := flag.String("out", "", "output JSON path (warm samples included)")
	responseOut := flag.String("response-out", "", "write the first tool payload here")
	probe := flag.Bool("probe", false, "connect and call graph_stats once, then exit")
	discard := flag.Int("discard", 0, "drop the first N warm calls from p50/p95/max")
	deadline := flag.Duration("deadline", 180*time.Second, "per-call deadline")
	flag.Parse()

	if *socket == "" {
		fail("missing -socket")
	}
	client, err := daemon.DialTo(*socket, daemon.Handshake{
		Mode:       daemon.ModeMCP,
		ClientName: "outline-import-gate",
		CWD:        *cwd,
	})
	if err != nil {
		fail("dial: %v", err)
	}
	defer client.Close()
	reader := bufio.NewReader(client.Conn)

	id := 0
	rpc := func(method string, params any, wantResult bool) (map[string]json.RawMessage, time.Duration, error) {
		id++
		frame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
		if params != nil {
			frame["params"] = params
		}
		raw, err := json.Marshal(frame)
		if err != nil {
			return nil, 0, err
		}
		_ = client.Conn.SetDeadline(time.Now().Add(*deadline))
		start := time.Now()
		if err := client.WriteMCPFrame(raw); err != nil {
			return nil, 0, err
		}
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return nil, 0, err
			}
			var msg map[string]json.RawMessage
			if json.Unmarshal(line, &msg) != nil {
				continue
			}
			var gotID int
			if json.Unmarshal(msg["id"], &gotID) != nil || gotID != id {
				continue // notification or unrelated frame
			}
			elapsed := time.Since(start)
			if wantResult {
				if _, ok := msg["result"]; !ok {
					return msg, elapsed, fmt.Errorf("rpc error: %s", string(msg["error"]))
				}
			}
			return msg, elapsed, nil
		}
	}
	notify := func(method string) error {
		frame := map[string]any{"jsonrpc": "2.0", "method": method}
		raw, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		return client.WriteMCPFrame(raw)
	}

	if _, _, err := rpc("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "outline-import-gate", "version": "1"},
	}, true); err != nil {
		fail("initialize: %v", err)
	}
	if err := notify("notifications/initialized"); err != nil {
		fail("initialized notification: %v", err)
	}

	if *probe {
		msg, _, err := rpc("tools/call", map[string]any{
			"name":      "graph_stats",
			"arguments": map[string]any{},
		}, true)
		if err != nil {
			fail("probe call: %v", err)
		}
		payload, err := toolPayload(msg)
		if err != nil {
			fail("probe payload: %v", err)
		}
		var stats struct {
			TotalNodes int `json:"total_nodes"`
		}
		if err := json.Unmarshal([]byte(payload), &stats); err != nil {
			fmt.Fprintf(os.Stderr, "probe payload: %s\n", payload)
			fail("probe decode: %v", err)
		}
		fmt.Printf("ready nodes=%d\n", stats.TotalNodes)
		return
	}

	var args map[string]any
	if err := json.Unmarshal([]byte(*argsJSON), &args); err != nil {
		fail("args: %v", err)
	}
	call := func() (string, float64, error) {
		msg, elapsed, err := rpc("tools/call", map[string]any{"name": *tool, "arguments": args}, true)
		if err != nil {
			return "", elapsed.Seconds() * 1000, err
		}
		payload, err := toolPayload(msg)
		return payload, elapsed.Seconds() * 1000, err
	}

	connectedAt := time.Now()
	result := sample{Tool: *tool, CWD: *cwd, Calls: *calls}
	first, firstMS, err := call()
	if err != nil {
		fail("first call: %v", err)
	}
	result.FirstMS = firstMS
	result.FirstSinceConnect = float64(time.Since(connectedAt).Milliseconds())

	var warm []float64
	var warmSinceConnect []float64
	for i := range *calls {
		payload, ms, err := call()
		if err != nil {
			fail("warm call %d: %v", i, err)
		}
		if payload != first {
			fail("warm call %d payload differs from first", i)
		}
		warm = append(warm, ms)
		warmSinceConnect = append(warmSinceConnect, float64(time.Since(connectedAt).Milliseconds()))
	}
	sum := sha256.Sum256([]byte(first))
	result.ResponseSHA = hex.EncodeToString(sum[:])
	result.ResponseSize = len(first)
	result.WarmMS = warm
	result.WarmSinceConnectMS = warmSinceConnect
	stats := func(vals []float64) (p50, p95, maxMS float64) {
		if len(vals) == 0 {
			return 0, 0, 0
		}
		sorted := append([]float64(nil), vals...)
		sort.Float64s(sorted)
		percentile := func(p float64) float64 {
			idx := int(math.Ceil(p/100*float64(len(sorted)))) - 1
			if idx < 0 {
				idx = 0
			}
			return sorted[idx]
		}
		return percentile(50), percentile(95), sorted[len(sorted)-1]
	}
	result.P50AllMS, result.P95AllMS, result.MaxAllMS = stats(warm)
	kept := warm
	if *discard > 0 {
		if *discard >= len(kept) {
			kept = nil
		} else {
			kept = kept[*discard:]
		}
	}
	result.Discarded = len(warm) - len(kept)
	result.P50MS, result.P95MS, result.MaxMS = stats(kept)
	if *responseOut != "" {
		if err := os.WriteFile(*responseOut, []byte(first), 0o644); err != nil {
			fail("write response: %v", err)
		}
	}
	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		fail("encode result: %v", err)
	}
	if *out != "" {
		if err := os.WriteFile(*out, encoded, 0o644); err != nil {
			fail("write result: %v", err)
		}
	}
	fmt.Println(string(encoded))
}

func toolPayload(msg map[string]json.RawMessage) (string, error) {
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(msg["result"], &result); err != nil {
		return "", err
	}
	if result.IsError {
		if len(result.Content) > 0 {
			return "", fmt.Errorf("tool error: %s", result.Content[0].Text)
		}
		return "", fmt.Errorf("tool error")
	}
	if len(result.Content) == 0 {
		return "", fmt.Errorf("empty tool content")
	}
	return result.Content[0].Text, nil
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "outline-import-gate: "+format+"\n", args...)
	os.Exit(1)
}
