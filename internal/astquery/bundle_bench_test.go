package astquery

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/parser"
)

func runDetectorLoop(ctx context.Context, opts BundleOptions) ([]DetectorResult, error) {
	if len(opts.Detectors) == 0 {
		return nil, nil
	}
	out := make([]DetectorResult, len(opts.Detectors))
	var firstCtxErr error
	for i, name := range opts.Detectors {
		res, err := Run(ctx, Options{
			Detector:     name,
			Targets:      opts.Targets,
			SymbolLookup: opts.SymbolLookup,
			Resolver:     opts.Resolver,
			Limit:        opts.Limit,
			MaxMatchText: opts.MaxMatchText,
			ExcludeTests: opts.ExcludeTests,
			Concurrency:  opts.Concurrency,
		})
		out[i] = DetectorResult{
			Detector: name,
			Result:   res,
			Err:      err,
		}
		if err != nil && ctx.Err() != nil && firstCtxErr == nil {
			firstCtxErr = err
		}
	}
	return out, firstCtxErr
}

type benchCorpus struct {
	reviewSmallTargets []Target
	reviewCleanTargets []Target
	sastPkgTargets     []Target
	highMatchTargets   []Target
	goReviewDetectors  []string
	goSASTDetectors    []string
}

func buildBenchCorpus(b *testing.B) benchCorpus {
	b.Helper()
	root := b.TempDir()

	writeTargets := func(sub string, files map[string]string, names []string) []Target {
		dir := filepath.Join(root, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("mkdir %s: %v", dir, err)
		}
		targets := make([]Target, 0, len(names))
		for _, name := range names {
			abs := filepath.Join(dir, name)
			if err := os.WriteFile(abs, []byte(files[name]), 0o644); err != nil {
				b.Fatalf("write %s: %v", abs, err)
			}
			targets = append(targets, Target{
				AbsPath:   abs,
				GraphPath: sub + "/" + name,
				Language:  "go",
			})
		}
		return targets
	}

	// 1. review_go_4rules_small: 5 realistic ~200-line Go files (3 with hits, 2 clean) + 1 _test.go.
	reviewSmallFiles := make(map[string]string, 6)
	reviewSmallNames := []string{
		"handler_01.go",
		"handler_02.go",
		"service_03.go",
		"clean_04.go",
		"clean_05.go",
		"handler_01_test.go",
	}
	reviewSmallFiles["handler_01.go"] = makeReviewGoFile("reviewsmall", 1, true, true, false, false)
	reviewSmallFiles["handler_02.go"] = makeReviewGoFile("reviewsmall", 2, false, false, true, true)
	reviewSmallFiles["service_03.go"] = makeReviewGoFile("reviewsmall", 3, true, true, true, true)
	reviewSmallFiles["clean_04.go"] = makeCleanGoFile("reviewsmall", 4, 200)
	reviewSmallFiles["clean_05.go"] = makeCleanGoFile("reviewsmall", 5, 200)
	reviewSmallFiles["handler_01_test.go"] = makeReviewGoFile("reviewsmall", 99, true, true, true, true)

	// 2. review_go_4rules_clean: 5 zero-match clean ~200-line Go files.
	reviewCleanFiles := make(map[string]string, 5)
	reviewCleanNames := make([]string, 5)
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("clean_%02d.go", i)
		reviewCleanNames[i] = name
		reviewCleanFiles[name] = makeCleanGoFile("reviewclean", i, 200)
	}

	// 3. sast_go_package: 25 production ~250-line Go files (mix of SAST hits, review hits, and clean code) + 3 test files.
	sastFiles := make(map[string]string, 28)
	sastNames := make([]string, 0, 28)
	for i := 0; i < 25; i++ {
		name := fmt.Sprintf("pkg_%02d.go", i)
		sastNames = append(sastNames, name)
		if i%2 == 0 {
			sastFiles[name] = makeSASTGoFile("sastpkg", i/2)
		} else {
			sastFiles[name] = makeCleanGoFile("sastpkg", i, 250)
		}
	}
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("pkg_%02d_test.go", i)
		sastNames = append(sastNames, name)
		sastFiles[name] = makeSASTGoFile("sastpkg", 100+i)
	}

	// 4. high_match_retention: 20 files in ascending GraphPath order, ~200 fmt.Println hits/file + sparse inverted err check.
	highFiles := make(map[string]string, 20)
	highNames := make([]string, 20)
	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("log_%02d.go", i)
		highNames[i] = name
		highFiles[name] = makeHighMatchGoFile("highmatch", i, 200, i%4 == 0)
	}

	goReviewDetectors := []string{
		"go-unchecked-type-assertion",
		"go-inverted-err-check",
		"go-check-then-act-map",
		"go-loop-query-call",
	}

	var goSASTDetectors []string
	for _, d := range DetectorsByCategory(CategorySAST) {
		if _, ok := d.Languages["go"]; ok {
			goSASTDetectors = append(goSASTDetectors, d.Name)
		}
	}
	if len(goSASTDetectors) == 0 {
		b.Fatalf("expected Go SAST detectors, got 0")
	}

	return benchCorpus{
		reviewSmallTargets: writeTargets("review_small", reviewSmallFiles, reviewSmallNames),
		reviewCleanTargets: writeTargets("review_clean", reviewCleanFiles, reviewCleanNames),
		sastPkgTargets:     writeTargets("sast_pkg", sastFiles, sastNames),
		highMatchTargets:   writeTargets("high_match", highFiles, highNames),
		goReviewDetectors:  goReviewDetectors,
		goSASTDetectors:    goSASTDetectors,
	}
}

func makeCleanGoFile(pkg string, idx, targetLines int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "package %s\n\nimport \"strings\"\n\n", pkg)
	fmt.Fprintf(&sb, "type Record%d struct {\n\tID int\n\tName string\n\tTags []string\n\tScore float64\n}\n\n", idx)
	lines := 10
	fnIdx := 0
	for lines < targetLines {
		fmt.Fprintf(&sb, "func Process%d_%d(items []Record%d, prefix string) int {\n", idx, fnIdx, idx)
		fmt.Fprintf(&sb, "\ttotal := 0\n")
		fmt.Fprintf(&sb, "\tfor i := 0; i < len(items); i++ {\n")
		fmt.Fprintf(&sb, "\t\trec := items[i]\n")
		fmt.Fprintf(&sb, "\t\tif rec.ID <= 0 {\n")
		fmt.Fprintf(&sb, "\t\t\tcontinue\n")
		fmt.Fprintf(&sb, "\t\t}\n")
		fmt.Fprintf(&sb, "\t\tif strings.HasPrefix(rec.Name, prefix) {\n")
		fmt.Fprintf(&sb, "\t\t\ttotal += rec.ID + len(rec.Tags)\n")
		fmt.Fprintf(&sb, "\t\t} else {\n")
		fmt.Fprintf(&sb, "\t\t\ttotal += len(rec.Name)\n")
		fmt.Fprintf(&sb, "\t\t}\n")
		fmt.Fprintf(&sb, "\t}\n")
		fmt.Fprintf(&sb, "\treturn total\n")
		fmt.Fprintf(&sb, "}\n\n")
		lines += 16
		fnIdx++
	}
	return sb.String()
}

func makeReviewGoFile(pkg string, idx int, withAssert, withInvErr, withMapRace, withLoopQuery bool) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "package %s\n\nimport (\n\t\"errors\"\n\t\"strings\"\n)\n\n", pkg)
	fmt.Fprintf(&sb, "type store%d interface { Query(string, ...any) (any, error) }\n\n", idx)
	if withAssert {
		fmt.Fprintf(&sb, "func Unwrap%d(v any) string {\n\ts := v.(string)\n\treturn s\n}\n\n", idx)
	}
	if withInvErr {
		fmt.Fprintf(&sb, "func Check%d(flag bool) error {\n\terr := errors.New(\"bad\")\n\tif err == nil {\n\t\treturn err\n\t}\n\tif flag {\n\t\treturn nil\n\t}\n\treturn nil\n}\n\n", idx)
	}
	if withMapRace {
		fmt.Fprintf(&sb, "func CacheSet%d(cache map[string]int, k string, v int) {\n\tif _, ok := cache[k]; !ok {\n\t\tcache[k] = v\n\t}\n}\n\n", idx)
	}
	if withLoopQuery {
		fmt.Fprintf(&sb, "func LoadBatch%d(db store%d, ids []string) {\n\tfor _, id := range ids {\n\t\tdb.Query(\"SELECT 1\", id)\n\t}\n}\n\n", idx, idx)
	}
	// Pad with realistic clean helper functions to ~200 lines.
	for fnIdx := 0; fnIdx < 10; fnIdx++ {
		fmt.Fprintf(&sb, "func Helper%d_%d(vals []string, sep string) string {\n", idx, fnIdx)
		fmt.Fprintf(&sb, "\tout := make([]string, 0, len(vals))\n")
		fmt.Fprintf(&sb, "\tfor _, v := range vals {\n")
		fmt.Fprintf(&sb, "\t\tv = strings.TrimSpace(v)\n")
		fmt.Fprintf(&sb, "\t\tif v == \"\" {\n")
		fmt.Fprintf(&sb, "\t\t\tcontinue\n")
		fmt.Fprintf(&sb, "\t\t}\n")
		fmt.Fprintf(&sb, "\t\tout = append(out, v)\n")
		fmt.Fprintf(&sb, "\t}\n")
		fmt.Fprintf(&sb, "\treturn strings.Join(out, sep)\n")
		fmt.Fprintf(&sb, "}\n\n")
	}
	return sb.String()
}

func makeSASTGoFile(pkg string, idx int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "package %s\n\n", pkg)
	fmt.Fprintf(&sb, "import (\n\t\"crypto/tls\"\n\t\"database/sql\"\n\t\"encoding/xml\"\n\t\"expvar\"\n\t\"fmt\"\n\t\"html/template\"\n\t\"math/rand\"\n\t\"net/http\"\n\t\"os\"\n\t\"os/exec\"\n\t\"path/filepath\"\n\t\"strings\"\n)\n\n")
	fmt.Fprintf(&sb, "func Ops%d(v any, base, user, url string, hdr http.Header) {\n", idx)
	switch idx % 4 {
	case 0:
		fmt.Fprintf(&sb, "\t_ = exec.Command(\"sh\", \"-c\", user)\n")
		fmt.Fprintf(&sb, "\t_ = &tls.Config{InsecureSkipVerify: true}\n")
		fmt.Fprintf(&sb, "\t_ = template.HTML(user)\n")
		fmt.Fprintf(&sb, "\t_ = filepath.Join(base, user)\n")
		fmt.Fprintf(&sb, "\ts := v.(string)\n\t_ = s\n")
	case 1:
		fmt.Fprintf(&sb, "\t_, _ = sql.Open(\"postgres\", \"postgres://user:pass@localhost/db\")\n")
		fmt.Fprintf(&sb, "\t_ = os.Chmod(base, 0777)\n")
		fmt.Fprintf(&sb, "\t_ = os.Getenv(\"API_SECRET_KEY\")\n")
		fmt.Fprintf(&sb, "\t_ = expvar.NewInt(\"metric\")\n")
		fmt.Fprintf(&sb, "\t_ = &tls.Config{MinVersion: tls.VersionTLS10}\n")
	case 2:
		fmt.Fprintf(&sb, "\t_, _ = http.Get(url)\n")
		fmt.Fprintf(&sb, "\thdr.Set(\"Access-Control-Allow-Origin\", \"*\")\n")
		fmt.Fprintf(&sb, "\t_ = xml.NewDecoder(strings.NewReader(user))\n")
		fmt.Fprintf(&sb, "\t_ = exec.Command(fmt.Sprintf(\"/bin/%%s\", user))\n")
		fmt.Fprintf(&sb, "\t_ = rand.Int()\n")
	case 3:
		fmt.Fprintf(&sb, "\t_ = filepath.Join(base, user)\n")
		fmt.Fprintf(&sb, "\t_ = os.Getenv(\"DB_PASSWORD\")\n")
		fmt.Fprintf(&sb, "\t_ = &tls.Config{InsecureSkipVerify: true}\n")
		fmt.Fprintf(&sb, "\ts := v.(string)\n\t_ = s\n")
	}
	fmt.Fprintf(&sb, "}\n\n")

	// Pad to ~250 lines with realistic clean business logic.
	for fnIdx := 0; fnIdx < 13; fnIdx++ {
		fmt.Fprintf(&sb, "func Compute%d_%d(xs []int, tag string) (int, string) {\n", idx, fnIdx)
		fmt.Fprintf(&sb, "\tsum := 0\n")
		fmt.Fprintf(&sb, "\tfor i, x := range xs {\n")
		fmt.Fprintf(&sb, "\t\tif x < 0 {\n")
		fmt.Fprintf(&sb, "\t\t\tsum -= x\n")
		fmt.Fprintf(&sb, "\t\t} else {\n")
		fmt.Fprintf(&sb, "\t\t\tsum += x + i\n")
		fmt.Fprintf(&sb, "\t\t}\n")
		fmt.Fprintf(&sb, "\t}\n")
		fmt.Fprintf(&sb, "\tlabel := strings.TrimSpace(tag)\n")
		fmt.Fprintf(&sb, "\tif label == \"\" {\n")
		fmt.Fprintf(&sb, "\t\tlabel = \"default\"\n")
		fmt.Fprintf(&sb, "\t}\n")
		fmt.Fprintf(&sb, "\treturn sum, label\n")
		fmt.Fprintf(&sb, "}\n\n")
	}
	return sb.String()
}

func makeHighMatchGoFile(pkg string, idx, printCount int, withInvErr bool) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "package %s\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n)\n\n", pkg)
	fmt.Fprintf(&sb, "func EmitLogs%d() error {\n", idx)
	for i := 0; i < printCount; i++ {
		fmt.Fprintf(&sb, "\tfmt.Println(\"line\", %d, %d)\n", idx, i)
	}
	if withInvErr {
		fmt.Fprintf(&sb, "\terr := errors.New(\"oops\")\n\tif err == nil {\n\t\treturn err\n\t}\n")
	}
	fmt.Fprintf(&sb, "\treturn nil\n}\n")
	return sb.String()
}

func BenchmarkDetectorBundle(b *testing.B) {
	corpus := buildBenchCorpus(b)
	ctx := context.Background()
	workers := min(runtime.GOMAXPROCS(0), 4)

	runBench := func(
		b *testing.B,
		opts BundleOptions,
		fn func(context.Context, BundleOptions) ([]DetectorResult, error),
		check func(*testing.B, []DetectorResult),
	) {
		b.Helper()
		// 1 untimed warmup call to populate kindTables and sync.Pool caches
		// and validate fixtures before timing starts.
		warm, err := fn(ctx, opts)
		if err != nil {
			b.Fatalf("warmup error: %v", err)
		}
		for _, dr := range warm {
			if dr.Err != nil {
				b.Fatalf("warmup detector %s error: %v", dr.Detector, dr.Err)
			}
		}
		check(b, warm)

		before := parser.ParseCount()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := fn(ctx, opts)
			if err != nil || len(res) != len(opts.Detectors) {
				b.Fatalf("benchmark run failed: err=%v len=%d", err, len(res))
			}
		}
		b.StopTimer()
		after := parser.ParseCount()
		b.ReportMetric(float64(after-before)/float64(b.N), "parses/op")
	}

	b.Run("review_go_4rules_small", func(b *testing.B) {
		opts := BundleOptions{
			Detectors:    corpus.goReviewDetectors,
			Targets:      corpus.reviewSmallTargets,
			Resolver:     DefaultLanguageResolver,
			Limit:        5000,
			ExcludeTests: true,
			Concurrency:  workers,
		}
		check := func(b *testing.B, res []DetectorResult) {
			for _, dr := range res {
				if dr.Result.Total == 0 {
					b.Fatalf("expected matches for review rule %s, got 0", dr.Detector)
				}
				if dr.Result.FilesWalked != 5 {
					b.Fatalf("expected 5 non-test files walked for %s, got %d", dr.Detector, dr.Result.FilesWalked)
				}
			}
		}
		b.Run("run_loop", func(b *testing.B) {
			runBench(b, opts, runDetectorLoop, check)
		})
		b.Run("bundle", func(b *testing.B) {
			runBench(b, opts, RunBundle, check)
		})
	})

	b.Run("review_go_4rules_clean", func(b *testing.B) {
		opts := BundleOptions{
			Detectors:    corpus.goReviewDetectors,
			Targets:      corpus.reviewCleanTargets,
			Resolver:     DefaultLanguageResolver,
			Limit:        5000,
			ExcludeTests: true,
			Concurrency:  workers,
		}
		check := func(b *testing.B, res []DetectorResult) {
			for _, dr := range res {
				if dr.Result.Total != 0 {
					b.Fatalf("expected 0 matches on clean corpus for %s, got %d", dr.Detector, dr.Result.Total)
				}
				if dr.Result.FilesWalked != 5 {
					b.Fatalf("expected 5 files walked for %s, got %d", dr.Detector, dr.Result.FilesWalked)
				}
			}
		}
		b.Run("run_loop", func(b *testing.B) {
			runBench(b, opts, runDetectorLoop, check)
		})
		b.Run("bundle", func(b *testing.B) {
			runBench(b, opts, RunBundle, check)
		})
	})

	b.Run("sast_go_package", func(b *testing.B) {
		opts := BundleOptions{
			Detectors:    corpus.goSASTDetectors,
			Targets:      corpus.sastPkgTargets,
			Resolver:     DefaultLanguageResolver,
			Limit:        5000,
			ExcludeTests: true,
			Concurrency:  workers,
		}
		check := func(b *testing.B, res []DetectorResult) {
			totalHits := 0
			rulesHit := 0
			for _, dr := range res {
				if dr.Result.FilesWalked != 25 {
					b.Fatalf("expected 25 non-test files walked for %s, got %d", dr.Detector, dr.Result.FilesWalked)
				}
				if dr.Result.Total > 0 {
					totalHits += dr.Result.Total
					rulesHit++
				}
			}
			if totalHits == 0 || rulesHit < 12 {
				b.Fatalf("expected broad SAST hits across all 4 fixture templates, got totalHits=%d across rulesHit=%d", totalHits, rulesHit)
			}
		}
		b.Run("run_loop", func(b *testing.B) {
			runBench(b, opts, runDetectorLoop, check)
		})
		b.Run("bundle", func(b *testing.B) {
			runBench(b, opts, RunBundle, check)
		})
	})

	b.Run("high_match_retention", func(b *testing.B) {
		opts := BundleOptions{
			Detectors:    []string{"hygiene-go-fmt-println", "go-inverted-err-check"},
			Targets:      corpus.highMatchTargets,
			Resolver:     DefaultLanguageResolver,
			Limit:        50,
			ExcludeTests: true,
			Concurrency:  workers,
		}
		check := func(b *testing.B, res []DetectorResult) {
			if len(res) != 2 {
				b.Fatalf("expected 2 detector results, got %d", len(res))
			}
			if res[0].Result.Total != 4000 || !res[0].Result.Truncated || len(res[0].Result.Matches) != 50 {
				b.Fatalf("unexpected high-match result: total=%d truncated=%v len=%d",
					res[0].Result.Total, res[0].Result.Truncated, len(res[0].Result.Matches))
			}
			if res[1].Result.Total != 5 || res[1].Result.Truncated {
				b.Fatalf("unexpected sparse peer result: total=%d truncated=%v",
					res[1].Result.Total, res[1].Result.Truncated)
			}
		}
		b.Run("run_loop", func(b *testing.B) {
			runBench(b, opts, runDetectorLoop, check)
		})
		b.Run("bundle", func(b *testing.B) {
			runBench(b, opts, RunBundle, check)
		})
	})

	b.Run("single_detector", func(b *testing.B) {
		opts := Options{
			Detector:     "go-unchecked-type-assertion",
			Targets:      corpus.sastPkgTargets,
			Resolver:     DefaultLanguageResolver,
			Limit:        5000,
			ExcludeTests: true,
			Concurrency:  workers,
		}
		b.Run("run_single", func(b *testing.B) {
			warm, err := Run(ctx, opts)
			if err != nil {
				b.Fatalf("warmup Run error: %v", err)
			}
			if warm.Total == 0 || warm.FilesWalked != 25 {
				b.Fatalf("unexpected single_detector warmup: total=%d walked=%d", warm.Total, warm.FilesWalked)
			}
			before := parser.ParseCount()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := Run(ctx, opts)
				if err != nil || res.Total != warm.Total {
					b.Fatalf("Run failed: err=%v total=%d", err, res.Total)
				}
			}
			b.StopTimer()
			after := parser.ParseCount()
			b.ReportMetric(float64(after-before)/float64(b.N), "parses/op")
		})
		b.Run("bundle_single", func(b *testing.B) {
			bopts := BundleOptions{
				Detectors:    []string{opts.Detector},
				Targets:      opts.Targets,
				Resolver:     opts.Resolver,
				Limit:        opts.Limit,
				ExcludeTests: opts.ExcludeTests,
				Concurrency:  opts.Concurrency,
			}
			check := func(b *testing.B, res []DetectorResult) {
				if len(res) != 1 || res[0].Result.Total == 0 || res[0].Result.FilesWalked != 25 {
					b.Fatalf("unexpected bundle_single warmup: %+v", res)
				}
			}
			runBench(b, bopts, RunBundle, check)
		})
	})
}
