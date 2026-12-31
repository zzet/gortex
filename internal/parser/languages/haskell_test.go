package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestHaskellExtractor_Functions(t *testing.T) {
	src := []byte(`module Main where

add :: Int -> Int -> Int
add x y = x + y

greet :: String -> String
greet name = "Hello, " ++ name
`)
	e := NewHaskellExtractor()
	result, err := e.Extract("Main.hs", src)
	require.NoError(t, err)

	funcs := nodesOfKind(result.Nodes, graph.KindFunction)
	names := make([]string, len(funcs))
	for i, f := range funcs {
		names[i] = f.Name
	}
	assert.Contains(t, names, "add")
	assert.Contains(t, names, "greet")
}

func TestHaskellExtractor_TypesAndImports(t *testing.T) {
	src := []byte(`module Shapes where

import Data.List
import qualified Data.Map as Map

data Shape = Circle Double | Rectangle Double Double

newtype Name = Name String

type Point = (Double, Double)

class Drawable a where
  draw :: a -> String
`)
	e := NewHaskellExtractor()
	result, err := e.Extract("Shapes.hs", src)
	require.NoError(t, err)

	types := nodesOfKind(result.Nodes, graph.KindType)
	typeNames := make([]string, len(types))
	for i, n := range types {
		typeNames[i] = n.Name
	}
	assert.Contains(t, typeNames, "Shape")
	assert.Contains(t, typeNames, "Name")
	assert.Contains(t, typeNames, "Point")

	classes := nodesOfKind(result.Nodes, graph.KindInterface)
	assert.Len(t, classes, 1)
	assert.Equal(t, "Drawable", classes[0].Name)

	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	assert.Len(t, imports, 2)
}

func TestHaskellExtractor_Module(t *testing.T) {
	src := []byte(`module MyLib.Utils where

helper x = x + 1
`)
	e := NewHaskellExtractor()
	result, err := e.Extract("Utils.hs", src)
	require.NoError(t, err)

	pkgs := nodesOfKind(result.Nodes, graph.KindPackage)
	require.Len(t, pkgs, 1)
	assert.Equal(t, "MyLib.Utils", pkgs[0].Name)
}

func TestHaskellExtractor_InstancesOfOneClass(t *testing.T) {
	src := []byte(`data A = A
data B = B

instance Show A where
  show _ = "A"

instance Show B where
  show _ = "B"
`)
	result, err := NewHaskellExtractor().Extract("a.hs", src)
	require.NoError(t, err)

	var instances []string
	for _, n := range result.Nodes {
		if n.Meta["type_kind"] == "instance" {
			instances = append(instances, n.ID)
		}
	}
	require.Equal(t, []string{"a.hs::instance:Show", "a.hs::instance:Show_L7"}, instances)

	implements := map[string][]string{}
	for _, e := range edgesOfKind(result.Edges, graph.EdgeImplements) {
		implements[e.From] = append(implements[e.From], e.To)
	}
	assert.Equal(t, map[string][]string{
		"a.hs::instance:Show":    {"unresolved::Show"},
		"a.hs::instance:Show_L7": {"unresolved::Show"},
	}, implements)
}

func TestHaskellExtractor_InfixOperators(t *testing.T) {
	src := []byte("module Ops where\n\n" +
		"(~~>) :: a -> b -> (a, b)\n" +
		"a ~~> b = (a, b)\n\n" +
		"lhs <~> rhs = (lhs, rhs)\n\n" +
		"x `op` y = x + y\n\n" +
		"(p, q) <*> r = (p, q, r)\n\n" +
		"(<+>) u v = (u + v :: Int) + (1 :: Int)\n\n" +
		"(m <<< n) k = (m, n, k)\n\n" +
		"f :: (a :+: b) -> c\n" +
		"f (h : t) = h\n")
	result, err := NewHaskellExtractor().Extract("Ops.hs", src)
	require.NoError(t, err)

	funcs := nodesOfKind(result.Nodes, graph.KindFunction)
	names := make([]string, len(funcs))
	for i, f := range funcs {
		names[i] = f.Name
	}
	assert.ElementsMatch(t, []string{"~~>", "<~>", "op", "<*>", "<+>", "<<<", "f"}, names)
}

func TestHaskellExtractor_TypeArrowsAreNoFunctions(t *testing.T) {
	src := []byte(`module Shapes where

class Shape a where
  area :: a -> Double
  name :: a -> String
  name _ = "shape"

sq :: Int -> Int
sq x = x * x

safeHead :: Eq a => [a] -> Maybe a
safeHead [] = Nothing
safeHead (x:_) = Just x
`)
	result, err := NewHaskellExtractor().Extract("Shapes.hs", src)
	require.NoError(t, err)

	var names []string
	for _, f := range nodesOfKind(result.Nodes, graph.KindFunction) {
		names = append(names, f.Name)
	}
	assert.ElementsMatch(t, []string{"area", "name", "sq", "safeHead"}, names)
}

func TestHaskellExtractor_ExpressionAnnotationsAreNoFunctions(t *testing.T) {
	src := []byte(`module M where

f env = go env (1 :: Int)
  where
    go e n = e

-- g = go (2 :: Char)
h :: Int -> Int
h x = fromIntegral (x :: Int) + (3 :: Integer) + (4 :: Double)

k s = let n = (read s :: Int) in n
  where str = "(1 :: Text)"

m = foo
  (1
    :: Int)
  (Just 2 :: Maybe Int)

class C a where
  c1 :: a -> Int
  c1 _ = (0 :: Int)
`)
	result, err := NewHaskellExtractor().Extract("M.hs", src)
	require.NoError(t, err)

	var names []string
	for _, f := range nodesOfKind(result.Nodes, graph.KindFunction) {
		names = append(names, f.Name)
	}
	assert.ElementsMatch(t, []string{"f", "go", "h", "k", "c1"}, names)
}
