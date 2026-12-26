// Package openclaw implements the Gortex init integration for
// OpenClaw. OpenClaw's config lives at ~/.openclaw/openclaw.json
// in JSON5 format; MCP servers go under the nested "mcp.servers"
// table:
//
//	{
//	  "mcp": {
//	    "servers": {
//	      "gortex": {"command": "gortex", "args": [...], "env": {...}}
//	    }
//	  }
//	}
//
// We read the file as JSONC (comments and trailing commas) and emit
// plain JSON — OpenClaw's JSON5 parser accepts vanilla JSON, and
// writing strict JSON sidesteps dependency on a JSON5 encoder. A
// file that uses JSON5 syntax beyond JSONC (unquoted keys, single
// quotes) is left untouched and the user is told which entry to add.
//
// Docs: https://docs.openclaw.ai/gateway/configuration-reference.md
package openclaw

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/internalutil"
)

const Name = "openclaw"
const DocsURL = "https://docs.openclaw.ai/cli/mcp"

type Adapter struct{}

func New() *Adapter                { return &Adapter{} }
func (a *Adapter) Name() string    { return Name }
func (a *Adapter) DocsURL() string { return DocsURL }

func (a *Adapter) Detect(env agents.Env) (bool, error) {
	if p, err := exec.LookPath("openclaw"); err == nil && p != "" {
		return true, nil
	}
	if env.Home == "" {
		return false, nil
	}
	if _, err := os.Stat(filepath.Join(env.Home, ".openclaw")); err == nil {
		return true, nil
	}
	return false, nil
}

func (a *Adapter) Plan(env agents.Env) (*agents.Plan, error) {
	if env.Home == "" {
		return &agents.Plan{}, nil
	}
	return &agents.Plan{Files: []agents.FileAction{{
		Path:   filepath.Join(env.Home, ".openclaw", "openclaw.json"),
		Action: agents.ActionWouldMerge,
		Keys:   []string{"mcp"},
	}}}, nil
}

func (a *Adapter) Apply(env agents.Env, opts agents.ApplyOpts) (*agents.Result, error) {
	res := &agents.Result{Name: Name, DocsURL: DocsURL}
	detected, _ := a.Detect(env)
	res.Detected = detected
	if !detected && !opts.ForceDetect {
		internalutil.Logf(env.Stderr, "[gortex init] skip OpenClaw setup (openclaw not detected)")
		return res, nil
	}
	if env.Home == "" {
		return res, fmt.Errorf("openclaw: requires a resolved home directory")
	}
	internalutil.Logf(env.Stderr, "[gortex init] setting up OpenClaw integration...")

	path := filepath.Join(env.Home, ".openclaw", "openclaw.json")
	// OpenClaw reads JSON5, which also accepts unquoted keys and
	// single-quoted strings that MergeJSONC cannot parse. When the
	// user's file uses that syntax, leave it exactly as it is and
	// tell the user which entry to add rather than replacing it.
	if data, err := os.ReadFile(path); err == nil {
		var probe map[string]any
		sanitized := agents.StripJSONComments(data)
		if len(bytes.TrimSpace(data)) > 0 &&
			json.Unmarshal(sanitized, &probe) != nil &&
			looksLikeJSON5(sanitized) {
			internalutil.Logf(env.Stderr, "[gortex init] %s is JSON5 that gortex cannot merge; left unchanged. Add this entry under mcp.servers: %s", path, gortexServerEntryJSON)
			res.Files = append(res.Files, agents.FileAction{Path: path, Action: agents.ActionSkip, Reason: "json5"})
			return res, nil
		}
	}
	action, err := agents.MergeJSONC(env.Stderr, path, func(root map[string]any, _ bool) (bool, error) {
		mcp, ok := root["mcp"].(map[string]any)
		if !ok {
			mcp = make(map[string]any)
		}
		servers, ok := mcp["servers"].(map[string]any)
		if !ok {
			servers = make(map[string]any)
		}
		if _, exists := servers["gortex"]; exists && !opts.Force {
			return false, nil
		}
		servers["gortex"] = map[string]any{
			"command": "gortex",
			"args":    []string{"mcp"},
		}
		mcp["servers"] = servers
		root["mcp"] = mcp
		return true, nil
	}, opts)
	if err != nil {
		return res, err
	}
	res.Files = append(res.Files, action)
	res.Configured = true
	return res, nil
}

// gortexServerEntryJSON is the entry a user of a JSON5-only OpenClaw
// config needs to add by hand under mcp.servers.
const gortexServerEntryJSON = `"gortex": {"command": "gortex", "args": ["mcp"]}`

// looksLikeJSON5 reports whether data uses JSON5 syntax that
// stripJSONComments does not handle — unquoted object keys or
// single-quoted strings. It is only consulted after a strict parse
// failed, to tell a valid JSON5 file from a genuinely broken one.
func looksLikeJSON5(data []byte) bool {
	inString, escaped := false, false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch {
		case c == '"':
			inString = true
		case c == '\'':
			return true
		case isJSON5IdentStart(c):
			j := i + 1
			for j < len(data) && isJSON5IdentPart(data[j]) {
				j++
			}
			k := j
			for k < len(data) && (data[k] == ' ' || data[k] == '\t' || data[k] == '\n' || data[k] == '\r') {
				k++
			}
			if k < len(data) && data[k] == ':' {
				return true
			}
			i = j - 1
		}
	}
	return false
}

func isJSON5IdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isJSON5IdentPart(c byte) bool {
	return isJSON5IdentStart(c) || (c >= '0' && c <= '9')
}
