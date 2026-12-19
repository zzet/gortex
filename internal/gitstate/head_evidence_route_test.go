package gitstate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestObservedRouteBehindWithoutChangeStamps(t *testing.T) {
	sampled := strings.Repeat("a", 40)
	next := strings.Repeat("b", 40)
	const branch = "refs/heads/topic"
	for _, tc := range []struct {
		name      string
		sampleRef string
		head      string
		loose     string
		packed    string
		behind    bool
	}{
		{name: "same detached commit", head: sampled},
		{name: "different detached commit", head: next, behind: true},
		{name: "same loose branch", sampleRef: branch, head: "ref: " + branch, loose: sampled},
		{name: "branch advanced", sampleRef: branch, head: "ref: " + branch, loose: next, behind: true},
		{name: "branch switched", sampleRef: branch, head: "ref: refs/heads/other", loose: sampled, behind: true},
		{name: "branch detached", sampleRef: branch, head: sampled, loose: sampled, behind: true},
		{name: "same packed branch", sampleRef: branch, head: "ref: " + branch, packed: sampled},
		{name: "packed branch advanced", sampleRef: branch, head: "ref: " + branch, packed: next, behind: true},
		{name: "loose override wins", sampleRef: branch, head: "ref: " + branch, packed: sampled, loose: next, behind: true},
		{name: "loose ref missing", sampleRef: branch, head: "ref: " + branch, behind: true},
		{name: "invalid marker", head: "unavailable", behind: true},
		{name: "missing marker", behind: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			gitDir := filepath.Join(root, ".git")
			if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.head != "" {
				if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(tc.head+"\r\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.loose != "" {
				if err := os.WriteFile(filepath.Join(gitDir, filepath.FromSlash(branch)), []byte(tc.loose+"\r\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.packed != "" {
				if err := os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte(tc.packed+" "+branch+"\r\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			s := &DirtySampler{root: root, last: DirtySnapshot{
				HeadRef: tc.sampleRef, HeadCommit: sampled, Fingerprint: "published",
			}}
			if got := s.ObservedRouteBehind("published"); got != tc.behind {
				t.Fatalf("ObservedRouteBehind = %v, want %v", got, tc.behind)
			}
		})
	}
}

func TestRoutePackedRefOIDRejectsAmbiguousAndMalformedRecords(t *testing.T) {
	const branch = "refs/heads/topic"
	oldOID := strings.Repeat("a", 40)
	nextOID := strings.Repeat("b", 40)
	match := oldOID + " " + branch + "\n"
	for _, tc := range []struct {
		name, file, want string
	}{
		{name: "valid peeled metadata", file: "# pack-refs with: peeled\n" + nextOID + " refs/tags/example\n^" + oldOID + "\n" + match, want: oldOID},
		{name: "duplicate target", file: match + nextOID + " " + branch + "\n"},
		{name: "duplicate same target", file: match + match},
		{name: "invalid following record", file: match + "invalid\n"},
		{name: "invalid OID in other record", file: match + "invalid refs/heads/another\n"},
		{name: "invalid peeled metadata", file: match + "^invalid\n"},
		{name: "orphan peeled metadata", file: "^" + nextOID + "\n" + match},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := routePackedRefOID(tc.file, branch); got != tc.want {
				t.Fatalf("routePackedRefOID = %q, want %q", got, tc.want)
			}
		})
	}
}
