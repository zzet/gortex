package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// connClientSession adapts one daemon-socket connection to mcp-go's
// server.ClientSession so server-initiated notifications
// (notifications/tools/list_changed after a tools_search promotion,
// graph_invalidated, diagnostics pushes, ...) reach stdio-proxy
// clients. Without this registration, HandleMessage-dispatched
// sessions are invisible to SendNotificationToAllClients: the
// broadcast iterates registered sessions only, so unix-socket clients
// silently miss every push — the streamable HTTP transport and the
// embedded stdio server were the only paths that ever delivered one.
//
// The pump goroutine serialises each notification and hands it to the
// transport-owned write callback; the daemon interleaves those frames
// with request replies under its own connection write lock.
//
// The write callback is swappable. A proxy that reconnects keeps its
// logical session (and this mcp-go registration, with its initialized
// flag and per-session state), so the daemon calls ConnectSession again
// with the new socket's writer and the pump moves to it.
type connClientSession struct {
	id          string
	notifCh     chan mcp.JSONRPCNotification
	done        chan struct{}
	initialized atomic.Bool

	mu       sync.Mutex
	write    func([]byte) error // nil while the socket is gone
	writeGen uint64
}

// bind points the pump at a new socket writer.
func (c *connClientSession) bind(write func([]byte) error) {
	c.mu.Lock()
	c.write = write
	c.writeGen++
	c.mu.Unlock()
}

// deliver writes one frame through the current writer. A failed write
// means that socket is gone: the writer is cleared, unless a rebind has
// already replaced it, and frames are dropped until the next bind —
// the same outcome as the non-blocking channel's overflow drop.
func (c *connClientSession) deliver(frame []byte) {
	c.mu.Lock()
	write, gen := c.write, c.writeGen
	c.mu.Unlock()
	if write == nil {
		return
	}
	if write(frame) != nil {
		c.mu.Lock()
		if c.writeGen == gen {
			c.write = nil
		}
		c.mu.Unlock()
	}
}

func (c *connClientSession) SessionID() string { return c.id }
func (c *connClientSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return c.notifCh
}
func (c *connClientSession) Initialize()       { c.initialized.Store(true) }
func (c *connClientSession) Initialized() bool { return c.initialized.Load() }

// connNotifBuffer sizes the per-session notification channel. mcp-go
// delivers non-blocking and drops on overflow, so the buffer only has
// to absorb short bursts (a promotion sweep fires a single frame).
const connNotifBuffer = 16

// ConnectSession registers a daemon-socket connection as a live MCP
// client session on the underlying mcp-go server. write must deliver
// one complete JSON-RPC frame to the client (no trailing newline) and
// be safe to call from the pump goroutine concurrently with the
// request/reply path; once it errors, frames are dropped until the
// session is bound to a new writer.
//
// Calling ConnectSession again for a connected id rebinds the session
// to the new writer: that is how a reconnecting proxy's logical session
// moves its pushes to the new socket. Only the latest writer receives
// frames.
//
// Pair every session with a DisconnectSession — the mcp-go session
// registry and the pump goroutine live until then.
func (s *Server) ConnectSession(sessionID string, write func([]byte) error) error {
	if s.mcpServer == nil {
		return fmt.Errorf("connect session %s: mcp server not initialised", sessionID)
	}
	cs := &connClientSession{
		id:      sessionID,
		notifCh: make(chan mcp.JSONRPCNotification, connNotifBuffer),
		done:    make(chan struct{}),
		write:   write,
	}
	if existing, loaded := s.connSessions.LoadOrStore(sessionID, cs); loaded {
		existing.(*connClientSession).bind(write)
		return nil
	}
	if err := s.mcpServer.RegisterSession(context.Background(), cs); err != nil {
		s.connSessions.Delete(sessionID)
		return fmt.Errorf("connect session %s: %w", sessionID, err)
	}
	go func() {
		for {
			select {
			case n := <-cs.notifCh:
				frame, err := json.Marshal(n)
				if err != nil {
					continue
				}
				cs.deliver(frame)
			case <-cs.done:
				return
			}
		}
	}()
	return nil
}

// DisconnectSession unregisters a session connected via ConnectSession
// and stops its notification pump. Unknown ids are a no-op, so callers
// can invoke it unconditionally on connection teardown.
func (s *Server) DisconnectSession(sessionID string) {
	v, ok := s.connSessions.LoadAndDelete(sessionID)
	if !ok {
		return
	}
	if s.mcpServer != nil {
		s.mcpServer.UnregisterSession(context.Background(), sessionID)
	}
	close(v.(*connClientSession).done)
}

// WithClientSession attaches the connected session for sessionID to
// ctx so HandleMessage runs session-aware. This is what lets mcp-go's
// initialize handler mark the session initialized — the gate
// sendNotificationToAllClients applies before delivering a broadcast —
// and what enables session-targeted APIs generally. A sessionID
// without a connected session returns ctx unchanged.
func (s *Server) WithClientSession(ctx context.Context, sessionID string) context.Context {
	if v, ok := s.connSessions.Load(sessionID); ok {
		return s.mcpServer.WithContext(ctx, v.(server.ClientSession))
	}
	return ctx
}
