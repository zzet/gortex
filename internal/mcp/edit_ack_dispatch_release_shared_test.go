package mcp

import (
	"context"
	"encoding/json"

	"github.com/zzet/gortex/internal/daemon"
)

// Only the local session bridge is test-owned. Admission, slot transfer,
// registered handlers, source locks and socket cancellation are production.
type editACKRegisteredDispatcher struct{ server *Server }

func (d editACKRegisteredDispatcher) DispatchClass(name string, args map[string]any) daemon.MCPDispatchClass {
	return d.server.DispatchClass(name, args)
}
func (d editACKRegisteredDispatcher) SessionStarted(session *daemon.Session, write func([]byte) error) {
	_ = d.server.ConnectSession(session.ID, write)
}
func (d editACKRegisteredDispatcher) SessionEnded(session *daemon.Session) {
	d.server.DisconnectSession(session.ID)
	d.server.ReleaseSession(session.ID)
}
func (d editACKRegisteredDispatcher) Dispatch(ctx context.Context, session *daemon.Session, frame []byte) ([]byte, error) {
	ctx = WithSessionCWD(WithSessionID(ctx, session.ID), session.CWD)
	ctx = d.server.WithClientSession(ctx, session.ID)
	d.server.NoteSessionToolPolicy(session.ID, session.ToolSpec, session.ToolMode)
	var request struct {
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if err := json.Unmarshal(frame, &request); err != nil {
		return nil, err
	}
	if request.Params.Name != "" {
		d.server.EnsureToolPromotedForSession(ctx, request.Params.Name)
		ctx = WithAuthorizedToolCall(ctx, request.Params.Name)
	}
	reply := d.server.MCPServer().HandleMessage(ctx, json.RawMessage(frame))
	if reply == nil {
		return nil, nil
	}
	return json.Marshal(reply)
}
