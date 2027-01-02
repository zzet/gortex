//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser/languages"
)

// A bare Rust call follows when a save changes what its import can mean, as in a new
// index.
func TestSaveFollowsRustImports(t *testing.T) {
	const (
		unix    = "#[cfg(unix)]\npub fn open() -> u8 { 1 }\n"
		windows = "#[cfg(windows)]\npub fn open() -> u8 { 2 }\n"
		lib     = "pub mod files;\npub mod other;\npub mod call;\npub fn setup() -> u8 { 1 }\n"
		call    = "use super::*;\nuse crate::files::open;\nuse toolbox::{body::{Body, Bytes}, Pool};\n\npub fn run() {\n    open();\n    setup();\n}\n"
		one     = "app/src/files.rs::open ast_resolved"
		several = "app/src/files.rs::open "
		setup   = "app/src/lib.rs::setup ast_resolved"
	)
	type files = map[string]string
	base := files{"app/src/lib.rs": lib, "app/src/call.rs": call, "app/src/files.rs": unix + windows,
		"app/src/other.rs": "pub fn open() -> u8 { 3 }\npub fn setup() -> u8 { 3 }\n", "app/src/more.rs": "pub fn open() -> u8 { 4 }\n"}
	maps.Copy(base, unrelatedRustFiles())
	for name, tc := range map[string]struct {
		before      string // files.rs in the first index, if it isn't both
		steps       []files
		open, setup string
	}{
		"nothing but a comment":           {"", []files{{"app/src/files.rs": unix + windows + "// end\n"}}, several, setup},
		"one version is left":             {"", []files{{"app/src/files.rs": unix}}, one, setup},
		"one version, and two again":      {"", []files{{"app/src/files.rs": windows}, {"app/src/files.rs": unix + windows}}, several, setup},
		"a second version":                {unix, []files{{"app/src/files.rs": unix + windows}}, several, setup},
		"a second version in front":       {unix, []files{{"app/src/files.rs": windows + unix}}, several, setup},
		"none, and two again":             {"", []files{{"app/src/files.rs": "// later\n"}, {"app/src/files.rs": unix + windows}}, several, setup},
		"file removed":                    {"", []files{{"app/src/files.rs": ""}}, "unresolved::open ", setup},
		"the group has the name":          {"", []files{{"app/src/call.rs": strings.Replace(call, "Pool", "setup", 1)}}, several, "unresolved::setup "},
		"the group has the name, no more": {"", []files{{"app/src/call.rs": strings.Replace(call, "Pool", "setup", 1)}, {"app/src/call.rs": call}}, several, setup},
	} {
		for _, how := range []string{"one by one", "while off"} {
			t.Run(name+"/"+how, func(t *testing.T) {
				first := maps.Clone(base)
				if tc.before != "" {
					first["app/src/files.rs"] = tc.before
				}
				w, now := saveRustSteps(t, first, tc.steps, how)
				got := rustCallRows(t, w.store)
				fresh := newStartWorkspace(t, now, languages.NewRustExtractor())
				require.Equal(t, rustCallRows(t, fresh.store), got, "a new index of the same files")
				for _, want := range []string{tc.open, tc.setup} {
					require.True(t, slices.ContainsFunc(got, func(row string) bool { return strings.HasSuffix(row, "-> "+want) }), "no call of %s in\n%s", want, strings.Join(got, "\n"))
				}
			})
		}
	}
}
