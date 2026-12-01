package mcp

import (
	"context"

	"github.com/mark3labs/mcp-go/server"
)

// clientConnectionCtxKey marks a request that arrived over an MCP client
// transport. Unexported: use WithClientConnection / isClientConnection.
type clientConnectionCtxKey struct{}

// operatorRoleCtxKey marks a request from a session that declared the
// operator role in the daemon handshake. Unexported: use WithOperatorRole /
// IsOperatorRole.
type operatorRoleCtxKey struct{}

// WithOperatorRole marks ctx as coming from the operator channel: the Gortex
// CLI, which declares the operator role when it connects to the daemon. Every
// other caller — MCP proxy sessions, Streamable HTTP and /v1 sessions, the
// embedded stdio server, raw socket clients that declare no role, and
// internal callers — is an agent session: caller-named paths are confined to
// the indexed repositories and Git metadata / agent configuration is not
// writable. The marker separates MCP and HTTP-only clients from the operator;
// it is not a boundary against code already running as the same user, which
// can declare the role itself.
func WithOperatorRole(ctx context.Context) context.Context {
	return context.WithValue(ctx, operatorRoleCtxKey{}, true)
}

// IsOperatorRole reports whether ctx carries the operator marker.
func IsOperatorRole(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(operatorRoleCtxKey{}).(bool)
	return marked
}

// hookRoleCtxKey marks a request from a session that declared the hook role
// (Gortex's own editor hooks). Unexported: use WithHookRole / IsHookRole.
type hookRoleCtxKey struct{}

// WithHookRole marks ctx as coming from a Gortex hook. A hook session is an
// agent session for confinement; its tool surface is the fixed, read-mostly
// hookToolAllowlist, exempt from the operator's surface ceiling.
func WithHookRole(ctx context.Context) context.Context {
	return context.WithValue(ctx, hookRoleCtxKey{}, true)
}

// IsHookRole reports whether ctx carries the hook marker.
func IsHookRole(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(hookRoleCtxKey{}).(bool)
	return marked
}

// WithClientConnection marks ctx as a frame from an MCP client connection
// (the daemon's socket or Streamable HTTP dispatcher), as opposed to an
// internal caller that invokes handlers directly (dashboard, REST). The
// default tool surface is chosen per connection, never from the
// informational clientInfo.name, so an unnamed client resolves exactly like
// a named one.
func WithClientConnection(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientConnectionCtxKey{}, true)
}

// isClientConnection reports whether ctx belongs to an MCP client
// connection: one marked by WithClientConnection, or one served by mcp-go's
// own transports (embedded stdio), which bind a client session to ctx.
func isClientConnection(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if marked, _ := ctx.Value(clientConnectionCtxKey{}).(bool); marked {
		return true
	}
	return server.ClientSessionFromContext(ctx) != nil
}
