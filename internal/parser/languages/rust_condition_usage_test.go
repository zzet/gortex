package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func callRustConsumer(t *testing.T, edges []*graph.Edge, callee string) string {
	t.Helper()
	for _, e := range edges {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		if strings.HasSuffix(e.To, "::"+callee) || strings.HasSuffix(e.To, "*."+callee) {
			kind, _ := e.Meta["rust_return_consumer"].(string)
			return kind
		}
	}
	t.Fatalf("no call edge to %q found", callee)
	return ""
}

func TestRustBoolConditionConsumer(t *testing.T) {
	src := []byte(`async fn caller() {
	if f1() {}
	while f2() {}
	if !f3() {}
	if (f4()) {}
	if f5() && true {}
	if true || f6() {}
	match 1 { _ if f7() => {} _ => {} }
	if f8().await {}
	if f9().await && true {}
	if f10() == true {}
	if f11().is_ok() {}
	if let Some(_v) = f12() {}
	while let Some(_v) = f13() {}
	match f14() { _ => {} }
	for _x in f15() {}
	f16();
	let _v = f17();
	if f18() > 0 {}
	if true && f19().await {}
	if f20().await == true {}
	if !f21().await {}
	if !!f22() {}
	match 1 { _ if !f23() => {} _ => {} }
	if (!f24()) {}
}
`)
	e := NewRustExtractor()
	result, err := e.Extract("main.rs", src)
	require.NoError(t, err)
	defer result.Tree.Release()

	for callee, want := range map[string]string{
		"f1":  "condition",
		"f2":  "condition",
		"f3":  "negated_condition",
		"f4":  "condition",
		"f5":  "condition",
		"f6":  "condition",
		"f7":  "condition",
		"f8":  "await_condition",
		"f9":  "await_condition",
		"f10": "",
		"f11": "",
		"f12": "",
		"f13": "",
		"f14": "",
		"f15": "for",
		"f16": "",
		"f17": "",
		"f18": "",
		"f19": "await_condition",
		"f20": "",
		"f21": "negated_await_condition",
		"f22": "negated_condition",
		"f23": "negated_condition",
		"f24": "negated_condition",
	} {
		assert.Equal(t, want, callRustConsumer(t, result.Edges, callee), "callee %s", callee)
	}
}
