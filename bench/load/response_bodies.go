package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// Retained response bodies let a recorded cell be re-scored offline: which
// answers were empty, what an error body said, or which requests to replay
// on an idle daemon. Capture is opt-in and for diagnosis only. The record is
// written after the attempt's return time and outcome are fixed, so it never
// changes latency, outcome, retries or the request plan, but a run that also
// writes every body is not a gate measurement.
const (
	responseBodyMaxBytes        = 1 << 20 // per result, and per argument set
	responseBodyDefaultLimitMiB = 64
	responseBodyMaxLimitMiB     = 1024
)

// Record statuses. A result is either kept whole or not kept at all; a
// truncated body is never written.
const (
	responseBodyExact       = "exact"        // result kept byte-for-byte as valid JSON
	responseBodyOversize    = "oversize"     // result larger than the per-result cap; bytes and hash only
	responseBodyInvalidJSON = "invalid_json" // result was not valid JSON; bytes and hash only
	responseBodyNoResult    = "no_result"    // no result reached the harness (RPC error, deadline, transport)
)

type responseBodyConfig struct {
	Path          string `json:"path"`
	MaxBodyBytes  int    `json:"max_body_bytes"`
	MaxTotalBytes int64  `json:"max_total_bytes"`
	Written       int64  `json:"written"`
	WrittenBytes  int64  `json:"written_bytes"`
	Oversize      int64  `json:"oversize"`
	CapExhausted  int64  `json:"cap_exhausted"`
	WriteError    string `json:"write_error,omitempty"`
}

// One JSONL line. Seq is unique within the run and is the attempt's
// response_body_seq. The result is embedded as JSON (whitespace compacted);
// result_sha256 and result_bytes describe the bytes as received.
type responseBodyRecord struct {
	Seq              int64           `json:"seq"`
	WireID           int64           `json:"wire_id,omitempty"`
	Status           string          `json:"status"`
	Tool             string          `json:"tool"`
	Role             string          `json:"role"`
	Request          string          `json:"request_sha256"`
	Agent            int             `json:"agent"`
	Step             int             `json:"step"`
	Slot             int             `json:"slot"`
	Retry            int             `json:"retry"`
	Started          time.Time       `json:"started"`
	DurationMS       float64         `json:"duration_ms"`
	LogicalMS        float64         `json:"logical_ms"`
	Outcome          string          `json:"outcome"`
	Code             int             `json:"code"`
	Error            string          `json:"error,omitempty"`
	RPCError         *rpcError       `json:"rpc_error,omitempty"`
	Arguments        json.RawMessage `json:"arguments,omitempty"`
	ArgumentsBytes   int             `json:"arguments_bytes"`
	ArgumentsOmitted bool            `json:"arguments_omitted,omitempty"`
	ResultBytes      int             `json:"result_bytes"`
	ResultSHA256     string          `json:"result_sha256,omitempty"`
	Result           json.RawMessage `json:"result,omitempty"`
}

type responseBodyKey struct{}

type responseBodyRecorder struct {
	mu       sync.Mutex
	file     *os.File
	out      *bufio.Writer
	config   responseBodyConfig
	seq      int64
	full     bool
	err      error
	finished bool
}

func withResponseBodies(ctx context.Context, recorder *responseBodyRecorder) context.Context {
	if recorder == nil {
		return ctx
	}
	return context.WithValue(ctx, responseBodyKey{}, recorder)
}

func responseBodiesFrom(ctx context.Context) *responseBodyRecorder {
	recorder, _ := ctx.Value(responseBodyKey{}).(*responseBodyRecorder)
	return recorder
}

// responseBodyPath puts the bodies next to the run JSON, so a cell that
// keeps its --out file keeps its bodies with it.
func responseBodyPath(output string) string {
	return strings.TrimSuffix(output, ".json") + ".bodies.jsonl"
}

func (o runOptions) responseBodyLimit() int64 {
	mib := o.ResponseBodyLimitMiB
	if mib == 0 {
		mib = responseBodyDefaultLimitMiB
	}
	return int64(mib) << 20
}

func validateResponseBodyOptions(o runOptions) error {
	if o.ResponseBodyLimitMiB != 0 && !o.RetainResponseBodies {
		return errors.New("--response-body-limit-mib requires --retain-response-bodies")
	}
	if mib := o.ResponseBodyLimitMiB; mib < 0 || mib > responseBodyMaxLimitMiB {
		return fmt.Errorf("--response-body-limit-mib must be 1..%d (0 selects %d)", responseBodyMaxLimitMiB, responseBodyDefaultLimitMiB)
	}
	return nil
}

// startResponseBodyCapture returns nil when capture is off. The file is
// created exclusively: an existing bodies file is refused, never truncated.
func startResponseBodyCapture(o runOptions) (*responseBodyRecorder, error) {
	if !o.RetainResponseBodies {
		return nil, nil
	}
	path := responseBodyPath(o.Output)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("response bodies: %w", err)
	}
	return &responseBodyRecorder{
		file: file,
		out:  bufio.NewWriterSize(file, 64<<10),
		config: responseBodyConfig{
			Path:          path,
			MaxBodyBytes:  responseBodyMaxBytes,
			MaxTotalBytes: o.responseBodyLimit(),
		},
	}, nil
}

// record writes one line for a classified attempt and returns its seq, or 0
// when nothing was written (run cap reached, or an earlier write failed).
// Once the run cap is reached no later record is written, so the file is
// always a complete prefix of the run's attempts.
func (r *responseBodyRecorder) record(a Attempt, wireID int64, args map[string]any, result json.RawMessage, callErr error) int64 {
	if r == nil {
		return 0
	}
	line := responseBodyRecord{
		WireID: wireID, Tool: a.Tool, Role: a.Role, Request: a.Request,
		Agent: a.Agent, Step: a.Step, Slot: a.Slot, Retry: a.Retry,
		Started: a.Started, DurationMS: a.DurationMS, LogicalMS: a.LogicalMS,
		Outcome: a.Outcome, Code: a.Code, Error: a.Error,
	}
	if encoded, err := json.Marshal(args); err == nil {
		line.ArgumentsBytes = len(encoded)
		if len(encoded) > responseBodyMaxBytes {
			line.ArgumentsOmitted = true
		} else {
			line.Arguments = encoded
		}
	} else {
		line.ArgumentsOmitted = true
	}
	oversize := false
	switch {
	case len(result) == 0:
		line.Status = responseBodyNoResult
		var remote *rpcError
		if errors.As(callErr, &remote) {
			line.RPCError = &rpcError{Code: remote.Code, Message: remote.Message, Data: copyRPCErrorData(remote.Data)}
		}
	default:
		sum := sha256.Sum256(result)
		line.ResultBytes, line.ResultSHA256 = len(result), hex.EncodeToString(sum[:])
		switch {
		case len(result) > responseBodyMaxBytes:
			line.Status, oversize = responseBodyOversize, true
		case !json.Valid(result):
			line.Status = responseBodyInvalidJSON
		default:
			line.Status, line.Result = responseBodyExact, result
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished || r.err != nil {
		return 0
	}
	if r.full {
		r.config.CapExhausted++
		return 0
	}
	line.Seq = r.seq + 1
	encoded, err := json.Marshal(line)
	if err != nil {
		r.err = fmt.Errorf("encode response body %d: %w", line.Seq, err)
		return 0
	}
	encoded = append(encoded, '\n')
	if r.config.WrittenBytes+int64(len(encoded)) > r.config.MaxTotalBytes {
		r.full = true
		r.config.CapExhausted++
		return 0
	}
	if _, err := r.out.Write(encoded); err != nil {
		r.err = fmt.Errorf("write response body %d: %w", line.Seq, err)
		return 0
	}
	r.seq = line.Seq
	r.config.Written++
	r.config.WrittenBytes += int64(len(encoded))
	if oversize {
		r.config.Oversize++
	}
	return line.Seq
}

// finish flushes and closes the file and returns the report block. It is
// safe to call more than once; later calls return the same counts.
func (r *responseBodyRecorder) finish() *responseBodyConfig {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.finished {
		r.finished = true
		if err := r.out.Flush(); err != nil && r.err == nil {
			r.err = fmt.Errorf("flush response bodies: %w", err)
		}
		if err := r.file.Close(); err != nil && r.err == nil {
			r.err = fmt.Errorf("close response bodies: %w", err)
		}
		if r.err != nil {
			r.config.WriteError = r.err.Error()
		}
	}
	config := r.config
	return &config
}

// finishResponseBodies closes the capture and records it in the report. A
// write failure is a run error, so the report is not marked complete.
func finishResponseBodies(report *Report, recorder *responseBodyRecorder) {
	config := recorder.finish()
	if config == nil {
		return
	}
	report.ResponseBodies = config
	report.Artifacts["response_bodies"] = config.Path
	if config.WriteError != "" {
		report.Errors = append(report.Errors, config.WriteError)
	}
}
