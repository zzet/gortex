package localizationauth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/platform"
)

// Batch receipts use the same private hook argument and claim protocol as
// localization, but disjoint stores. A token alone (including one supplied by
// the caller) is not authority: the server must claim a matching reservation
// before dispatch, and the post-hook must claim the original native call.
type batchTicket struct {
	Call    string
	Token   string
	Request string
	Version string
	Created int64
}

type batchReceipt struct {
	Request  string
	Evidence json.RawMessage
	Created  int64
}

func batchReceiptRoot() string {
	return filepath.Join(receiptBase(), "batch-handoff")
}

// BatchReceiptRootDigest lets a hook compare its receipt store with the
// daemon's without putting a user-specific directory name on the wire. An
// absolute path matters when the override is relative and the two processes
// started in different directories. A missing digest never establishes a pair.
func BatchReceiptRootDigest() string {
	root, err := filepath.Abs(batchReceiptRoot())
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:])
}

func batchPath(kind, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(batchReceiptRoot(), kind, hex.EncodeToString(sum[:])+".json")
}

// Hash the actual request before facade lowering or view selection. JSON maps
// have stable key order; no old/new text is written to the hook cache.
func batchRequest(call, token, tool string, args map[string]any) string {
	data, err := json.Marshal([]any{call, token, tool, args})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// BeginBatch reserves one dispatch and remembers its nonce for a host which
// may echo the original arguments rather than the rewritten ones.
func BeginBatch(call, tool string, args map[string]any) string {
	version, _ := args["commit_evidence"].(string)
	if call == "" || (version != "v1" && version != "v2") {
		return ""
	}
	token, ok := NewToken()
	if !ok {
		return ""
	}
	ticket := batchTicket{
		Call: call, Token: token, Request: batchRequest(call, token, tool, args),
		Version: version, Created: time.Now().UnixNano(),
	}
	if ticket.Request == "" || !writeReceipt(batchPath("calls", call), ticket, false) || !writeReceipt(batchPath("pending", token), ticket, false) {
		return ""
	}
	return token
}

func takeBatchTicket(kind, key string) (batchTicket, bool) {
	data, ok := platform.ConsumeFile(batchPath(kind, key))
	var ticket batchTicket
	if !ok || json.Unmarshal(data, &ticket) != nil || !fresh(ticket.Created) || !validToken(ticket.Token) || ticket.Request == "" {
		return batchTicket{}, false
	}
	return ticket, true
}

// BatchClaim belongs to the outermost MCP handler, not the transaction or
// its background work. The original handler spends the token even on error.
type BatchClaim struct {
	ticket batchTicket
}

func TakeBatch(tool string, args map[string]any) *BatchClaim {
	token := TakeArgument(args)
	if token == "" {
		return nil
	}
	ticket, ok := takeBatchTicket("pending", token)
	if !ok || ticket.Token != token || ticket.Request != batchRequest(ticket.Call, token, tool, args) {
		return nil
	}
	return &BatchClaim{ticket: ticket}
}

// Publish records only the accepted response's source-free evidence object.
func (c *BatchClaim) Publish(evidence json.RawMessage) bool {
	ticket := c.ticket
	c.ticket = batchTicket{}
	return ticket.Token != "" && fresh(ticket.Created) && writeReceipt(batchPath("receipts", ticket.Token), batchReceipt{
		Request: ticket.Request, Evidence: evidence, Created: ticket.Created,
	}, false)
}

// ConsumeBatch authenticates before exposing evidence, returning the selected
// request even if the host omitted the hook-injected fields from its echo.
func ConsumeBatch(call, tool string, args map[string]any) (map[string]any, json.RawMessage) {
	ticket, ok := takeBatchTicket("calls", call)
	if !ok || ticket.Call != call {
		return nil, nil
	}
	data, ok := platform.ConsumeFile(batchPath("receipts", ticket.Token))
	if !ok {
		// A failed or cancelled native call may never reach the server. Its
		// nonce must not authorize a later dispatch.
		platform.ClaimFile(batchPath("pending", ticket.Token))
		return nil, nil
	}
	var receipt batchReceipt
	if json.Unmarshal(data, &receipt) != nil || receipt.Request != ticket.Request || receipt.Created != ticket.Created {
		return nil, nil
	}
	if nonce, present := args[ArgumentKey]; present && nonce != ticket.Token {
		return nil, nil
	}
	args = maps.Clone(args)
	delete(args, ArgumentKey)
	if _, present := args["commit_evidence"]; !present {
		args["commit_evidence"] = ticket.Version
	}
	if batchRequest(call, ticket.Token, tool, args) != ticket.Request {
		return nil, nil
	}
	return args, receipt.Evidence
}
