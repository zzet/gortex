package lsp

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contentModifiedServer answers the first `failures` requests it reads with
// ContentModified (-32801) and every later one with `"ok"`, reporting the
// method of each request it saw on the returned channel.
func contentModifiedServer(t *testing.T, failures int) (*Client, chan string, func()) {
	t.Helper()
	c, serverIn, serverOut, cleanup := newPipedClient(t)
	c.SetCallTimeout(5 * time.Second)
	seen := make(chan string, 16)
	go func() {
		for n := 0; ; n++ {
			body, ok := readFramed(serverIn)
			if !ok {
				return
			}
			var req jsonRPCRequest
			_ = json.Unmarshal(body, &req)
			seen <- req.Method
			resp := jsonRPCResponse{JSONRPC: "2.0", ID: req.ID}
			if n < failures {
				resp.Error = &jsonRPCError{Code: lspContentModified, Message: "content modified"}
			} else {
				resp.Result = json.RawMessage(`"ok"`)
			}
			writeFramed(t, serverOut, resp)
		}
	}()
	return c, seen, cleanup
}

// TestLSP_Client_RetriesContentModified pins the retry for read-only
// queries: ty cancels in-flight queries whenever an open document changes,
// so a references request racing the pass's own didOpen / didClose comes
// back as ContentModified and must be resent rather than reported as a
// failure.
func TestLSP_Client_RetriesContentModified(t *testing.T) {
	c, seen, cleanup := contentModifiedServer(t, 2)
	defer cleanup()

	var result string
	require.NoError(t, c.Call("textDocument/references", nil, &result))
	assert.Equal(t, "ok", result)
	assert.Len(t, seen, 3, "two ContentModified answers then one success")
}

// TestLSP_Client_ContentModifiedRetryIsBounded verifies a server that keeps
// answering ContentModified gets 1 + contentModifiedRetries attempts and the
// caller then sees the server's error unchanged.
func TestLSP_Client_ContentModifiedRetryIsBounded(t *testing.T) {
	c, seen, cleanup := contentModifiedServer(t, 100)
	defer cleanup()

	err := c.Call("callHierarchy/incomingCalls", nil, nil)
	require.Error(t, err)
	assert.True(t, isContentModified(err), "got %v", err)
	assert.Len(t, seen, 1+contentModifiedRetries)
}

// TestLSP_Client_ContentModifiedNotRetriedForCommands verifies requests
// with side effects are sent exactly once.
func TestLSP_Client_ContentModifiedNotRetriedForCommands(t *testing.T) {
	c, seen, cleanup := contentModifiedServer(t, 100)
	defer cleanup()

	err := c.Call("workspace/executeCommand", nil, nil)
	require.Error(t, err)
	assert.True(t, isContentModified(err), "got %v", err)
	assert.Len(t, seen, 1)
}
