package gitstate

import (
	"os"
	"path/filepath"
	"testing"
)

// SampleHolds judges reported paths by content, so it must answer the same on
// a filesystem without trusted change stamps.
func TestSampleHoldsComparesReportedPathsWithTheSample(t *testing.T) {
	for _, tc := range []struct {
		name  string
		move  func(t *testing.T, root string)
		paths []string
		want  bool
	}{
		{"nothing reported", nil, nil, true},
		{"the sampled edit reported late", nil, []string{"pkg/a.txt"}, true},
		{"an untracked file the sample hashed", nil, []string{"pkg/u.txt"}, true},
		{"the same bytes written again", func(t *testing.T, root string) { holdsWrite(t, root, "pkg/a.txt", "a edited\n") }, []string{"pkg/a.txt"}, true},
		{"other bytes", func(t *testing.T, root string) { holdsWrite(t, root, "pkg/a.txt", "a edited again\n") }, []string{"pkg/a.txt"}, false},
		{"the edited file removed", func(t *testing.T, root string) { holdsRemove(t, root, "pkg/a.txt") }, []string{"pkg/a.txt"}, false},
		{"a clean file edited", func(t *testing.T, root string) { holdsWrite(t, root, "pkg/b.txt", "b edited\n") }, []string{"pkg/a.txt", "pkg/b.txt"}, false},
		{"a clean file reported and unchanged", nil, []string{"pkg/b.txt"}, false},
		{"a new file", func(t *testing.T, root string) { holdsWrite(t, root, "pkg/new.txt", "new\n") }, []string{"pkg/new.txt"}, false},
		{"the directory of a saved file", nil, []string{"pkg", "pkg/a.txt"}, true},
		{"the root and the directory of a saved file", nil, []string{".", "pkg", "pkg/a.txt"}, true},
		{"a directory reported alone", nil, []string{"pkg"}, false},
		{"a directory beside a name it begins", func(t *testing.T, root string) {
			if err := os.Mkdir(filepath.Join(root, "pk"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, []string{"pk", "pkg/a.txt"}, false},
		{"a directory moved in", func(t *testing.T, root string) { holdsMoveIn(t, root, "moved") }, []string{"pkg/a.txt", "moved"}, false},
		{"nested directories moved in", func(t *testing.T, root string) { holdsMoveIn(t, root, "moved") }, []string{"moved", "moved/sub"}, false},
		{"a directory in the edited file's place", func(t *testing.T, root string) {
			holdsRemove(t, root, "pkg/a.txt")
			if err := os.Mkdir(filepath.Join(root, "pkg/a.txt"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, []string{"pkg/a.txt"}, false},
		{"a path outside the checkout", nil, []string{"../a.txt"}, false},
		{"another commit checked out", func(t *testing.T, root string) {
			git(t, root, "commit", "-q", "--allow-empty", "-m", "next")
		}, []string{"pkg/a.txt"}, false},
		{"another branch at the same commit", func(t *testing.T, root string) {
			git(t, root, "checkout", "-q", "-b", "elsewhere")
		}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := buildReadSetRepo(t, true)
			s, err := NewDirtySampler(root, "", "")
			if err != nil {
				t.Fatal(err)
			}
			snap, err := s.Sample(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if tc.move != nil {
				tc.move(t, root)
			}
			if got := s.SampleHolds(t.Context(), snap, tc.paths); got != tc.want {
				t.Fatalf("SampleHolds(%v) = %v, want %v", tc.paths, got, tc.want)
			}
		})
	}
}

func TestSampleHoldsRefusesWhatItCannotCheckCheaply(t *testing.T) {
	root := buildReadSetRepo(t, false)
	s, err := NewDirtySampler(root, "", "")
	if err != nil {
		t.Fatal(err)
	}
	holdsWrite(t, root, "pkg/a.txt", string(make([]byte, sampleHoldsByteLimit+1)))
	snap, err := s.Sample(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.SampleHolds(t.Context(), snap, []string{"pkg/a.txt"}) {
		t.Error("a file past the byte limit was read again")
	}
	many := make([]string, sampleHoldsPathLimit+1)
	for i := range many {
		many[i] = "pkg/u.txt"
	}
	if s.SampleHolds(t.Context(), snap, many) {
		t.Error("more paths than the limit were read again")
	}
	other, err := NewDirtySampler(root, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if other.SampleHolds(t.Context(), snap, nil) {
		t.Error("a sampler vouched for a sample it did not take")
	}
}

// holdsMoveIn moves a directory holding sub/new.txt into root from outside it.
func holdsMoveIn(t *testing.T, root, name string) {
	t.Helper()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(filepath.Join(outside, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	holdsWrite(t, outside, "sub/new.txt", "new\n")
	if err := os.Rename(outside, filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}
}

func holdsWrite(t *testing.T, root, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func holdsRemove(t *testing.T, root, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}
}
