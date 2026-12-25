package query

import (
	"fmt"
	"strings"
	"testing"
)

// layeredBenchWords name the benchmark corpus: every symbol is three of them
// plus a number that keeps each name unique, so an exact name has one
// declaration and a two-word query matches a large share of the corpus, as a
// common term does in a real repository.
var layeredBenchWords = []string{
	"config", "loader", "server", "client", "handler", "parse", "store", "cache",
	"index", "query", "graph", "node", "edge", "search", "token", "session",
	"request", "response", "writer", "reader",
}

const (
	layeredBenchSymbols     = 24000
	layeredBenchPerFile     = 10
	layeredBenchCommitFiles = 30
)

func layeredBenchSymbol(i int, file, extra string) layeredSymbol {
	n := len(layeredBenchWords)
	words := []string{layeredBenchWords[i%n], layeredBenchWords[(i/n)%n], layeredBenchWords[(i/(n*n))%n]}
	var name strings.Builder
	for _, w := range words {
		name.WriteString(strings.ToUpper(w[:1]) + w[1:])
	}
	tokens := strings.Join(words, " ")
	if extra != "" {
		tokens += " " + extra
	}
	return layeredSymbol{file: file, name: fmt.Sprintf("%s%d", name.String(), i/(n*n*n)), tokens: tokens, line: 3 + 4*(i%layeredBenchPerFile)}
}

func layeredBenchFile(f int) string { return fmt.Sprintf("repo/pkg%03d/file%04d.go", f/50, f) }

// layeredBenchCorpus is the base tree and two commit layers that each rewrite
// layeredBenchCommitFiles files of it.
func layeredBenchCorpus() ([]layeredSymbol, []layeredCommit) {
	base := make([]layeredSymbol, 0, layeredBenchSymbols)
	for i := range layeredBenchSymbols {
		base = append(base, layeredBenchSymbol(i, layeredBenchFile(i/layeredBenchPerFile), ""))
	}
	commits := make([]layeredCommit, 2)
	for c := range commits {
		for f := range layeredBenchCommitFiles {
			file := 7 + 61*f + 13*c
			for k := range layeredBenchPerFile {
				i := file*layeredBenchPerFile + k
				commits[c].symbols = append(commits[c].symbols, layeredBenchSymbol(i, layeredBenchFile(file), fmt.Sprintf("commit%d", c)))
			}
		}
	}
	return base, commits
}

// BenchmarkLayeredViewSearchSymbols times search_symbols' engine call over
// one store: on the indexed corpus alone (the main checkout) and through a
// view of the base plus two commit layers.
func BenchmarkLayeredViewSearchSymbols(b *testing.B) {
	base, commits := layeredBenchCorpus()
	engines := []struct {
		name   string
		engine *Engine
	}{
		{"single-layer", newFreshEngine(b, base)},
		{"three-layers", newLayeredViewEngine(b, base, commits)},
	}
	queries := []struct{ name, query string }{
		{"exact", "ServerHandlerConfig0"},
		{"fuzzy", "server handler"},
	}
	for _, e := range engines {
		for _, q := range queries {
			b.Run(e.name+"/"+q.name, func(b *testing.B) {
				if len(e.engine.SearchSymbols(q.query, 20)) == 0 {
					b.Fatalf("%q answered nothing", q.query)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					e.engine.SearchSymbols(q.query, 20)
				}
			})
		}
	}
}
