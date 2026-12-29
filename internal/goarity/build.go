package goarity

import (
	"bytes"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Source is one Go file. Its name matters because a suffix such as
// _windows.go is a build constraint.
type Source struct {
	Name string
	Text []byte
}

// ports are the platforms Go builds for, from `go tool dist list`. A platform
// missing here can only hide a broken call, never invent one.
var ports = strings.Fields(`linux/amd64 linux/386 linux/arm linux/arm64 linux/loong64 linux/mips linux/mips64
	linux/mips64le linux/mipsle linux/ppc64 linux/ppc64le linux/riscv64 linux/s390x
	windows/amd64 windows/386 windows/arm64 darwin/amd64 darwin/arm64 ios/amd64 ios/arm64
	android/amd64 android/386 android/arm android/arm64 js/wasm wasip1/wasm
	freebsd/amd64 freebsd/386 freebsd/arm freebsd/arm64 netbsd/amd64 netbsd/386 netbsd/arm netbsd/arm64
	openbsd/amd64 openbsd/386 openbsd/arm openbsd/arm64 openbsd/ppc64 openbsd/riscv64
	dragonfly/amd64 solaris/amd64 illumos/amd64 aix/ppc64 plan9/amd64 plan9/386 plan9/arm`)

// maxCustomTags bounds the combinations BuildTogether tries. Files that name
// more tags than this count as built together, so that no broken call is hidden.
const maxCustomTags = 3

// BuildTogether reports whether some build includes both files, so that a
// declaration in one can be what a call in the other reaches. A file for Unix
// and one for Windows never meet, while a file without constraints meets both.
func BuildTogether(a, b Source) bool {
	custom, releases, needsCgo := mentionedTags(a, b)
	if len(custom) > maxCustomTags {
		return true
	}
	for _, port := range ports {
		goos, goarch, _ := strings.Cut(port, "/")
		for _, release := range releases {
			for _, cgo := range []bool{true, false} {
				if needsCgo && !cgo {
					continue
				}
				for set := range 1 << len(custom) {
					ctx := build.Context{GOOS: goos, GOARCH: goarch, Compiler: "gc", CgoEnabled: cgo, ReleaseTags: release}
					for i, tag := range custom {
						if set&(1<<i) != 0 {
							ctx.BuildTags = append(ctx.BuildTags, tag)
						}
					}
					if includes(ctx, a) && includes(ctx, b) {
						return true
					}
				}
			}
		}
	}
	return false
}

func includes(ctx build.Context, src Source) bool {
	ctx.OpenFile = func(string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(src.Text)), nil
	}
	ok, err := ctx.MatchFile("", filepath.Base(src.Name))
	return err == nil && ok
}

// mentionedTags lists the tags a user would set to build the files, and the
// release tags of each Go version they tell apart. needsCgo reports a file that
// imports "C", which a build leaves out without cgo though MatchFile does not.
func mentionedTags(files ...Source) (custom []string, releases [][]string, needsCgo bool) {
	platform := []string{"unix", "cgo", "gc", "gccgo"}
	for _, port := range ports {
		goos, goarch, _ := strings.Cut(port, "/")
		platform = append(platform, goos, goarch)
	}
	var minors []int
	for _, src := range files {
		file, err := parser.ParseFile(token.NewFileSet(), "", src.Text, parser.ImportsOnly|parser.ParseComments)
		if err != nil {
			continue
		}
		for _, spec := range file.Imports {
			needsCgo = needsCgo || spec.Path.Value == `"C"`
		}
		for _, expr := range constraints(file) {
			// Eval visits every tag: neither operator short-circuits.
			expr.Eval(func(tag string) bool {
				if version, ok := strings.CutPrefix(tag, "go1."); ok {
					if minor, err := strconv.Atoi(version); err == nil {
						minors = append(minors, minor-1, minor)
						return true
					}
				}
				if !slices.Contains(platform, tag) && !slices.Contains(custom, tag) {
					custom = append(custom, tag)
				}
				return true
			})
		}
	}
	if len(minors) == 0 {
		return custom, [][]string{build.Default.ReleaseTags}, needsCgo
	}
	slices.Sort(minors)
	for _, minor := range slices.Compact(minors) {
		var tags []string
		for v := 1; v <= minor; v++ {
			tags = append(tags, "go1."+strconv.Itoa(v))
		}
		releases = append(releases, tags)
	}
	return custom, releases, needsCgo
}

func constraints(file *ast.File) []constraint.Expr {
	var out []constraint.Expr
	for _, group := range file.Comments {
		for _, comment := range group.List {
			if comment.Pos() > file.Package {
				return out
			}
			if expr, err := constraint.Parse(comment.Text); err == nil {
				out = append(out, expr)
			}
		}
	}
	return out
}
