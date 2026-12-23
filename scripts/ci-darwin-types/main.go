// Command ci-darwin-types type-checks the module and its tests as the macOS
// runner builds them, from any host. Linux and Windows jobs never compile a
// macOS file, nor portable code against one, so without this a pull request
// that runs no macOS job could break the macOS build.
//
// It needs no C compiler: go list picks the files for darwin/arm64 with cgo on,
// and go/types checks them from source with C names left unchecked. C sources,
// assembly and linking are not covered.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

type listedPackage struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	CgoFiles   []string
	Imports    []string
	ImportMap  map[string]string
	Module     *struct {
		Main      bool
		GoVersion string
	}
}

func main() {
	dir := flag.String("C", ".", "module directory")
	flag.Parse()
	patterns := flag.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	checked, problems, err := check(*dir, patterns)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ci-darwin-types:", err)
		os.Exit(2)
	}
	for _, p := range problems {
		fmt.Println(p)
	}
	if len(problems) > 0 {
		fmt.Printf("darwin/arm64: %d type error(s)\n", len(problems))
		os.Exit(1)
	}
	fmt.Printf("darwin/arm64: %d module packages and test variants type-check\n", checked)
}

// check returns how many packages of the main module it checked and every type
// error found, in the module or in a dependency.
func check(dir string, patterns []string) (int, []string, error) {
	pkgs, err := list(dir, patterns)
	if err != nil {
		return 0, nil, err
	}
	type result struct {
		done chan struct{}
		pkg  *types.Package
	}
	results := make(map[string]*result, len(pkgs))
	for _, p := range pkgs {
		results[p.ImportPath] = &result{done: make(chan struct{})}
	}
	var (
		mu       sync.Mutex
		problems []string
		wg       sync.WaitGroup
		slots    = make(chan struct{}, runtime.GOMAXPROCS(0))
		fset     = token.NewFileSet()
		checked  int
	)
	report := func(text string) {
		mu.Lock()
		defer mu.Unlock()
		if !slices.Contains(problems, text) { // test variants repeat a package's errors
			problems = append(problems, text)
		}
	}
	for _, p := range pkgs {
		own := p.Module != nil && p.Module.Main
		if own {
			checked++
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := results[p.ImportPath]
			defer close(res.done)
			// go list -deps lists dependencies first and import cycles are
			// refused there, so waiting for them cannot deadlock.
			for _, path := range p.Imports {
				if dep := results[path]; dep != nil {
					<-dep.done
				}
			}
			slots <- struct{}{}
			defer func() { <-slots }()
			var files []*ast.File
			for _, name := range slices.Concat(p.GoFiles, p.CgoFiles) {
				if !filepath.IsAbs(name) {
					name = filepath.Join(p.Dir, name)
				}
				file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
				if err != nil {
					report(err.Error())
				}
				if file != nil {
					files = append(files, file)
				}
			}
			conf := types.Config{
				FakeImportC:      true,
				IgnoreFuncBodies: !own,
				Sizes:            types.SizesFor("gc", "arm64"),
				Error: func(err error) {
					// Follows from a value whose type is a C name, or from an
					// error that is reported on its own.
					if !strings.Contains(err.Error(), "with invalid type") {
						report(err.Error())
					}
				},
				Importer: importerFunc(func(path string) (*types.Package, error) {
					if path == "unsafe" {
						return types.Unsafe, nil
					}
					if mapped := p.ImportMap[path]; mapped != "" {
						path = mapped
					}
					if dep := results[path]; dep != nil && dep.pkg != nil {
						return dep.pkg, nil
					}
					return nil, fmt.Errorf("package %s is not listed for darwin", path)
				}),
			}
			if p.Module != nil && p.Module.GoVersion != "" {
				conf.GoVersion = "go" + p.Module.GoVersion
			}
			path, _, _ := strings.Cut(p.ImportPath, " ")
			res.pkg, _ = conf.Check(path, fset, files, nil) // errors reach report
		}()
	}
	wg.Wait()
	if checked == 0 {
		return 0, nil, errors.New("no packages of the main module matched")
	}
	slices.Sort(problems)
	return checked, problems, nil
}

type importerFunc func(string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

// list returns the packages, their test variants and all dependencies as the
// macOS runner builds them, dependencies first.
func list(dir string, patterns []string) ([]listedPackage, error) {
	args := append([]string{"list", "-deps", "-test", "-json=ImportPath,Dir,GoFiles,CgoFiles,Imports,ImportMap,Module", "--"}, patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w\n%s", err, stderr.String())
	}
	var pkgs []listedPackage
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var p listedPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return pkgs, nil
		} else if err != nil {
			return nil, fmt.Errorf("go list output: %w", err)
		}
		// unsafe has no source to check; a generated test main has no file yet.
		if p.ImportPath == "unsafe" || strings.HasSuffix(p.ImportPath, ".test") {
			continue
		}
		pkgs = append(pkgs, p)
	}
}
