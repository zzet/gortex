package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each breaking case builds on Linux and Windows.
func TestCheckFindsWhatOnlyMacOSBreaks(t *testing.T) {
	base := map[string]string{
		"go.mod":                "module example.org/fixture\n\ngo 1.24\n",
		"birth/birth_darwin.go": "package birth\n\nfunc birth(pid int) int { return pid }\n",
		"birth/birth_linux.go":  "package birth\n\nfunc birth(pid int) int { return pid }\n",
		"birth/birth_other.go":  "//go:build !linux && !darwin\n\npackage birth\n\nfunc birth(pid int) int { return pid }\n",
		"birth/caller.go":       "package birth\n\nfunc Of(pid int) int { return birth(pid) }\n",
		"birth/birth_test.go":   "package birth_test\n\nimport (\n\t\"testing\"\n\n\t\"example.org/fixture/birth\"\n)\n\nfunc TestOf(t *testing.T) { _ = birth.Of(1) }\n",
		"native/native.go":      "package native\n\n// #include <stdlib.h>\nimport \"C\"\n\ntype Handle struct{ Inner *C.int }\n\nfunc Size() int { return int(C.sizeof_int) }\n",
		"native/user/user.go":   "package user\n\nimport (\n\t\"unsafe\"\n\n\t\"example.org/fixture/native\"\n)\n\nvar Size = native.Size()\n\nfunc Pointer(h native.Handle) unsafe.Pointer { return unsafe.Pointer(h.Inner) }\n",
	}
	for _, tc := range []struct {
		name  string
		edits map[string]string
		want  string // in the only problem reported, or "" when it type-checks
	}{
		{name: "unchanged"},
		{
			name: "every variant but macOS changes its signature",
			edits: map[string]string{
				"birth/birth_linux.go": "package birth\n\nfunc birth(pid, tid int) int { return pid }\n",
				"birth/birth_other.go": "//go:build !linux && !darwin\n\npackage birth\n\nfunc birth(pid, tid int) int { return pid }\n",
				"birth/caller.go":      "package birth\n\nfunc Of(pid int) int { return birth(pid, 0) }\n",
			},
			want: "too many arguments",
		},
		{
			name: "portable code calls a function macOS lacks",
			edits: map[string]string{
				"birth/extra.go":  "//go:build linux || windows\n\npackage birth\n\nfunc extra() int { return 1 }\n",
				"birth/caller.go": "package birth\n\nfunc Of(pid int) int { return birth(pid) + extra() }\n",
			},
			want: "undefined: extra",
		},
		{
			name:  "macOS test file",
			edits: map[string]string{"birth/mac_darwin_test.go": "package birth\n\nvar _ = missing\n"},
			want:  "undefined: missing",
		},
		{
			name: "unix file uses a field macOS names differently",
			edits: map[string]string{
				"birth/stat_unix.go": "//go:build unix\n\npackage birth\n\nimport \"syscall\"\n\nfunc changed(s *syscall.Stat_t) int64 { return s.Ctim.Sec }\n",
			},
			want: "s.Ctim undefined",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for _, files := range []map[string]string{base, tc.edits} {
				for name, text := range files {
					path := filepath.Join(dir, filepath.FromSlash(name))
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			checked, problems, err := check(dir, []string{"./..."})
			if err != nil {
				t.Fatal(err)
			}
			if checked < 4 { // three packages and the external test
				t.Fatalf("checked %d packages", checked)
			}
			if tc.want == "" && len(problems) == 0 {
				return
			}
			if tc.want == "" || len(problems) != 1 || !strings.Contains(problems[0], tc.want) {
				t.Fatalf("got %q, want one problem with %q", problems, tc.want)
			}
		})
	}
}
