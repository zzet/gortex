package goarity

import (
	"bytes"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io"
	"os"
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

// maxCustomTags bounds the combinations of tags to try. For files that name more,
// each use of such a tag counts as met, so that no broken call is hidden. What
// the files say about the platform, cgo and the Go version still holds.
const maxCustomTags = 3

// BuildTogether reports whether some build includes both files, so that a
// declaration in one can be what a call in the other reaches. A file for Unix
// and one for Windows never meet, while a file without constraints meets both.
func BuildTogether(a, b Source) bool {
	custom, releases, needsCgo := mentionedTags(a, b)
	if len(custom) > maxCustomTags {
		a, b, custom = withoutTags(a, custom), withoutTags(b, custom), nil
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

// BuiltHere reports whether the build for this system includes both files:
// plain with no tags but those of GOFLAGS, tagged with some set of the tags that
// the files name. A plain build counts as tagged, too. With more tags than
// maxCustomTags, tagged can be true for files whose tags contradict each other.
func BuiltHere(a, b Source) (plain, tagged bool) {
	ctx := build.Default
	ctx.BuildTags = slices.Concat(ctx.BuildTags, goflagsTags(os.Getenv("GOFLAGS")))
	if includes(ctx, a) && includes(ctx, b) {
		return true, true
	}
	custom, _, _ := mentionedTags(a, b)
	if len(custom) > maxCustomTags {
		a, b, custom = withoutTags(a, custom), withoutTags(b, custom), nil
	}
	for set := range 1 << len(custom) {
		ctx.BuildTags = nil
		for i, tag := range custom {
			if set&(1<<i) != 0 {
				ctx.BuildTags = append(ctx.BuildTags, tag)
			}
		}
		if includes(ctx, a) && includes(ctx, b) {
			return false, true
		}
	}
	return false, false
}

// NameLimitsBuild reports whether the name of a Go file is a build constraint,
// as in x_windows.go or x_linux_arm64_test.go.
func NameLimitsBuild(name string) bool {
	return !includes(build.Context{GOOS: "none", GOARCH: "none"}, Source{Name: name, Text: []byte("package p\n")})
}

// goflagsTags returns the tags that a GOFLAGS value sets for every build. As in
// the go command, the last -tags counts, and it separates the tags with commas,
// or with spaces when it holds a space or a single quote.
func goflagsTags(goflags string) []string {
	var tags []string
	for _, flag := range splitQuoted(goflags) {
		list, ok := strings.CutPrefix(strings.TrimLeft(flag, "-"), "tags=")
		switch {
		case !ok:
		case strings.ContainsAny(list, " '"):
			tags = splitQuoted(list)
		default:
			tags = strings.Split(list, ",")
		}
	}
	return tags
}

// splitQuoted splits s at spaces as the go command splits GOFLAGS: a field that
// starts with a single or double quote runs to the next one, without escapes,
// and a quote further inside a field is an ordinary character. It returns nil
// for a quote that never closes, which the go command refuses.
func splitQuoted(s string) []string {
	const space = " \t\r\n"
	var fields []string
	for s = strings.TrimLeft(s, space); s != ""; s = strings.TrimLeft(s, space) {
		var field string
		if s[0] == '"' || s[0] == '\'' {
			end := strings.IndexByte(s[1:], s[0])
			if end < 0 {
				return nil
			}
			field, s = s[1:1+end], s[end+2:]
		} else if end := strings.IndexAny(s, space); end >= 0 {
			field, s = s[:end], s[end:]
		} else {
			field, s = s, ""
		}
		fields = append(fields, field)
	}
	return fields
}

// Constraint returns the condition that a Go file sets for its build besides
// its name, as one //go:build expression, or "" if there is none. A file that
// imports "C" needs cgo.
func Constraint(src []byte) string {
	if !bytes.Contains(src, []byte("//go:build")) && !bytes.Contains(src, []byte("+build")) && !bytes.Contains(src, []byte(`"C"`)) {
		return ""
	}
	file, err := parser.ParseFile(token.NewFileSet(), "", src, parser.ImportsOnly|parser.ParseComments)
	if file == nil || err != nil && file.Package == token.NoPos {
		return ""
	}
	var all constraint.Expr
	for _, expr := range constraints(file) {
		all = both(all, expr)
	}
	for _, spec := range file.Imports {
		if spec.Path.Value == `"C"` {
			all = both(all, &constraint.TagExpr{Tag: "cgo"})
			break
		}
	}
	if all == nil {
		return ""
	}
	return all.String()
}

// withoutTags returns a file that every build with src includes, whatever tags it
// sets, and that names none of the tags.
func withoutTags(src Source, tags []string) Source {
	file, err := parser.ParseFile(token.NewFileSet(), "", src.Text, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		return src
	}
	var all constraint.Expr
	for _, expr := range constraints(file) {
		all = both(all, dropTags(expr, true, tags))
	}
	src.Text = []byte("package p\n")
	if all != nil {
		src.Text = []byte("//go:build " + all.String() + "\n\npackage p\n")
	}
	return src
}

// dropTags returns what remains of the condition that expr has the value want
// when each use of the tags can have the value it needs. It is nil if nothing does.
func dropTags(expr constraint.Expr, want bool, tags []string) constraint.Expr {
	either := func(x, y constraint.Expr) constraint.Expr {
		if x == nil || y == nil {
			return nil
		}
		return &constraint.OrExpr{X: x, Y: y}
	}
	switch expr := expr.(type) {
	case *constraint.NotExpr:
		return dropTags(expr.X, !want, tags)
	case *constraint.AndExpr:
		x, y := dropTags(expr.X, want, tags), dropTags(expr.Y, want, tags)
		if want {
			return both(x, y)
		}
		return either(x, y)
	case *constraint.OrExpr:
		x, y := dropTags(expr.X, want, tags), dropTags(expr.Y, want, tags)
		if want {
			return either(x, y)
		}
		return both(x, y)
	case *constraint.TagExpr:
		if slices.Contains(tags, expr.Tag) {
			return nil
		}
	}
	if want {
		return expr
	}
	return &constraint.NotExpr{X: expr}
}

// both joins two conditions, of which nil is always met.
func both(x, y constraint.Expr) constraint.Expr {
	if x == nil {
		return y
	}
	if y == nil {
		return x
	}
	return &constraint.AndExpr{X: x, Y: y}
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
	for _, line := range constraintLines(file) {
		if expr, err := constraint.Parse(line); err == nil {
			out = append(out, expr)
		}
	}
	return out
}

// constraintLines returns the lines that decide whether a build has the file:
// the //go:build line, and only without one the older // +build lines.
func constraintLines(file *ast.File) []string {
	var plusBuild []string
	for _, group := range file.Comments {
		for _, comment := range group.List {
			switch {
			case comment.Pos() > file.Package:
				return plusBuild
			case constraint.IsGoBuild(comment.Text):
				return []string{comment.Text}
			case constraint.IsPlusBuild(comment.Text):
				plusBuild = append(plusBuild, comment.Text)
			}
		}
	}
	return plusBuild
}
