package analysis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// Primary fixture: a real extracted caller (self.handle inside impl X)
// resolved by ResolveRustScopeCalls, a same-file root trait, and the
// indexed inherent method. No synthetic caller edges here.
const rustTraitMoveSource = `trait Handler { fn handle(&self, n: u8) -> bool; }
struct X;
impl X { fn handle(&self, n: u8) -> bool { true } fn caller(&self) { self.handle(1); } }`

const rustTraitMoveTarget = "lib.rs::X.handle"

func rustTraitMoveGraph(t *testing.T, files map[string]string) *graph.Graph {
	t.Helper()
	g := rustTraitGraph(t, files)
	require.NotNil(t, g.GetNode(rustTraitMoveTarget))
	found := false
	for _, e := range g.GetInEdges(rustTraitMoveTarget) {
		if e.Kind == graph.EdgeCalls && e.From == "lib.rs::X.caller" {
			found = true
		}
	}
	require.True(t, found, "extracted self-call caller must resolve to %s", rustTraitMoveTarget)
	return g
}

func verifyTraitMoveProposal(g *graph.Graph, id, proposal string) *VerifyResult {
	return VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: proposal}})
}

func traitMoveViolationKinds(r *VerifyResult) []string {
	kinds := make([]string, 0, len(r.Violations))
	for _, v := range r.Violations {
		kinds = append(kinds, v.Kind)
	}
	return kinds
}

func TestVerifyChanges_RustTraitMoveDirect(t *testing.T) {
	g := rustTraitMoveGraph(t, map[string]string{"lib.rs": rustTraitMoveSource})

	t.Run("unchanged move is clean when trait, receiver, return and scope are proved", func(t *testing.T) {
		r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "impl Handler for X { fn handle(&self, n: u8) -> bool { true } }")
		require.Empty(t, r.Errors)
		require.True(t, r.Clean, "%+v", r.Violations)
		require.Equal(t, 1, r.CheckedCallers)
		require.Equal(t, 1, r.CheckedImpls)
	})

	t.Run("return differing from the trait is an interface violation at the trait", func(t *testing.T) {
		r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "impl Handler for X { fn handle(&self, n: u8) -> u8 { 1 } }")
		require.False(t, r.Clean)
		require.ElementsMatch(t, []string{"interface_violation"}, traitMoveViolationKinds(r))
		require.Equal(t, "lib.rs::Handler.handle", r.Violations[0].SymbolID)
		assert.Contains(t, r.Violations[0].Description, "bool")
		assert.Contains(t, r.Violations[0].Description, "u8")
	})

	t.Run("parameter differing from the trait is checked directly, not via the old signature", func(t *testing.T) {
		// The indexed inherent method itself takes u16 (unconstrained by
		// Handler); moving it unchanged-checks against the trait's u8.
		src := "trait Handler { fn handle(&self, n: u8) -> bool; }\nstruct X;\nimpl X { fn handle(&self, n: u16) -> bool { true } fn caller(&self) { self.handle(1); } }"
		g2 := rustTraitMoveGraph(t, map[string]string{"lib.rs": src})
		r := verifyTraitMoveProposal(g2, rustTraitMoveTarget, "impl Handler for X { fn handle(&self, n: u16) -> bool { true } }")
		require.False(t, r.Clean)
		require.Contains(t, traitMoveViolationKinds(r), "interface_violation")
		for _, v := range r.Violations {
			if v.Kind == "interface_violation" {
				assert.Equal(t, "lib.rs::Handler.handle", v.SymbolID)
			}
		}
	})

	t.Run("added parameter flags callers and the trait", func(t *testing.T) {
		r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "impl Handler for X { fn handle(&self, n: u8, extra: bool) -> bool { true } }")
		require.ElementsMatch(t, []string{"caller_mismatch", "interface_violation"}, traitMoveViolationKinds(r))
	})

	t.Run("receiver change is reported as itself", func(t *testing.T) {
		r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "impl Handler for X { fn handle(mut self, n: u8) -> bool { true } }")
		require.Len(t, r.Violations, 1)
		require.Equal(t, "receiver_change", r.Violations[0].Kind)
		assert.Contains(t, r.Violations[0].Description, "&self")
		assert.Contains(t, r.Violations[0].Description, "mut self")
	})

	t.Run("ordinary proposals are unaffected", func(t *testing.T) {
		r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "fn handle(&self, n: u8) -> bool")
		require.True(t, r.Clean, "%+v", r.Violations)
		require.Zero(t, r.CheckedImpls)
		r = verifyTraitMoveProposal(g, rustTraitMoveTarget, "fn handle(&self, n: u16) -> bool")
		require.Contains(t, traitMoveViolationKinds(r), "caller_mismatch")
		require.Zero(t, r.CheckedImpls)
	})
}

func TestVerifyChanges_RustTraitMoveIdentityDecoys(t *testing.T) {
	g := rustTraitMoveGraph(t, map[string]string{"lib.rs": rustTraitMoveSource})

	for _, tc := range []struct{ name, proposal string }{
		{"qualified other owner", "impl other::Handler for other::X { fn handle(&self, n: u8) -> bool { true } }"},
		{"reference owner", "impl Handler for &X { fn handle(&self, n: u8) -> bool { true } }"},
		{"slice owner", "impl Handler for [X] { fn handle(&self, n: u8) -> bool { true } }"},
		{"wrong method", "impl Handler for X { fn other(&self, n: u8) -> bool { true } }"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := verifyTraitMoveProposal(g, rustTraitMoveTarget, tc.proposal)
			require.Empty(t, r.Violations)
			require.False(t, r.Clean)
			require.NotEmpty(t, r.Errors)
		})
	}

	t.Run("same-name trait in another file never identifies the declaration", func(t *testing.T) {
		g2 := rustTraitMoveGraph(t, map[string]string{
			"a.rs":   "trait Handler { fn handle(&self, n: u16) -> bool; }",
			"lib.rs": "struct X;\nimpl X { fn handle(&self, n: u8) -> bool { true } fn caller(&self) { self.handle(1); } }",
		})
		// The decoy in a.rs must not be compared against: no interface
		// violation, and the move is not certified clean either.
		r := verifyTraitMoveProposal(g2, rustTraitMoveTarget, "impl Handler for X { fn handle(&self, n: u8) -> bool { true } }")
		require.Empty(t, r.Violations)
		require.False(t, r.Clean)
		assert.Contains(t, strings.Join(r.Errors, "; "), "Handler")
	})

	t.Run("generic owner is unsupported, not normalized", func(t *testing.T) {
		src := "trait Handler { fn handle(&self, n: u8) -> bool; }\nstruct Vec2<T>(T);\nimpl<T> Vec2<T> { fn handle(&self, n: u8) -> bool { true } fn caller(&self) { self.handle(1); } }"
		g3 := rustTraitGraph(t, map[string]string{"lib.rs": src})
		const target = "lib.rs::Vec2<T>.handle"
		require.NotNil(t, g3.GetNode(target))
		r := verifyTraitMoveProposal(g3, target, "impl Handler for Vec2<T> { fn handle(&self, n: u8) -> bool { true } }")
		require.Empty(t, r.Violations)
		require.False(t, r.Clean)
		assert.Contains(t, strings.Join(r.Errors, "; "), "Vec2")
	})
}

func TestVerifyChanges_RustTraitMoveEvidence(t *testing.T) {
	t.Run("no callers does not certify dispatch scope", func(t *testing.T) {
		src := "trait Handler { fn handle(&self, n: u8) -> bool; }\nstruct X;\nimpl X { fn handle(&self, n: u8) -> bool { true } }"
		g := rustTraitGraph(t, map[string]string{"lib.rs": src})
		r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "impl Handler for X { fn handle(&self, n: u8) -> bool { true } }")
		require.Empty(t, r.Violations)
		require.False(t, r.Clean)
		assert.Contains(t, strings.Join(r.Errors, "; "), "no verified call sites")
	})

	t.Run("generic trait substitution is unproven", func(t *testing.T) {
		src := "trait Handler<T> { fn handle(&self, n: T) -> bool; }\nstruct X;\nimpl X { fn handle(&self, n: u8) -> bool { true } fn caller(&self) { self.handle(1); } }"
		g := rustTraitMoveGraph(t, map[string]string{"lib.rs": src})
		r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "impl Handler<u8> for X { fn handle(&self, n: u8) -> bool { true } }")
		require.Empty(t, r.Violations)
		require.False(t, r.Clean)
		assert.Contains(t, strings.Join(r.Errors, "; "), "generic")
	})

	t.Run("crate-path import proves caller scope but not the declaration", func(t *testing.T) {
		g := rustTraitGraph(t, map[string]string{
			"lib.rs":    "trait Handler { fn handle(&self, n: u8) -> bool; }\nstruct X;\nimpl X { fn handle(&self, n: u8) -> bool { true } }",
			"caller.rs": "use crate::Handler;\nstruct Y;",
		})
		require.NotNil(t, g.GetNode(rustTraitMoveTarget))
		g.AddNode(&graph.Node{ID: "caller.rs::caller", Kind: graph.KindFunction, Name: "caller", FilePath: "caller.rs", Language: "rust"})
		g.AddEdge(&graph.Edge{From: "caller.rs::caller", To: rustTraitMoveTarget, Kind: graph.EdgeCalls})
		r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "impl crate::Handler for X { fn handle(&self, n: u8) -> bool { true } }")
		require.Empty(t, r.Violations)
		assert.NotContains(t, strings.Join(r.Errors, "; "), "verified call sites")
		assert.Contains(t, strings.Join(r.Errors, "; "), "Handler", "qualified trait declaration stays unproven: %v", r.Errors)
	})

	t.Run("existing trait impl proposing another trait is not silently clean", func(t *testing.T) {
		src := "trait Handler { fn handle(&self, n: u8) -> bool; }\ntrait Other { fn handle(&self, n: u8) -> bool; }\nstruct X;\nimpl Handler for X { fn handle(&self, n: u8) -> bool { true } }"
		g := rustTraitGraph(t, map[string]string{"lib.rs": src})
		const target = "lib.rs::X.handle"
		require.NotNil(t, g.GetNode(target))
		r := verifyTraitMoveProposal(g, target, "impl Other for X { fn handle(&self, n: u8) -> bool { true } }")
		require.False(t, r.Clean)
		assert.Contains(t, strings.Join(r.Errors, "; "), "Handler")
		assert.Contains(t, strings.Join(r.Errors, "; "), "Other")
	})
}

func TestVerifyChanges_RustTraitMoveMalformed(t *testing.T) {
	g := rustTraitMoveGraph(t, map[string]string{"lib.rs": rustTraitMoveSource})
	for _, tc := range []struct{ name, proposal string }{
		{"pub impl", "pub impl Handler for X { fn handle(&self, n: u8) -> bool { true } }"},
		{"semicolon-only impl", "impl Handler for X;"},
		{"empty impl", "impl Handler for X { }"},
		{"two methods", "impl Handler for X { fn handle(&self, n: u8) -> bool { true } fn other(&self) {} }"},
		{"inherent impl", "impl X { fn handle(&self, n: u8) -> bool { true } }"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := verifyTraitMoveProposal(g, rustTraitMoveTarget, tc.proposal)
			require.Empty(t, r.Violations)
			require.False(t, r.Clean)
			require.NotEmpty(t, r.Errors)
		})
	}
}

func TestVerifyChanges_RustTraitMoveReceiverEquivalents(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		traitRecv, inherentRecv, inherentGen string
		proposalRecv, proposalGen            string
	}{
		{"shared elided and explicit", "&self", "&'_ self", "", "self: &Self", ""},
		{"shared explicit trait", "self: &Self", "&self", "", "&'_ self", ""},
		{"mutable named lifetime", "&mut self", "&'a mut self", "<'a>", "self: &mut Self", ""},
		{"mutable explicit trait", "self: &mut Self", "&mut self", "", "&'a mut self", "<'a>"},
		{"by value mut inherent", "self", "mut self", "", "self", ""},
		{"by value mut proposal", "self", "self", "", "mut self", ""},
		{"by value explicit Self", "self: Self", "self", "", "mut self", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "trait Handler { fn handle(" + tc.traitRecv + ", n: u8) -> bool; }\n" +
				"struct X;\nimpl X { fn handle" + tc.inherentGen + "(" + tc.inherentRecv + ", n: u8) -> bool { true } fn caller(mut self) { self.handle(1); } }"
			g := rustTraitMoveGraph(t, map[string]string{"lib.rs": src})
			proposal := "impl Handler for X { fn handle" + tc.proposalGen + "(" + tc.proposalRecv + ", n: u8) -> bool { true } }"
			r := verifyTraitMoveProposal(g, rustTraitMoveTarget, proposal)
			require.Empty(t, r.Errors)
			require.True(t, r.Clean, "%+v", r.Violations)
		})
	}

	t.Run("definite receiver mismatch still flags", func(t *testing.T) {
		src := "trait Handler { fn handle(&self, n: u8) -> bool; }\n" +
			"struct X;\nimpl X { fn handle(&self, n: u8) -> bool { true } fn caller(&self) { self.handle(1); } }"
		g := rustTraitMoveGraph(t, map[string]string{"lib.rs": src})
		r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "impl Handler for X { fn handle(&mut self, n: u8) -> bool { true } }")
		require.Empty(t, r.Errors)
		require.Len(t, r.Violations, 1)
		require.Equal(t, "receiver_change", r.Violations[0].Kind)
	})

	for _, tc := range []struct{ name, traitRecv, inherentRecv, proposalRecv string }{
		{"arbitrary receiver everywhere", "self: Box<Self>", "self: Box<Self>", "self: Box<Self>"},
		{"arbitrary receiver only in proposal", "&self", "&self", "self: Box<Self>"},
	} {
		t.Run(tc.name+" is unproven", func(t *testing.T) {
			src := "trait Handler { fn handle(" + tc.traitRecv + ", n: u8) -> bool; }\n" +
				"struct X;\nimpl X { fn handle(" + tc.inherentRecv + ", n: u8) -> bool { true } fn caller(&self) { self.handle(1); } }"
			g := rustTraitMoveGraph(t, map[string]string{"lib.rs": src})
			r := verifyTraitMoveProposal(g, rustTraitMoveTarget, "impl Handler for X { fn handle("+tc.proposalRecv+", n: u8) -> bool { true } }")
			require.Empty(t, r.Violations)
			require.False(t, r.Clean)
			assert.Contains(t, strings.Join(r.Errors, "; "), "receiver")
		})
	}
}

func TestVerifyChanges_RustTraitMoveAliasTypes(t *testing.T) {
	for _, tc := range []struct{ name, traitParam, inherentParam, proposalParam, traitRet, inherentRet, proposalRet string }{
		{"trait returns alias", "u8", "u8", "u8", "Flag", "bool", "bool"},
		{"proposal returns alias", "u8", "u8", "u8", "bool", "bool", "Flag"},
		{"trait takes alias", "Flag", "bool", "bool", "bool", "bool", "bool"},
		{"alias against primitive", "Flag", "u16", "u16", "bool", "bool", "bool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "type Flag = bool;\n" +
				"trait Handler { fn handle(&self, n: " + tc.traitParam + ") -> " + tc.traitRet + "; }\n" +
				"struct X;\nimpl X { fn handle(&self, n: " + tc.inherentParam + ") -> " + tc.inherentRet + " { true } fn caller(&self) { self.handle(1); } }"
			g := rustTraitMoveGraph(t, map[string]string{"lib.rs": src})
			proposal := "impl Handler for X { fn handle(&self, n: " + tc.proposalParam + ") -> " + tc.proposalRet + " { true } }"
			r := verifyTraitMoveProposal(g, rustTraitMoveTarget, proposal)
			require.Empty(t, traitMoveViolationKinds(r), "%+v", r.Violations)
			require.False(t, r.Clean)
			assert.Contains(t, strings.Join(r.Errors, "; "), "unproven")
		})
	}
}

func TestCompareSignature_RustTraitMove(t *testing.T) {
	g := rustTraitMoveGraph(t, map[string]string{"lib.rs": rustTraitMoveSource})
	node := g.GetNode(rustTraitMoveTarget)
	require.NotNil(t, node)

	assert.Equal(t, SignatureParameters, CompareSignature(g, node, "impl Handler for X { fn handle(&self, n: u8) -> bool { true } }"))
	assert.Equal(t, SignatureDifferent, CompareSignature(g, node, "impl Handler for X { fn handle(&self, n: u16) -> bool { true } }"))
	assert.Equal(t, SignatureUnknown, CompareSignature(g, node, "impl Handler for Y { fn handle(&self, n: u8) -> bool { true } }"))
	assert.Equal(t, SignatureUnknown, CompareSignature(g, node, "impl Handler for X { }"))
	// The stored signature is exactly this text, so CompareSignature's
	// text-equality rule reports same; a renamed parameter is the
	// parameters case.
	assert.Equal(t, SignatureSame, CompareSignature(g, node, "fn handle(&self, n: u8) -> bool"))
	assert.Equal(t, SignatureParameters, CompareSignature(g, node, "fn handle(&self, x: u8) -> bool"))
}

func TestRustExistingTraitBaseRetainsFallbackSpelling(t *testing.T) {
	g := graph.New()
	e := &graph.Edge{Kind: graph.EdgeOverrides, To: "different.rs::Runner.run", Meta: map[string]any{graph.MetaRustOverrideFallback: "unresolved::Runner.run"}}
	base, ok := rustExistingTraitBase(g, e)
	require.True(t, ok)
	require.Equal(t, "Runner", base)
}
