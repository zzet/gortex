//go:build linux || darwin

package lsp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const (
	helperLSPTermExits   = "lsp-exit-on-term"
	helperLSPTermIgnores = "lsp-ignore-term"
)

// TestLSPTermChildHelper runs in the owned child only. It answers the
// handshake, observes stdin EOF, then either exits on TERM or stays alive.
func TestLSPTermChildHelper(t *testing.T) {
	mode := os.Getenv(helperModeEnv)
	if mode != helperLSPTermExits && mode != helperLSPTermIgnores {
		return
	}
	terms := make(chan os.Signal, 1)
	signal.Notify(terms, syscall.SIGTERM)
	trace, err := os.OpenFile(os.Getenv(helperTranscriptEnv), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	termRecorded := make(chan error, 1)
	go func() {
		<-terms
		_, err := fmt.Fprintln(trace, "SIGTERM")
		termRecorded <- err
	}()
	record := func(event string) {
		_, err := fmt.Fprintln(trace, event)
		require.NoError(t, err)
	}
	in := bufio.NewReader(os.Stdin)
	for {
		body, ok := readFramed(in)
		if !ok {
			break
		}
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		require.NoError(t, json.Unmarshal(body, &req))
		record(req.Method)
		if req.ID != 0 {
			writeFramed(t, os.Stdout, jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`null`)})
		}
	}
	record("stdin-eof")
	require.NoError(t, <-termRecorded)
	if mode == helperLSPTermIgnores {
		for range terms {
			// Keep consuming TERM so only the parent's final KILL exits.
		}
	}
	require.NoError(t, trace.Close())
	os.Exit(0)
}

func TestClientShutdownEscalatesOwnedChildThroughTerm(t *testing.T) {
	for _, tt := range []struct {
		name string
		mode string
		kill bool
	}{
		{name: "term exits", mode: helperLSPTermExits},
		{name: "term ignored", mode: helperLSPTermIgnores, kill: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			trace := filepath.Join(t.TempDir(), "methods.txt")
			t.Setenv(helperTranscriptEnv, trace)
			tr := helperTransport(t, tt.mode, 0, zap.NewNop())
			tr.Args = []string{"-test.run=^TestLSPTermChildHelper$", "--"}
			client, err := NewClientWithTransport(tr, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Shutdown() })
			require.NoError(t, client.Call("test/ping", nil, nil))
			pid := tr.cmd.Process.Pid
			closeErr := awaitClientShutdown(t, client)
			require.NotNil(t, tr.cmd.ProcessState, "must join the owned child's real Wait")
			require.Equal(t, pid, tr.cmd.ProcessState.Pid())

			events, err := os.ReadFile(trace)
			require.NoError(t, err)
			require.Equal(t, []string{"test/ping", "shutdown", "exit", "stdin-eof", "SIGTERM"}, strings.Fields(string(events)))
			wait, ok := tr.cmd.ProcessState.Sys().(syscall.WaitStatus)
			require.True(t, ok)
			if tt.kill {
				require.ErrorIs(t, closeErr, errLSPStopBudget)
				require.True(t, wait.Signaled())
				require.Equal(t, syscall.SIGKILL, wait.Signal())
			} else {
				require.NoError(t, closeErr)
				require.True(t, tr.cmd.ProcessState.Success())
			}
		})
	}
}
