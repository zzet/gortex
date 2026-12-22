//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// benchProviderBase mirrors bench/load's TypeScript edit probe: Example on
// line 1 (the edit anchor), an intra-file caller on line 2, then fixtures.
const benchProviderBase = "export function Example(): number { return 1; }\n" +
	"export function Caller(): number { return Example(); }\n" +
	"export function FixtureOne(): number { return 1; }\n" +
	"export function FixtureTwo(): number { return 2; }\n" +
	"export function FixtureThree(): number { return 3; }\n" +
	"export function FixtureFour(): number { return 4; }\n" +
	"export function FixtureFive(): number { return 5; }\n" +
	"export function FixtureSix(): number { return 6; }\n" +
	"export function FixtureSeven(): number { return 7; }\n" +
	"export function FixtureEight(): number { return 8; }\n"

const benchAnchor = "export function Example(): number { return 1; }\n"

func benchWrite(b *testing.B, path, content string) {
	b.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkResolutionUnchangedForPoints measures a warm caller save with
// 64 configs sharing directory ancestors, including a submodule-style gitdir.
func BenchmarkResolutionUnchangedForPoints(b *testing.B) {
	for _, submodule := range []bool{false, true} {
		b.Run(fmt.Sprintf("submodule=%t", submodule), func(b *testing.B) {
			root := b.TempDir()
			benchWrite(b, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
			if submodule {
				benchWrite(b, filepath.Join(root, ".git/modules/packages/HEAD"), "ref: refs/heads/main\n")
				benchWrite(b, filepath.Join(root, "packages/.git"), "gitdir: ../.git/modules/packages\n")
			}
			for i := range 64 {
				benchWrite(b, filepath.Join(root, fmt.Sprintf("packages/group%d/app%d/tsconfig.json", i%4, i)), `{"compilerOptions":{"baseUrl":"."}}`)
			}
			points := []string{filepath.Join(root, "packages/group0/app0/src/page.ts")}
			benchWrite(b, points[0], "export const page = 1")
			// Exercise the stable-stat fast path rather than the racy write window.
			now := time.Now().Add(time.Hour)
			inputs, err := discoverResolutionInputsWithClock(root, nil, func() time.Time { return now })
			if err != nil || len(inputs.reads) != 64 {
				b.Fatalf("expected 64 inputs: %v", err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if !inputs.unchangedForPoints(root, points, nil) {
					b.Fatal("unchanged save required discovery")
				}
			}
		})
	}
}

// benchWriteNewer writes content with an mtime strictly after the file's
// previous one, so a save inside one clock tick is still seen as stale.
func benchWriteNewer(b *testing.B, path, content string) {
	b.Helper()
	var prev time.Time
	if info, err := os.Stat(path); err == nil {
		prev = info.ModTime()
	}
	benchWrite(b, path, content)
	next := time.Now()
	if !next.After(prev) {
		next = prev.Add(time.Millisecond)
	}
	if err := os.Chtimes(path, next, next); err != nil {
		b.Fatal(err)
	}
}

// benchNonNuxtRepo seeds a non-Nuxt TS repository with a tsconfig paths
// alias, the edited provider and a consumer that binds through the alias,
// keeps one unresolved call and, when withLib, imports the npm library.
func benchNonNuxtRepo(b *testing.B, root string, withLib bool) string {
	b.Helper()
	pkg := `{"name":"@bench/app","version":"1.0.0"}`
	consumer := "import { Example, missing } from '@/provider'\n" +
		"export function Use(): number { missing(); return Example(); }\n"
	if withLib {
		pkg = `{"name":"@bench/app","version":"1.0.0","dependencies":{"@bench/lib":"^1.0.0"}}`
		consumer = "import { Example, missing } from '@/provider'\n" +
			"import { LibHelper } from '@bench/lib'\n" +
			"export function Use(): number { missing(); return Example() + LibHelper(); }\n"
	}
	benchWrite(b, filepath.Join(root, "package.json"), pkg)
	benchWrite(b, filepath.Join(root, "tsconfig.base.json"), `{"compilerOptions":{"baseUrl":"."}}`)
	benchWrite(b, filepath.Join(root, "tsconfig.json"), `{"extends":"./tsconfig.base.json","compilerOptions":{"paths":{"@/*":["src/*"]}}}`)
	provider := filepath.Join(root, "src", "provider.ts")
	benchWrite(b, provider, benchProviderBase)
	benchWrite(b, filepath.Join(root, "src", "consumer.ts"), consumer)
	return provider
}

// BenchmarkNonNuxtTSPointSave measures one watcher-shaped TS save through a
// MultiIndexer over a concrete SQLite store: bench/load's insert-after-anchor
// edit (accumulating markers), its unused-export replacement, and the
// insert edit in a two-repository workspace with an npm dependency.
func BenchmarkNonNuxtTSPointSave(b *testing.B) {
	shapes := []struct {
		name    string
		multi   bool
		replace bool
	}{
		{name: "single_repo_insert_anchor"},
		{name: "single_repo_replace_export", replace: true},
		{name: "multi_repo_insert_anchor", multi: true},
	}
	for _, shape := range shapes {
		b.Run(shape.name, func(b *testing.B) {
			dir := b.TempDir()
			appRoot := filepath.Join(dir, "app")
			provider := benchNonNuxtRepo(b, appRoot, shape.multi)
			entries := []config.RepoEntry{{Path: appRoot, Name: "app"}}
			if shape.multi {
				libRoot := filepath.Join(dir, "lib")
				benchWrite(b, filepath.Join(libRoot, "package.json"),
					`{"name":"@bench/lib","version":"1.0.0","main":"./src/index.ts","exports":{".":"./src/index.ts"}}`)
				benchWrite(b, filepath.Join(libRoot, "src", "index.ts"), "export function LibHelper(): number { return 1; }\n")
				entries = append(entries, config.RepoEntry{Path: libRoot, Name: "lib"})
			}

			store, err := store_sqlite.Open(filepath.Join(b.TempDir(), "g.sqlite"))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = store.Close() })
			configFile := filepath.Join(b.TempDir(), "config.yaml")
			gc := &config.GlobalConfig{Repos: entries}
			gc.SetConfigPath(configFile)
			if err := gc.Save(); err != nil {
				b.Fatal(err)
			}
			cm, err := config.NewConfigManager(configFile)
			if err != nil {
				b.Fatal(err)
			}
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
			for _, entry := range entries {
				if _, err := mi.TrackRepo(entry); err != nil {
					b.Fatal(err)
				}
			}
			idx := mi.GetIndexer("app")
			if idx == nil {
				b.Fatal("app repository not tracked")
			}
			var resolveFiles atomic.Int64
			idx.incrementalCatchupHook = func(kind string, files []string) {
				if kind == "resolve" {
					resolveFiles.Add(int64(len(files)))
				}
			}

			content := benchProviderBase
			edit := func(i int) {
				marker := fmt.Sprintf("export function GortexLoadMarkerA0S%d(): number { return Example(); }\n", i)
				if shape.replace {
					content = benchProviderBase
				}
				content = strings.Replace(content, benchAnchor, benchAnchor+"\n"+marker, 1)
				benchWriteNewer(b, provider, content)
				if _, err := mi.IncrementalReindexRepo("app", []string{provider}); err != nil {
					b.Fatal(err)
				}
			}
			// One warm-up save settles first-save state outside the timer.
			edit(0)
			resolveFiles.Store(0)

			before := store.WriteMark()
			b.ResetTimer()
			for i := 1; i <= b.N; i++ {
				edit(i)
			}
			b.StopTimer()
			split := store.WriteMark().Since(before)
			n := float64(b.N)
			b.ReportMetric(float64(resolveFiles.Load())/n, "resolve_files/op")
			b.ReportMetric(float64(split.Rows.Total())/n, "rows_written/op")
			b.ReportMetric(float64(split.Reindex.Updated+split.Reindex.Deleted+split.Reindex.Inserted)/n, "reindex_rows/op")
			b.ReportMetric(float64(split.Transactions)/n, "txns/op")
			b.ReportMetric(float64(split.WriterWALWrites)/n, "wal_writes/op")
			b.ReportMetric(float64(split.WALBytes())/n, "wal_bytes/op")
		})
	}
}
