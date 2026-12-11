package main

import (
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/daemon"
)

// A reconnect re-sends an in-flight call only when running it twice is
// harmless. The daemon's effect registry is the authority for that, so no
// tool it classifies as effectful may be replayed. analyze needs its own
// check: the registry exempts the legacy tool by name although some of its
// kinds run durable graph enrichers.
func TestReplayableToolsAreReadOnlyInEffectRegistry(t *testing.T) {
	call := func(name string) []byte {
		return []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":` + strconv.Quote(name) + `}}`)
	}
	for _, name := range daemon.SortedEffectfulTools() {
		if retryableProxyRequest(call(name)) {
			t.Errorf("tool %q has effects %08b in the daemon registry but is replayed after a reconnect", name, daemon.EffectOf(name))
		}
	}
	if retryableProxyRequest(call("analyze")) {
		t.Error("analyze is replayed after a reconnect, but its legacy form runs durable graph enrichers")
	}
	for name := range proxyReplayableTools {
		if effect := daemon.EffectOf(name); effect != daemon.EffectNone {
			t.Errorf("replayable tool %q has effects %08b in the daemon registry", name, effect)
		}
		if !retryableProxyRequest(call(name)) {
			t.Errorf("tool %q is listed as replayable but a call to it is not replayed", name)
		}
	}
}
