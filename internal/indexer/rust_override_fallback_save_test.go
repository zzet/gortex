//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The impl block is an example of another crate, so only the type-level relation
// links its methods. Those links keep the open name, and a save of the trait's
// file leaves them as a new index has them.
func TestRustTraitSaveKeepsFallbackOverrides(t *testing.T) {
	const lib, impl = "provider/src/lib.rs", "app/examples/run.rs"
	const first = "pub trait Runner { fn run(&self); fn stop(&self); }\n"
	files := func(text string) map[string]string {
		return map[string]string{
			"provider/Cargo.toml": "[package]\nname = 'provider'\nedition = '2021'\n",
			"app/Cargo.toml":      "[package]\nname = 'app'\nedition = '2021'\n[dependencies]\nprovider = { path = '../provider' }\n",
			lib:                   text,
			impl:                  "use provider::Runner;\nstruct Worker;\nimpl Runner for Worker { fn run(&self) {} fn stop(&self) {} }\nimpl std::fmt::Display for Worker { fn fmt(&self) {} }\nfn main() {}\n",
		}
	}
	for _, tc := range []struct{ name, text string }{
		{"comment", first + "// note\n"},
		{"method added", strings.Replace(first, "}", "fn more(&self) {} }", 1)},
		{"method of the open link added", strings.Replace(first, "}", "fn fmt(&self) {} }", 1)},
		{"method removed", strings.Replace(first, " fn run(&self);", "", 1)},
		{"method renamed", strings.Replace(first, "fn run", "fn walk", 1)},
		{"trait renamed", strings.Replace(first, "Runner", "Walker", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLinkRepo(t, files(first))
			before := rustOverrideLinks(r.store)
			require.Contains(t, strings.Join(before, "\n"), graph.MetaRustOverrideFallback)
			r.save(map[string]string{lib: tc.text})
			require.Equal(t, rustOverrideLinks(newLinkRepo(t, files(tc.text)).store), rustOverrideLinks(r.store), "a new index of the same files")
			r.save(map[string]string{lib: first})
			require.Equal(t, before, rustOverrideLinks(r.store), "the first text again")
		})
	}
}
