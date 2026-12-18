package mcp

import (
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
)

// Shared schema definitions for the argument keys that resolveScopeForRequest,
// resolveRepoFilter and isCompact honour on many tools (#2289). A closed tool
// must declare every key it reads, so a tool whose handler reaches one of those
// readers declares the key through these options rather than repeating the text.
// A tool whose description of a key says something specific to that tool (a
// different default, a restriction) keeps its own declaration instead.

// scopeParamDescriptions holds the one description used for each scope key.
var scopeParamDescriptions = map[string]string{
	"repo":      "Filter to a repository prefix",
	"project":   "Filter to the repositories in a project",
	"ref":       "Filter to repositories with this reference tag",
	"workspace": "Active workspace slug; daemon sessions may only name their own",
	"scope":     "Saved scope name (see save_scope); an explicit repo / project / ref takes precedence",
}

// withScopeParams declares the named scope keys (repo, project, ref,
// workspace, scope) with their shared descriptions. An unknown key panics at
// registration, so a typo fails every test that builds a server.
func withScopeParams(keys ...string) mcp.ToolOption {
	opts := make([]mcp.ToolOption, 0, len(keys))
	for _, key := range keys {
		desc, ok := scopeParamDescriptions[key]
		if !ok {
			panic(fmt.Sprintf("withScopeParams: unknown scope key %q", key))
		}
		opts = append(opts, mcp.WithString(key, mcp.Description(desc)))
	}
	return func(t *mcp.Tool) {
		for _, opt := range opts {
			opt(t)
		}
	}
}

// withCompactParam declares the compact flag isCompact reads.
func withCompactParam() mcp.ToolOption {
	return mcp.WithBoolean("compact", mcp.Description("Compact one-line-per-result text output"))
}
