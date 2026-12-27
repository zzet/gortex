package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestClojureExtractor_Functions(t *testing.T) {
	src := []byte(`(ns myapp.core)

(defn greet [name]
  (str "Hello, " name))

(defn- helper [x]
  (+ x 1))
`)
	e := NewClojureExtractor()
	result, err := e.Extract("core.clj", src)
	require.NoError(t, err)

	funcs := nodesOfKind(result.Nodes, graph.KindFunction)
	names := make([]string, len(funcs))
	for i, f := range funcs {
		names[i] = f.Name
	}
	assert.Contains(t, names, "greet")
	assert.Contains(t, names, "helper")
}

func TestClojureExtractor_TypesAndImports(t *testing.T) {
	src := []byte(`(ns myapp.models
  (:require [clojure.string :as str]
            [myapp.db :as db]))

(defprotocol Renderable
  (render [this]))

(defrecord User [name email])
`)
	e := NewClojureExtractor()
	result, err := e.Extract("models.clj", src)
	require.NoError(t, err)

	types := nodesOfKind(result.Nodes, graph.KindType)
	typeNames := make([]string, len(types))
	for i, n := range types {
		typeNames[i] = n.Name
	}
	assert.Contains(t, typeNames, "User")

	interfaces := nodesOfKind(result.Nodes, graph.KindInterface)
	assert.Len(t, interfaces, 1)
	assert.Equal(t, "Renderable", interfaces[0].Name)

	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	assert.GreaterOrEqual(t, len(imports), 1)
}

func TestClojureExtractor_Variables(t *testing.T) {
	src := []byte(`(ns myapp.config)

(def version "1.0.0")
(def max-retries 3)
`)
	e := NewClojureExtractor()
	result, err := e.Extract("config.clj", src)
	require.NoError(t, err)

	vars := nodesOfKind(result.Nodes, graph.KindVariable)
	varNames := make([]string, len(vars))
	for i, v := range vars {
		varNames[i] = v.Name
	}
	assert.Contains(t, varNames, "version")
	assert.Contains(t, varNames, "max-retries")
}

func TestClojureExtractor_MetadataBeforeName(t *testing.T) {
	tests := []struct {
		name string
		src  string
		kind graph.NodeKind
		want string
	}{
		{"keyword on defn", `(defn ^:private helper [x] x)`, graph.KindFunction, "helper"},
		{"keyword on def", `(def ^:dynamic *x* 1)`, graph.KindVariable, "*x*"},
		{"map", `(defn ^{:private true} helper [x] x)`, graph.KindFunction, "helper"},
		{"map without a space after it", `(def ^{:private true}limit 1)`, graph.KindVariable, "limit"},
		{"map with maps, braces in text and escaped quotes", `(defn ^{:doc "a } or \"{\"" :arglists '([& {:keys [a] :or {a 1}}])} helper [& m] m)`, graph.KindFunction, "helper"},
		{"type hint", `(defn ^String label [x] (str x))`, graph.KindFunction, "label"},
		{"quoted type hint", `(def ^"[B" buffer nil)`, graph.KindVariable, "buffer"},
		{"vector", `(defn ^[String long] label [x n] x)`, graph.KindFunction, "label"},
		{"several", `(defn- ^:deprecated ^{:added "1.0"} ^String label [x] x)`, graph.KindFunction, "label"},
		{"on lines of its own", "(def\n  ^{:doc \"Text\"\n    :private true}\n  limit 1)", graph.KindVariable, "limit"},
		{"old #^ form", `(def #^{:private true} limit 1)`, graph.KindVariable, "limit"},
		{"defmacro", `(defmacro ^:private unless [c b] b)`, graph.KindFunction, "unless"},
		{"defrecord", `(defrecord ^:private User [name])`, graph.KindType, "User"},
		{"deftype", `(deftype ^:private Node [v])`, graph.KindType, "Node"},
		{"defprotocol", `(defprotocol ^:private Store (put [s]))`, graph.KindInterface, "Store"},
		{"ns", `(ns ^{:doc "Core."} myapp.core)`, graph.KindPackage, "myapp.core"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := NewClojureExtractor().Extract("core.clj", []byte(tt.src))
			require.NoError(t, err)

			require.Len(t, result.Nodes, 2)
			node := result.Nodes[1]
			assert.Equal(t, tt.want, node.Name)
			assert.Equal(t, tt.kind, node.Kind)
			assert.Equal(t, 1, node.StartLine)
		})
	}
}

// A macro template fills the name in later, so no part of the metadata may
// stand in for it.
func TestClojureExtractor_MetadataWithoutName(t *testing.T) {
	for _, src := range []string{
		"(def ^:private ~name 1)",
		"(defn ^String ~name [x] x)",
		"(def ^{:private true} ~name 1)",
	} {
		result, err := NewClojureExtractor().Extract("core.clj", []byte(src))
		require.NoError(t, err)
		assert.Len(t, result.Nodes, 1, src)
	}
}

func TestClojureExtractor_CallsInFunctionWithMetadata(t *testing.T) {
	src := []byte(`(defn ^:private helper [x]
  (parse x))
`)
	result, err := NewClojureExtractor().Extract("core.clj", src)
	require.NoError(t, err)

	calls := edgesOfKind(result.Edges, graph.EdgeCalls)
	require.Len(t, calls, 1)
	assert.Equal(t, "core.clj::helper", calls[0].From)
	assert.Equal(t, "unresolved::parse", calls[0].To)
}
