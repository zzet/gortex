package mcp

import "github.com/zzet/gortex/internal/runtimeactivity"

func foregroundMCPToolCallActiveForTest() bool {
	return runtimeactivity.Current().ByKind["mcp"] > 0
}
