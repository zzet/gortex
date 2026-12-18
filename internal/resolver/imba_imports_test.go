package resolver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
)

func TestImbaRelativeImports(t *testing.T) {
	files := map[string]*graph.Node{}
	for _, id := range []string{"viewer/profile.imba", "viewer/lib/index.imba2", "viewer/other.ts"} {
		files[id] = &graph.Node{Kind: graph.KindFile, ID: id, FilePath: id}
	}
	const symbol = "viewer/profile.imba::validProfiles"
	files[symbol] = &graph.Node{Kind: graph.KindFunction, ID: symbol, Name: "validProfiles"}
	lookup := func(id string) *graph.Node { return files[id] }
	resolve := func(spec string) string {
		return resolveJSTSImportTarget(lookup, nil, "viewer/app.imba", spec)
	}
	assert.Equal(t, "viewer/profile.imba", resolve("./profile.js"))
	assert.Equal(t, symbol, resolve("./profile.js::validProfiles"))
	assert.Equal(t, "viewer/profile.imba", resolve("./profile.imba"))
	assert.Equal(t, "viewer/profile.imba", resolve("./profile"))
	assert.Equal(t, "viewer/lib/index.imba2", resolve("./lib"))
	assert.Equal(t, "viewer/other.ts", resolve("./other"))
	assert.Empty(t, resolve("node:fs"))
	files["viewer/profile.js"] = &graph.Node{Kind: graph.KindFile, ID: "viewer/profile.js"}
	assert.Equal(t, "viewer/profile.js", resolve("./profile.js"))
	files["viewer/profile.imba"].Language = "imba"
	files["viewer/profile.js"].Meta = map[string]any{"generated_by": "imba", "generated_from": "viewer/profile.imba"}
	assert.Equal(t, symbol, resolve("./profile.js::validProfiles"))
	assert.Equal(t, "viewer/profile.imba", resolveJSTSImportTarget(lookup, nil, "viewer/app.imba2", "./profile.js"))
	assert.Equal(t, "viewer/profile.js", resolveJSTSImportTarget(lookup, nil, "viewer/app.js", "./profile.js"))
	files["viewer/profile.js"].Meta["generated_from"] = "../other/profile.imba"
	assert.Equal(t, "viewer/profile.js", resolve("./profile.js"))
}
