package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/query"
)

func TestVerifyChanges_RustConditionReturns(t *testing.T) {
	const values = "fn values() -> bool { true }"
	const asyncValues = "async fn values() -> bool { true }"
	const result = "Result<bool, String>"
	for _, tc := range []struct {
		name        string
		decl        string // values() declaration; empty means values
		after       string // proposed values() signature
		caller      string // caller declaration prefix; empty means a sync fn run
		body        string
		want        string // "violation", "clean", "unknown" or "nocondition"
		violations  int
		errContains string
	}{
		{"if condition", "", "fn values() -> " + result, "", "if crate::values() {}", "violation", 1, ""},
		{"while condition", "", "fn values() -> " + result, "", "while crate::values() {}", "violation", 1, ""},
		{"parenthesized condition", "", "fn values() -> " + result, "", "if (crate::values()) {}", "violation", 1, ""},
		{"and operand", "", "fn values() -> " + result, "", "if crate::values() && true {}", "violation", 1, ""},
		{"or operand", "", "fn values() -> " + result, "", "if true || crate::values() {}", "violation", 1, ""},
		{"else if condition", "", "fn values() -> " + result, "", "if false {} else if crate::values() {}", "violation", 1, ""},
		{"match guard", "", "fn values() -> " + result, "", "match 1 { _ if crate::values() => {} _ => {} }", "violation", 1, ""},
		{"sync to async bool direct", "", "async fn values() -> bool", "", "if crate::values() {}", "violation", 1, ""},
		{"negated result condition", "", "fn values() -> " + result, "", "if !crate::values() {}", "violation", 1, ""},
		{"double negated result condition", "", "fn values() -> " + result, "", "if !!crate::values() {}", "violation", 1, ""},
		{"negated awaited result", asyncValues, "async fn values() -> " + result, "async fn run()", "if !crate::values().await {}", "violation", 1, ""},
		{"await condition", asyncValues, "async fn values() -> " + result, "async fn run()", "if crate::values().await {}", "violation", 1, ""},
		{"awaited sync result proposal", asyncValues, "fn values() -> " + result, "async fn run()", "if crate::values().await {}", "violation", 1, ""},
		{"async to sync bool awaited", asyncValues, "fn values() -> bool", "async fn run()", "if crate::values().await {}", "violation", 1, ""},
		// Two sites on one line from one caller collapse under the
		// graph's edge identity (From/To/Kind/FilePath/Line, no column)
		// and deduplicateViolations keeps one diagnostic per caller.
		// The surviving diagnostic must be the condition one, not lost
		// behind the ignored sibling call. Global dedup is unchanged.
		{"ignored and condition same line", "", "fn values() -> " + result, "", "crate::values(); if crate::values() {}", "violation", 1, ""},
		{"unchanged bool", "", "fn values() -> bool", "", "if crate::values() {}", "clean", 0, ""},
		{"bool alias to bool", "type Flag = bool;\nfn values() -> Flag { true }", "fn values() -> bool", "", "if crate::values() {}", "clean", 0, ""},
		{"future of bool awaited", "fn values() -> impl std::future::Future<Output = bool> { async { true } }", "fn values() -> impl Future<Output = bool>", "async fn run()", "if crate::values().await {}", "clean", 0, ""},
		{"comparison is not a condition", "", "fn values() -> " + result, "", "if crate::values() == true {}", "clean", 0, ""},
		{"negated alias to bool", "type Flag = bool;\nfn values() -> Flag { true }", "fn values() -> bool", "", "if !crate::values() {}", "clean", 0, ""},
		{"direct static bool reference", "", "fn values() -> &'static bool", "", "if crate::values() {}", "violation", 1, ""},
		{"direct mut bool reference", "", "fn values() -> &mut bool", "", "if crate::values() {}", "violation", 1, ""},
		{"negated static bool reference", "", "fn values() -> &'static bool", "", "if !crate::values() {}", "clean", 0, ""},
		{"double negated static bool reference", "", "fn values() -> &'static bool", "", "if !!crate::values() {}", "clean", 0, ""},
		{"negated reference to i32", "", "fn values() -> &i32", "", "if !crate::values() {}", "violation", 1, ""},
		{"awaited negated static bool reference", asyncValues, "async fn values() -> &'static bool", "async fn run()", "if !crate::values().await {}", "clean", 0, ""},
		{"awaited negated future of bool reference", "fn values() -> impl std::future::Future<Output = &'static bool> { async { &true } }", "fn values() -> impl Future<Output = &'static bool>", "async fn run()", "if !crate::values().await {}", "clean", 0, ""},
		{"negated diverging proposal", "", "fn values() -> !", "", "if !crate::values() {}", "clean", 0, ""},
		{"direct diverging proposal", "", "fn values() -> !", "", "if crate::values() {}", "clean", 0, ""},
		{"adapter is not a condition", "fn values() -> Result<bool, String> { Ok(true) }", "fn values() -> Result<(), String>", "", "if crate::values().is_ok() {}", "clean", 0, ""},
		{"if let is not a condition", "fn values() -> Option<bool> { Some(true) }", "fn values() -> Option<()>", "", "if let Some(_v) = crate::values() {}", "clean", 0, ""},
		{"while let is not a condition", "fn values() -> Option<bool> { Some(true) }", "fn values() -> Option<()>", "", "while let Some(_v) = crate::values() {}", "clean", 0, ""},
		{"match scrutinee is not a condition", "", "fn values() -> " + result, "", "match crate::values() { _ => {} }", "clean", 0, ""},
		{"discarded is not a condition", "", "fn values() -> " + result, "", "crate::values();", "clean", 0, ""},
		{"assigned is not a condition", "", "fn values() -> " + result, "", "let _v = crate::values();", "clean", 0, ""},
		{"awaited comparison is not a condition", asyncValues, "async fn values() -> " + result, "async fn run()", "if crate::values().await == true {}", "nocondition", 0, ""},
		{"opaque alias proposed", "", "fn values() -> Flag", "", "if crate::values() {}", "unknown", 0, "condition consumer type unresolved"},
		{"negated opaque alias proposed", "", "fn values() -> Flag", "", "if !crate::values() {}", "unknown", 0, "negated_condition consumer type unresolved"},
		{"negated mut bool reference", "", "fn values() -> &mut bool", "", "if !crate::values() {}", "unknown", 0, "negated_condition consumer type unresolved"},
		{"negated double reference", "", "fn values() -> &&bool", "", "if !crate::values() {}", "unknown", 0, "negated_condition consumer type unresolved"},
		{"negated custom reference", "", "fn values() -> &Flag", "", "if !crate::values() {}", "unknown", 0, "negated_condition consumer type unresolved"},
		{"qualified lookalike proposed", "", "fn values() -> other::Result<bool, String>", "", "if crate::values() {}", "unknown", 0, "condition consumer type unresolved"},
		{"nested Output lookalike awaited", "fn values() -> impl std::future::Future<Output = bool> { async { true } }", "fn values() -> impl other::Thing<Output = bool>", "async fn run()", "if crate::values().await {}", "unknown", 0, "await_condition consumer type unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decl := tc.decl
			if decl == "" {
				decl = values
			}
			caller := tc.caller
			if caller == "" {
				caller = "fn run()"
			}
			g := rustTraitGraph(t, map[string]string{
				"lib.rs": decl + "\n" + caller + " {\n    " + tc.body + "\n}",
			})
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: "lib.rs::values", NewSignature: tc.after}})
			require.Equal(t, 1, r.CheckedCallers, "%+v", r)
			switch tc.want {
			case "violation":
				require.False(t, r.Clean, "%+v", r)
				require.Empty(t, r.Errors, "%+v", r)
				require.Len(t, r.Violations, tc.violations, "%+v", r)
				for _, v := range r.Violations {
					require.Equal(t, "caller_mismatch", v.Kind)
					require.Equal(t, "lib.rs::run", v.SymbolID)
					require.Equal(t, 3, v.Line, "%+v", v)
					require.Contains(t, v.Description, "bool condition")
				}
			case "clean":
				require.True(t, r.Clean, "%+v", r)
				require.Empty(t, r.Violations, "%+v", r)
				require.Empty(t, r.Errors, "%+v", r)
			case "nocondition":
				// A comparison can leave the projection's compatibility
				// unknown, but it does not require the operand to be bool.
				require.Empty(t, r.Violations, "%+v", r)
				for _, err := range r.Errors {
					require.Contains(t, err, "Rust return projection await")
				}
			case "unknown":
				require.False(t, r.Clean, "%+v", r)
				require.Empty(t, r.Violations, "%+v", r)
				require.Len(t, r.Errors, 1, "%+v", r)
				require.Contains(t, r.Errors[0], tc.errContains)
				require.Contains(t, r.Errors[0], "lib.rs::run:3")
			}
		})
	}
}
