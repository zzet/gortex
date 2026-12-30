package languages

import (
	"maps"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestAnnotationOwners(t *testing.T) {
	type site struct {
		owner, name string
		line        int
	}
	for _, tc := range []struct {
		path string
		ext  parser.Extractor
		src  string
		want []site
	}{
		{"item.cs", NewCSharpExtractor(), `[Tag] class Item {
    [JsonProperty]
    public string Name { get; set; }
    [Tag] public int Count;
    [Inject] public Item() {}
}
enum Color {
    [Tag] Green, Blue
}`, []site{
			{"Item", "Tag", 1},
			{"Item.Name", "JsonProperty", 2},
			{"Item.Count", "Tag", 4},
			{"Item.<init>", "Inject", 5},
			{"Color.Green", "Tag", 8},
		}},
		{"partial.cs", NewCSharpExtractor(), `partial class Item {
    [A] public partial string Name { get; }
    [B] public partial string Name { get => ""; }
}`, []site{
			{"Item.Name", "A", 2},
			{"Item.Name", "B", 3},
		}},
		{"fields.cs", NewCSharpExtractor(), `class Item {
    [A, B] public int X;
    [Tag] public int Y, Z;
}`, []site{
			{"Item.X", "A", 2},
			{"Item.X", "B", 2},
			{"Item.Y", "Tag", 3},
			{"Item.Z", "Tag", 3},
		}},
		{"cli.rs", NewRustExtractor(), `struct Cli {
    #[arg(long)]
    verbose: bool,
    #[arg(short)] count: usize,
    quiet: bool,
}`, []site{
			{"Cli.verbose", "arg", 2},
			{"Cli.count", "arg", 4},
		}},
		{"item.kt", NewKotlinExtractor(), `@JvmField val top = 0
class Item(@field:Key val key: String, @Other input: Int) {
    @JvmField val name: String = "a"
    companion object Factory {
        @JvmField val id = 1
    }
    fun run() {
        @Suppress("unused") val temp = true
    }
    init {
        @Suppress("unused") val local = 2
    }
}
enum class Mode {
    Fast, Slow;
    @Label val title = "name"
}
`, []site{
			{"top", "JvmField", 1},
			{"Item", "Key", 2},
			{"Item", "JvmField", 3},
			{"Item.id", "JvmField", 5},
			{"Item.run", "Suppress", 8},
			{"Item", "Suppress", 11},
			{"Mode", "Label", 16},
		}},
		{"box.kt", NewKotlinExtractor(), `@Key class Box(
    @Key val key: String)
`, []site{
			{"Box", "Key", 1},
			{"Box", "Key", 2},
		}},
		{"use.swift", NewSwiftExtractor(), `@testable import Core
@MainActor
func each(_ body: @escaping @Sendable () -> Void) {}
class Item: @preconcurrency Marker {
    func use(_ x: inout Int,
             _ f: @escaping () -> Void) {}
}
protocol P {
    func apply(_ f: @Sendable () -> Void)
}
extension Foreign: @retroactive Marker {}
`, []site{
			{"", "testable", 1},
			{"each", "MainActor", 2},
			{"each", "escaping", 3},
			{"each", "Sendable", 3},
			{"Item", "preconcurrency", 4},
			{"Item.use", "escaping", 6},
			{"P", "Sendable", 9},
			{"", "retroactive", 11},
		}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			result, err := tc.ext.Extract(tc.path, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			nodes := map[string]int{}
			for _, n := range result.Nodes {
				nodes[n.ID]++
			}
			want := map[site]int{}
			for _, w := range tc.want {
				owner := tc.path
				if w.owner != "" {
					owner += "::" + w.owner
				}
				want[site{owner, AnnotationNodeID(tc.ext.Language(), w.name), w.line}]++
			}
			got := map[site]int{}
			for _, e := range result.Edges {
				if e.Kind != graph.EdgeAnnotated {
					continue
				}
				if e.FilePath != tc.path || nodes[e.From] != 1 || nodes[e.To] != 1 {
					t.Errorf("invalid annotation endpoints or file: %+v", e)
				}
				got[site{e.From, e.To, e.Line}]++
			}
			if !maps.Equal(got, want) {
				t.Errorf("annotated edges = %v, want %v", got, want)
			}
		})
	}
}
