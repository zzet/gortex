package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type scriptedBodyReply struct {
	data json.RawMessage
	err  error
}

// scriptedBodyCaller answers each tools/call with the next scripted reply.
type scriptedBodyCaller struct {
	replies []scriptedBodyReply
	calls   int
}

func (c *scriptedBodyCaller) call(context.Context, string, any) (json.RawMessage, error) {
	reply := c.replies[c.calls]
	c.calls++
	return reply.data, reply.err
}

func noBackoff(context.Context, time.Duration) error { return nil }

func startTestResponseBodies(t *testing.T, limitMiB int) (*responseBodyRecorder, string) {
	t.Helper()
	o := runOptions{RetainResponseBodies: true, ResponseBodyLimitMiB: limitMiB, Output: filepath.Join(t.TempDir(), "run.json")}
	recorder, err := startResponseBodyCapture(o)
	require.NoError(t, err)
	require.NotNil(t, recorder)
	t.Cleanup(func() { recorder.finish() })
	return recorder, responseBodyPath(o.Output)
}

func readResponseBodies(t *testing.T, path string) []responseBodyRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var records []responseBodyRecord
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		var record responseBodyRecord
		require.NoError(t, json.Unmarshal([]byte(line), &record), "every line is one whole record")
		records = append(records, record)
	}
	return records
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func requireRecordMatchesAttempt(t *testing.T, record responseBodyRecord, attempt Attempt, args map[string]any) {
	t.Helper()
	require.NotZero(t, attempt.ResponseBodySeq)
	require.Equal(t, attempt.ResponseBodySeq, record.Seq)
	require.Equal(t, attempt.Tool, record.Tool)
	require.Equal(t, attempt.Role, record.Role)
	require.Equal(t, attempt.Request, record.Request)
	require.Equal(t, attempt.Retry, record.Retry)
	require.Equal(t, attempt.Outcome, record.Outcome)
	require.Equal(t, attempt.Code, record.Code)
	require.True(t, attempt.Started.Equal(record.Started), "record timing is the attempt's")
	require.Equal(t, attempt.DurationMS, record.DurationMS)
	require.Equal(t, attempt.LogicalMS, record.LogicalMS)
	encoded, err := json.Marshal(args)
	require.NoError(t, err)
	require.JSONEq(t, string(encoded), string(record.Arguments), "arguments are kept for a replay")
}

func TestResponseBodyCaptureFlags(t *testing.T) {
	base := []string{"--binary", "unused", "--manifest", "unused", "--scratch", t.TempDir()}
	plain, err := parseRun(base)
	require.NoError(t, err)
	require.False(t, plain.RetainResponseBodies, "capture is off by default")
	enabled, err := parseRun(append(base, "--retain-response-bodies"))
	require.NoError(t, err)
	require.True(t, enabled.RetainResponseBodies)
	require.Equal(t, int64(64<<20), enabled.responseBodyLimit())
	sized, err := parseRun(append(base, "--retain-response-bodies", "--response-body-limit-mib=8"))
	require.NoError(t, err)
	require.Equal(t, int64(8<<20), sized.responseBodyLimit())
	for _, bad := range [][]string{
		{"--retain-response-bodies", "--response-body-limit-mib=2048"},
		{"--retain-response-bodies", "--response-body-limit-mib=-1"},
		{"--response-body-limit-mib=8"},
	} {
		_, err := parseRun(append(base, bad...))
		require.ErrorContains(t, err, "--response-body-limit-mib", bad)
	}

	// The capture never changes the workload or its request-plan identity,
	// and an off run carries no capture block.
	before, err := newRunReport(plain, []Corpus{sampleCorpus()}, strings.Repeat("a", 40), Host{}, "/private/output")
	require.NoError(t, err)
	after, err := newRunReport(enabled, []Corpus{sampleCorpus()}, strings.Repeat("a", 40), Host{}, "/private/output")
	require.NoError(t, err)
	require.Equal(t, before.Workload, after.Workload)
	require.Equal(t, before.RequestPlan, after.RequestPlan)
	recorder, err := startResponseBodyCapture(plain)
	require.NoError(t, err)
	require.Nil(t, recorder)
	finishResponseBodies(&before, recorder)
	require.Nil(t, before.ResponseBodies)
	require.NotContains(t, before.Artifacts, "response_bodies")
	data, err := json.Marshal(before)
	require.NoError(t, err)
	require.NotContains(t, string(data), "response_body_capture")
}

func TestRetainedResponseBodiesThroughCallTool(t *testing.T) {
	recorder, path := startTestResponseBodies(t, 0)
	ctx := withResponseBodies(t.Context(), recorder)
	empty := json.RawMessage(`{"content":[{"type":"text","text":"{\"total\":0,\"results\":[]}"}]}`)
	searchArgs := map[string]any{"operation": "symbols", "query": "Example"}
	search := request{Tool: "search", Operation: "symbols", Arguments: searchArgs}

	// (a) A success keeps its exact body.
	raw, rows, err := callTool(ctx, &scriptedBodyCaller{replies: []scriptedBodyReply{{data: empty}}}, search, searchArgs, "workload", 1, 2, 3, time.Second, noBackoff)
	require.NoError(t, err)
	require.Equal(t, empty, raw, "the caller still gets the body it received")
	require.Len(t, rows, 1)
	success := rows[0]

	// (b) A busy refusal and its retry are two records, each linked.
	busy := &rpcError{Code: -32002, Message: "busy"}
	_, retried, err := callTool(ctx, &scriptedBodyCaller{replies: []scriptedBodyReply{{err: busy}, {data: empty}}}, search, searchArgs, "workload", 1, 3, 0, time.Second, noBackoff)
	require.NoError(t, err)
	require.Len(t, retried, 2)
	require.Equal(t, "busy", retried[0].Outcome)

	// (c) A tool error body is kept with its error outcome.
	summaryArgs := map[string]any{"operation": "summary", "target": map[string]any{"file": "main.go"}}
	summary := request{Tool: "read", Operation: "summary", Arguments: summaryArgs}
	refusal := readFreshnessTestWire("invalid_argument", false, map[string]any{"field": "target"})
	_, refused, err := callTool(ctx, &scriptedBodyCaller{replies: []scriptedBodyReply{{data: refusal}}}, summary, summaryArgs, "workload", 2, 0, 0, time.Second, noBackoff)
	require.Error(t, err)
	require.Len(t, refused, 1)

	// (d) A JSON-RPC error has no result; its error object is kept.
	missing := &rpcError{Code: -32000, Message: "symbol not found: main.go::Example"}
	_, failed, err := callTool(ctx, &scriptedBodyCaller{replies: []scriptedBodyReply{{err: missing}}}, summary, summaryArgs, "workload", 2, 1, 0, time.Second, noBackoff)
	require.Error(t, err)
	require.Len(t, failed, 1)

	config := recorder.finish()
	records := readResponseBodies(t, path)
	require.Len(t, records, 5)
	require.Equal(t, int64(5), config.Written)
	require.Zero(t, config.Oversize)
	require.Zero(t, config.CapExhausted)
	require.Empty(t, config.WriteError)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, info.Size(), config.WrittenBytes)
	if runtime.GOOS != "windows" {
		// Windows reports only the read-only bit, so mode 0600 reads back as
		// 0666 there; the owner-only mode is a POSIX guarantee.
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	requireRecordMatchesAttempt(t, records[0], success, searchArgs)
	require.Equal(t, responseBodyExact, records[0].Status)
	require.Equal(t, sha256Hex(empty), records[0].ResultSHA256)
	require.Equal(t, len(empty), records[0].ResultBytes)
	require.JSONEq(t, string(empty), string(records[0].Result))
	require.Equal(t, []int{1, 2, 3}, []int{records[0].Agent, records[0].Step, records[0].Slot})

	requireRecordMatchesAttempt(t, records[1], retried[0], searchArgs)
	require.Equal(t, responseBodyNoResult, records[1].Status)
	require.Equal(t, &rpcError{Code: -32002, Message: "busy"}, records[1].RPCError)
	requireRecordMatchesAttempt(t, records[2], retried[1], searchArgs)
	require.Equal(t, 1, records[2].Retry)
	require.Equal(t, responseBodyExact, records[2].Status)

	requireRecordMatchesAttempt(t, records[3], refused[0], summaryArgs)
	require.Equal(t, "error", records[3].Outcome)
	require.Equal(t, responseBodyExact, records[3].Status)
	require.JSONEq(t, string(refusal), string(records[3].Result))
	require.Nil(t, records[3].RPCError, "a tool error is its result, not a JSON-RPC error")

	requireRecordMatchesAttempt(t, records[4], failed[0], summaryArgs)
	require.Equal(t, responseBodyNoResult, records[4].Status)
	require.Empty(t, records[4].Result)
	require.Equal(t, missing.Message, records[4].RPCError.Message)
	require.Contains(t, records[4].Error, "symbol not found")
}

func TestRetainedResponseBodiesThroughEditProbeCall(t *testing.T) {
	recorder, path := startTestResponseBodies(t, 0)
	ctx := withResponseBodies(t.Context(), recorder)
	args := map[string]any{"operation": "symbol", "target": map[string]any{"symbol": "main.go::Example"}, "replacement": "func Example() {}"}
	edit := request{Tool: "edit", Operation: "symbol", Arguments: args}
	ack := json.RawMessage(`{"content":[{"type":"text","text":"{\"status\":\"applied\"}"}]}`)
	_, applied, err := callEditProbeTool(ctx, &scriptedBodyCaller{replies: []scriptedBodyReply{{data: ack}}}, edit, args, "edit", 0, 1, 0, time.Second, noBackoff)
	require.NoError(t, err)
	missing := &rpcError{Code: -32000, Message: "symbol not found: main.go::Example"}
	_, failed, err := callEditProbeTool(ctx, &scriptedBodyCaller{replies: []scriptedBodyReply{{err: missing}}}, edit, args, "edit", 0, 2, 0, time.Second, noBackoff)
	require.Error(t, err)

	recorder.finish()
	records := readResponseBodies(t, path)
	require.Len(t, records, 2)
	requireRecordMatchesAttempt(t, records[0], applied[0], args)
	require.JSONEq(t, string(ack), string(records[0].Result))
	requireRecordMatchesAttempt(t, records[1], failed[0], args)
	require.Equal(t, responseBodyNoResult, records[1].Status)
	require.Equal(t, missing.Message, records[1].RPCError.Message, "an untyped edit refusal stays visible offline")
}

// The socket transport supplies the JSON-RPC id, so a record can be matched
// to daemon logs for the same call.
func TestRetainedResponseBodiesCarryWireID(t *testing.T) {
	left, right := net.Pipe()
	client := &socketClient{conn: left, reader: bufio.NewReader(left), writeGate: make(chan struct{}, 1), pending: make(map[int64]chan wireReply), done: make(chan struct{})}
	go client.readLoop()
	ids := make(chan int64, 1)
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		raw, err := readWireLine(bufio.NewReader(right))
		var frame struct {
			ID int64 `json:"id"`
		}
		if err == nil && json.Unmarshal(raw, &frame) == nil {
			_, _ = fmt.Fprintf(right, "{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"{}\"}]}}\n", frame.ID)
		}
		ids <- frame.ID
	}()
	t.Cleanup(func() { _ = left.Close(); _ = right.Close(); <-client.done })

	recorder, path := startTestResponseBodies(t, 0)
	args := map[string]any{"operation": "symbols", "query": "Example"}
	_, rows, err := callTool(withResponseBodies(t.Context(), recorder), client, request{Tool: "search", Operation: "symbols", Arguments: args}, args, "workload", 0, 0, 0, time.Second, noBackoff)
	id := <-ids
	<-peerDone
	require.NoError(t, err)
	require.Len(t, rows, 1)
	recorder.finish()
	records := readResponseBodies(t, path)
	require.Len(t, records, 1)
	require.NotZero(t, id)
	require.Equal(t, id, records[0].WireID)
	requireRecordMatchesAttempt(t, records[0], rows[0], args)
}

func TestRetainedResponseBodiesBounded(t *testing.T) {
	t.Run("per_result_and_arguments", func(t *testing.T) {
		recorder, path := startTestResponseBodies(t, 0)
		huge := json.RawMessage(`"` + strings.Repeat("a", responseBodyMaxBytes) + `"`)
		require.NotZero(t, recorder.record(Attempt{Tool: "read.file", Outcome: "success"}, 0, map[string]any{"operation": "file"}, huge, nil))
		invalid := json.RawMessage(`{"content":`)
		require.NotZero(t, recorder.record(Attempt{Tool: "read.file", Outcome: "success"}, 0, nil, invalid, nil))
		bigArgs := map[string]any{"content": strings.Repeat("b", responseBodyMaxBytes)}
		require.NotZero(t, recorder.record(Attempt{Tool: "edit.write", Outcome: "success"}, 0, bigArgs, json.RawMessage(`{}`), nil))
		config := recorder.finish()
		records := readResponseBodies(t, path)
		require.Len(t, records, 3)

		require.Equal(t, responseBodyOversize, records[0].Status)
		require.Empty(t, records[0].Result, "an oversize body is never written, whole or in part")
		require.Equal(t, len(huge), records[0].ResultBytes)
		require.Equal(t, sha256Hex(huge), records[0].ResultSHA256)
		require.Equal(t, int64(1), config.Oversize)

		require.Equal(t, responseBodyInvalidJSON, records[1].Status)
		require.Empty(t, records[1].Result)
		require.Equal(t, sha256Hex(invalid), records[1].ResultSHA256)

		require.Equal(t, responseBodyExact, records[2].Status)
		require.True(t, records[2].ArgumentsOmitted)
		require.Empty(t, records[2].Arguments)
		require.Greater(t, records[2].ArgumentsBytes, responseBodyMaxBytes)
	})

	t.Run("run_cap", func(t *testing.T) {
		recorder, path := startTestResponseBodies(t, 1)
		body := json.RawMessage(`"` + strings.Repeat("c", 300<<10) + `"`)
		var seqs []int64
		for range 4 {
			seqs = append(seqs, recorder.record(Attempt{Tool: "read.file", Outcome: "success"}, 0, nil, body, nil))
		}
		// Once the cap is reached, later records are refused even when they
		// would fit, so the file stays a prefix of the run.
		seqs = append(seqs, recorder.record(Attempt{Tool: "read.file", Outcome: "success"}, 0, nil, json.RawMessage(`{}`), nil))
		require.Equal(t, []int64{1, 2, 3, 0, 0}, seqs)
		config := recorder.finish()
		require.Equal(t, int64(3), config.Written)
		require.Equal(t, int64(2), config.CapExhausted)
		require.Equal(t, int64(1<<20), config.MaxTotalBytes)
		require.LessOrEqual(t, config.WrittenBytes, config.MaxTotalBytes)
		records := readResponseBodies(t, path)
		require.Len(t, records, 3)
		for _, record := range records {
			require.Equal(t, responseBodyExact, record.Status)
			require.JSONEq(t, string(body), string(record.Result))
		}
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, info.Size(), config.WrittenBytes)
	})
}

func TestRetainedResponseBodiesOffLeavesAttemptsUnchanged(t *testing.T) {
	dir := t.TempDir()
	args := map[string]any{"operation": "symbols", "query": "Example"}
	data := json.RawMessage(`{"content":[{"type":"text","text":"{}"}]}`)
	_, rows, err := callTool(t.Context(), &scriptedBodyCaller{replies: []scriptedBodyReply{{data: data}}}, request{Tool: "search", Operation: "symbols", Arguments: args}, args, "workload", 0, 0, 0, time.Second, noBackoff)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Zero(t, rows[0].ResponseBodySeq)
	encoded, err := json.Marshal(rows[0])
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "response_body_seq")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestResponseBodyCaptureRefusesExistingFile(t *testing.T) {
	o := runOptions{RetainResponseBodies: true, Output: filepath.Join(t.TempDir(), "run.json")}
	path := responseBodyPath(o.Output)
	require.Equal(t, strings.TrimSuffix(o.Output, ".json")+".bodies.jsonl", path)
	require.NoError(t, os.WriteFile(path, []byte("keep\n"), 0o600))
	recorder, err := startResponseBodyCapture(o)
	require.ErrorIs(t, err, os.ErrExist)
	require.Nil(t, recorder)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "keep\n", string(data), "an existing bodies file is never truncated")
}

func TestFinishResponseBodiesRecordsTheCapture(t *testing.T) {
	recorder, path := startTestResponseBodies(t, 0)
	require.NotZero(t, recorder.record(Attempt{Tool: "search.symbols", Outcome: "success"}, 0, nil, json.RawMessage(`{}`), nil))
	report := Report{Artifacts: map[string]string{"root": filepath.Dir(path)}}
	finishResponseBodies(&report, recorder)
	require.NotNil(t, report.ResponseBodies)
	require.Equal(t, path, report.ResponseBodies.Path)
	require.Equal(t, path, report.Artifacts["response_bodies"])
	require.Equal(t, int64(1), report.ResponseBodies.Written)
	require.Empty(t, report.Errors)
	require.NoError(t, finishReport(&report, 0))
	require.True(t, report.Complete)
	require.Equal(t, report.ResponseBodies, recorder.finish(), "finish is idempotent")

	// A failed write is a run error, so the report is not complete.
	broken, brokenPath := startTestResponseBodies(t, 0)
	require.NotZero(t, broken.record(Attempt{Tool: "search.symbols", Outcome: "success"}, 0, nil, json.RawMessage(`{}`), nil))
	require.NoError(t, broken.file.Close())
	failed := Report{Artifacts: map[string]string{}}
	finishResponseBodies(&failed, broken)
	require.NotEmpty(t, failed.ResponseBodies.WriteError)
	require.Equal(t, brokenPath, failed.Artifacts["response_bodies"])
	require.Len(t, failed.Errors, 1)
	require.NoError(t, finishReport(&failed, 0))
	require.False(t, failed.Complete)
	require.Zero(t, broken.record(Attempt{Tool: "search.symbols"}, 0, nil, json.RawMessage(`{}`), errors.New("late")), "nothing is written after finish")
}
