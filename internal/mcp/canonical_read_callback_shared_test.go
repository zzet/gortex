package mcp

import (
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// canonicalReadWithOwner runs fixture callbacks on the test's goroutine. A
// fatal fixture assertion must terminate the test, not Goexit the handler and
// leave the production deadline firewall waiting for an outcome it cannot get.
// The handler still uses the real contexts, deadlines, middleware and leases.
func canonicalReadWithOwner(t *testing.T, invoke func(func(func()) bool) (*mcplib.CallToolResult, error)) (*mcplib.CallToolResult, error) {
	t.Helper()
	type callback struct {
		run  func()
		done chan struct{}
	}
	type reply struct {
		result *mcplib.CallToolResult
		err    error
	}
	callbacks := make(chan callback)
	stopped := make(chan struct{})
	finished := make(chan reply, 1)
	joined := false
	defer func() {
		close(stopped)
		if !joined {
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Error("owned fixture call did not join after callback assertion failed")
			}
		}
	}()
	go func() {
		result, err := invoke(func(run func()) bool {
			call := callback{run: run, done: make(chan struct{})}
			select {
			case callbacks <- call:
			case <-stopped:
				return false
			}
			select {
			case <-call.done:
				return true
			case <-stopped:
				return false
			}
		})
		finished <- reply{result, err}
	}()
	for {
		select {
		case call := <-callbacks:
			call.run()
			close(call.done)
		case got := <-finished:
			joined = true
			return got.result, got.err
		}
	}
}
