package goarity

import (
	"go/build"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBuildTogether(t *testing.T) {
	const (
		none = ""
		cgo  = "package p\n\nimport \"C\"\n"
	)
	cases := []struct {
		name         string
		aName, aTags string
		bName, bTags string
		want         bool
	}{
		{"no constraints", "a.go", none, "b.go", none, true},
		{"one is constrained", "a_windows.go", none, "b.go", none, true},
		{"two systems by name", "a_linux.go", none, "b_windows.go", none, false},
		{"two architectures by name", "a_amd64.go", none, "b_arm64.go", none, false},
		{"system and architecture", "a_linux.go", none, "b_arm64.go", none, true},
		{"no such port", "a_windows.go", none, "b_s390x.go", none, false},
		{"unix is not a file name suffix", "a_unix.go", none, "b_windows.go", none, true},
		{"unix tag and windows name", "a_unix.go", "//go:build unix", "b_windows.go", none, false},
		{"unix tag and darwin name", "a.go", "//go:build unix", "b_darwin.go", none, true},
		{"opposite tags", "a.go", "//go:build unix", "b.go", "//go:build !unix", false},
		{"android builds linux files", "a_linux.go", none, "b_android.go", none, true},
		{"name and tag of one file conflict", "a_linux.go", "//go:build windows", "b.go", none, false},
		{"test files", "a_linux_test.go", none, "b_windows_test.go", none, false},
		{"custom tag", "a.go", "//go:build llama", "b.go", none, true},
		{"custom tag negated", "a.go", "//go:build llama", "b.go", "//go:build !llama", false},
		{"two custom tags", "a.go", "//go:build llama", "b.go", "//go:build onnx && !cuda", true},
		{"more custom tags than are tried", "a.go", "//go:build a && b", "b.go", "//go:build c && d", true},
		{"many tags and two systems by name", "a_linux.go", "//go:build a && b", "b_windows.go", "//go:build c && d", false},
		{"many tags and two systems by tag", "a.go", "//go:build linux && (a || b)", "b.go", "//go:build !linux && !(c && d)", false},
		{"many tags and one system", "a_linux.go", "//go:build a && b", "b.go", "//go:build linux && c && d", true},
		{"many tags that may replace the system", "a_linux.go", "//go:build a && b", "b.go", "//go:build windows || c || d", true},
		{"many tags and a negated group", "a_linux.go", "//go:build a && b", "b.go", "//go:build !(linux || c || d)", false},
		{"many tags and two releases", "a.go", "//go:build go1.25 && a && b", "b.go", "//go:build !go1.21 && c && d", false},
		{"many tags and cgo", "a.go", "//go:build a && b && c && d\n\n" + cgo, "b.go", "//go:build !cgo", false},
		{"many tags in the old syntax", "a.go", "// +build linux\n// +build a b", "b_windows.go", "// +build c d", false},
		{"old syntax", "a.go", "// +build linux", "b.go", "// +build windows", false},
		{"release", "a.go", "//go:build go1.22", "b.go", "//go:build !go1.22", false},
		{"releases that cannot both hold", "a.go", "//go:build go1.25", "b.go", "//go:build !go1.21", false},
		{"releases that can", "a.go", "//go:build go1.21", "b.go", "//go:build !go1.25", true},
		{"cgo by import", "a.go", cgo, "b.go", "//go:build !cgo", false},
		{"cgo by tag", "a.go", "//go:build cgo", "b.go", cgo, true},
	}
	source := func(name, text string) Source {
		if !strings.HasSuffix(text, cgo) {
			text += "\n\npackage p\n"
		}
		return Source{Name: "/repo/p/" + name, Text: []byte(text)}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := source(tc.aName, tc.aTags), source(tc.bName, tc.bTags)
			assert.Equal(t, tc.want, BuildTogether(a, b))
			assert.Equal(t, tc.want, BuildTogether(b, a), "order must not matter")
		})
	}
}

func TestConstraint(t *testing.T) {
	for name, tc := range map[string]struct{ text, want string }{
		"none":              {"package p\n", ""},
		"go build":          {"// A comment.\n\n//go:build linux && !cgo\n\npackage p\n", "linux && !cgo"},
		"older lines":       {"// +build linux darwin\n// +build special\n\npackage p\n", "(linux || darwin) && special"},
		"both forms":        {"//go:build linux\n// +build linux\n\npackage p\n", "linux"},
		"cgo":               {"package p\n\nimport \"C\"\n", "cgo"},
		"go build and cgo":  {"//go:build linux || darwin\n\npackage p\n\nimport \"C\"\n", "(linux || darwin) && cgo"},
		"below the package": {"package p\n\n//go:build linux\n", ""},
		"in a string":       {"package p\n\nconst s = `\n//go:build linux\n`\n", ""},
		"broken file":       {"//go:build linux\n\npackage p\n\nfunc {\n", "linux"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, Constraint([]byte(tc.text)))
		})
	}
}

func TestBuiltHere(t *testing.T) {
	file := func(name, constraint string) Source {
		text := "package p\n"
		if constraint != "" {
			text = "//go:build " + constraint + "\n\n" + text
		}
		return Source{Name: name, Text: []byte(text)}
	}
	here, elsewhere := build.Default.GOOS, "windows"
	if here == elsewhere {
		elsewhere = "linux"
	}
	for name, tc := range map[string]struct {
		a, b          Source
		goflags       string
		plain, tagged bool
	}{
		"no constraint":        {a: file("a.go", ""), b: file("b.go", ""), plain: true, tagged: true},
		"this system":          {a: file("a.go", ""), b: file("b_"+here+".go", ""), plain: true, tagged: true},
		"another system":       {a: file("a.go", ""), b: file("b_"+elsewhere+".go", "")},
		"a tag":                {a: file("a.go", ""), b: file("b.go", "special"), tagged: true},
		"without a tag":        {a: file("a.go", ""), b: file("b.go", "!special"), plain: true, tagged: true},
		"tag of both":          {a: file("a.go", "special"), b: file("b.go", "special && "+here), tagged: true},
		"tags that exclude":    {a: file("a.go", "special"), b: file("b.go", "!special")},
		"many tags":            {a: file("a.go", "one && two"), b: file("b_"+here+".go", "three && four"), tagged: true},
		"many tags elsewhere":  {a: file("a.go", "one && two"), b: file("b_"+elsewhere+".go", "three && four")},
		"tag set by GOFLAGS":   {a: file("a.go", ""), b: file("b.go", "special"), goflags: "-mod=mod -tags=other,special", plain: true, tagged: true},
		"tag unset by GOFLAGS": {a: file("a.go", ""), b: file("b.go", "!special"), goflags: "--tags=special", tagged: true},
		"tag in quotes":        {a: file("a.go", ""), b: file("b.go", "special"), goflags: "'-tags=other,special'", plain: true, tagged: true},
		"tag unset in quotes":  {a: file("a.go", ""), b: file("b.go", "!special"), goflags: "'-tags=other,special'", tagged: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GOFLAGS", tc.goflags)
			plain, tagged := BuiltHere(tc.a, tc.b)
			assert.Equal(t, tc.plain, plain, "plain")
			assert.Equal(t, tc.tagged, tagged, "tagged")
		})
	}
}

// The expected tags are those of go list with the same GOFLAGS.
func TestGoflagsTags(t *testing.T) {
	for goflags, want := range map[string][]string{
		"":                                    nil,
		"-mod=mod":                            nil,
		"-tags=alpha,beta":                    {"alpha", "beta"},
		"'-tags=alpha,beta'":                  {"alpha", "beta"},
		`"-tags=alpha,beta"`:                  {"alpha", "beta"},
		"'-tags=alpha beta'":                  {"alpha", "beta"},
		`"-tags='alpha' 'beta'"`:              {"alpha", "beta"},
		"-tags='alpha'":                       {"alpha"},
		"-v\t'-ldflags=-X a.b=c' --tags=beta": {"beta"},
		"'-ldflags=-X a.b=-tags=x -tags=y'":   nil,
		"-tags=alpha '-tags=beta'":            {"beta"},
		"-tags=alpha '-tags=beta":             nil,
	} {
		assert.Equal(t, want, goflagsTags(goflags), goflags)
	}
}

func TestNameLimitsBuild(t *testing.T) {
	for name, want := range map[string]bool{
		"x.go": false, "linux.go": false, "x_test.go": false, "x_other.go": false, "x_unix.go": false,
		"x_linux.go": true, "x_linux_test.go": true, "x_arm64.go": true, "x_windows_amd64.go": true,
	} {
		assert.Equal(t, want, NameLimitsBuild(name), name)
	}
}
