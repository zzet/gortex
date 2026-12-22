package indexer

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func chainOverlayTree() map[string]string {
	return map[string]string{
		"go.mod": "module example.com/fx\n\ngo 1.22\n\nrequire example.com/base v1.0.0\n",
		"core/core.go": `package core

type Options struct{ N int }

func Compute(o Options, scale int) int {
	return Helper(o.N) * scale
}

func Helper(n int) int {
	return n + 1
}
`,
		"core/extra.go": `package core

func Gone() int {
	return Helper(2)
}

func Keep() int {
	return Helper(1)
}
`,
		"app/caller.go": `package app

import "example.com/fx/core"

func Run() int {
	return core.Compute(core.Options{N: 1}, 2)
}
`,
		"app/other.go": `package app

import "example.com/fx/core"

func Other() int {
	return core.Gone() + core.Keep()
}
`,
		"app/oldname.go": `package app

func Renamed() int {
	return Run()
}
`,
		// A literal two files emit: its one node is the smaller file's copy.
		"shared/x.go": "package shared\n\nimport \"errors\"\n\nfunc X() error {\n\treturn errors.New(\"boom\")\n}\n",
		"shared/y.go": "package shared\n\nimport \"errors\"\n\n// Y is the larger file.\nfunc Y() error {\n\tif true {\n\t\treturn errors.New(\"boom\")\n\t}\n\treturn nil\n}\n",
		// HTTP routes (contracts), one ID shared by two files.
		"api/routes.go": "package api\n\nimport \"github.com/gin-gonic/gin\"\n\nfunc setupRoutes(r *gin.Engine) {\n\tr.GET(\"/api/users\", listUsers)\n\tr.POST(\"/api/items\", createItem)\n}\n\nfunc listUsers()  {}\nfunc createItem() {}\n",
		"api/more.go":   "package api\n\nimport \"github.com/gin-gonic/gin\"\n\nfunc moreRoutes(r *gin.Engine) {\n\tr.GET(\"/api/users\", listUsersToo)\n}\n\nfunc listUsersToo() {}\n",
		"web/app.module.ts": `import { Module } from "@nestjs/common";
import { Logger, ConsoleLogger } from "./logger";

@Module({
  providers: [{ provide: Logger, useClass: ConsoleLogger }],
})
export class AppModule {}
`,
		"web/logger.ts": `export class Logger {}
export class ConsoleLogger extends Logger {}
export class FileLogger extends Logger {}
`,
	}
}

// chainOverlayEdit is one working-tree edit of the chain.
type chainOverlayEdit struct {
	name  string
	write map[string]string
	drop  []string
}

func chainOverlayEdits() []chainOverlayEdit {
	return []chainOverlayEdit{
		{name: "signature", write: map[string]string{"go.mod": "module example.com/fx\n\ngo 1.22\n\nrequire (\n\texample.com/base v1.0.0\n\texample.com/dep v1.2.3\n)\n", "core/core.go": `package core

type Options struct{ N int }

func Compute(o Options) int {
	return Helper(o.N)
}

func Helper(n int) int {
	return n + 1
}
`}},
		{name: "rename_symbol", write: map[string]string{"api/routes.go": "package api\n\nimport \"github.com/gin-gonic/gin\"\n\nfunc setupRoutes(r *gin.Engine) {\n\tr.GET(\"/api/users\", listUsers)\n\tr.POST(\"/api/things\", createItem)\n}\n\nfunc listUsers()  {}\nfunc createItem() {}\n", "core/core.go": `package core

type Options struct{ N int }

func Compute(o Options) int {
	return Assist(o.N)
}

func Assist(n int) int {
	return n + 1
}
`}},
		{name: "remove_declaration", write: map[string]string{"core/extra.go": `package core

func Keep() int {
	return Assist(1)
}
`}},
		{name: "add_file", write: map[string]string{"app/added.go": `package app

import "example.com/fx/core"

func Added() int {
	return core.Keep() + Run()
}
`}},
		{name: "delete_file", drop: []string{"app/other.go", "api/more.go"}},
		{name: "rename_file", drop: []string{"app/oldname.go"}, write: map[string]string{"app/newname.go": `package app

func Renamed() int {
	return Run() + Added()
}
`}},
		{name: "remove_provider_target", write: map[string]string{"shared/x.go": "package shared\n\nfunc X() error {\n\treturn nil\n}\n", "web/logger.ts": `export class Logger {}
export class FileLogger extends Logger {}
`}},
		{name: "rebind_provider", write: map[string]string{"web/app.module.ts": `import { Module } from "@nestjs/common";
import { Logger, FileLogger } from "./logger";

@Module({
  providers: [{ provide: Logger, useClass: FileLogger }],
})
export class AppModule {}
`}},
	}
}

// resetChainOverlayCaches empties every per-stack cache a delta keeps.
func resetChainOverlayCaches() {
	resetAllEditDeltaStackCaches()
}

func renderChainEdges(edges []*graph.Edge) []string {
	out := make([]string, 0, len(edges))
	for _, e := range edges {
		if e == nil {
			continue
		}
		out = append(out, fmt.Sprintf("%s>%s|%s|%s:%d", e.From, e.To, e.Kind, e.FilePath, e.Line))
	}
	sort.Strings(out)
	return out
}

func renderChainEdgeMap(m map[string][]*graph.Edge) []string {
	var out []string
	for k, edges := range m {
		for _, line := range renderChainEdges(edges) {
			out = append(out, k+"="+line)
		}
	}
	sort.Strings(out)
	return out
}

// chainOverlayRows counts, per comparison, the rows the uncached reads
// served over the whole run: a comparison of two empty answers proves
// nothing, so the run requires each read to have served rows somewhere.
var chainOverlayRows = map[string]int{}

// chainOverlaySame fails when two renders differ, naming the first rows
// either side has alone.
func chainOverlaySame(t *testing.T, what string, cached, plain []string) {
	t.Helper()
	name := t.Name()
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	chainOverlayRows[name] += len(plain)
	if strings.Join(cached, "\n") == strings.Join(plain, "\n") {
		return
	}
	have := make(map[string]int)
	for _, line := range plain {
		have[line]++
	}
	var extra, missing []string
	for _, line := range cached {
		if have[line] > 0 {
			have[line]--
			continue
		}
		extra = append(extra, line)
	}
	for line, n := range have {
		for ; n > 0; n-- {
			missing = append(missing, line)
		}
	}
	sort.Strings(missing)
	if len(extra) > 5 {
		extra = extra[:5]
	}
	if len(missing) > 5 {
		missing = missing[:5]
	}
	t.Fatalf("%s: the cached read differs from the uncached one (%d rows against %d)\nonly cached: %v\nonly uncached: %v",
		what, len(cached), len(plain), extra, missing)
}
