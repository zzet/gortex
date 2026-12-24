package gitstate

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfirmsPinnedHeadPackedRefs(t *testing.T) {
	const branch = "refs/heads/topic"
	commit := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	match := commit + " " + branch + "\n"
	var tags strings.Builder
	for i := 0; tags.Len() <= maxWorktreeMarkerBytes; i++ {
		fmt.Fprintf(&tags, "%s refs/tags/tag-%06d\n", other, i)
	}
	large := match + tags.String()
	replace := other + " refs/replace/" + commit + "\n"
	for _, tc := range []struct {
		name, packed, loose string
		detached, want      bool
	}{
		{name: "packed only", packed: large, want: true},
		{name: "target beyond marker limit", packed: tags.String() + match, want: true},
		{name: "loose overrides old packed", packed: other + " " + branch + "\n" + tags.String(), loose: commit, want: true},
		{name: "loose advanced", packed: large, loose: other},
		{name: "same duplicate after target", packed: large + match},
		{name: "conflicting duplicate with loose ref", packed: large + other + " " + branch + "\n", loose: commit},
		{name: "malformed tail with loose ref", packed: large + "invalid\n", loose: commit},
		{name: "replacement beyond marker limit", packed: large + replace},
		{name: "replacement with loose ref", packed: large + replace, loose: commit},
		{name: "detached", packed: large, detached: true, want: true},
		{name: "detached replacement", packed: large + replace, detached: true},
		{name: "detached malformed tail", packed: large + "invalid\n", detached: true},
		{name: "oversized loose ref", packed: large, loose: commit + strings.Repeat(" ", maxWorktreeMarkerBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dirs := FamilyMarker{GitDir: filepath.Join(root, ".git"), CommonDir: filepath.Join(root, ".git")}
			ref, head := branch, "ref: "+branch
			if tc.detached {
				ref, head = "", commit
			}
			writeIn(t, dirs.GitDir, "HEAD", head+"\n")
			writeIn(t, dirs.CommonDir, "packed-refs", tc.packed)
			if tc.loose != "" {
				writeIn(t, dirs.CommonDir, branch, tc.loose+"\n")
			}
			if got := dirs.ConfirmsPinnedHead(ref, commit); got != tc.want {
				t.Fatalf("ConfirmsPinnedHead = %v, want %v", got, tc.want)
			}
			if tc.want {
				s := &DirtySampler{root: root, last: DirtySnapshot{HeadRef: ref, HeadCommit: commit, Fingerprint: "published"}}
				// A loose ref or detached HEAD doesn't need the oversized file.
				wantBehind := !tc.detached && tc.loose == ""
				if got := s.ObservedRouteBehind("published"); got != wantBehind {
					t.Fatalf("ObservedRouteBehind = %v, want %v", got, wantBehind)
				}
			}
		})
	}
}

func TestPackedRefsAllowRenameDuringRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "packed-refs")
	writeIn(t, dir, "packed-refs", "# old\n")
	file, err := openIdentityFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatalf("open packed-refs reader blocked rename: %v", err)
	}
}

func TestPhysicalBatchHeadEvidenceRejectsNestedSymref(t *testing.T) {
	dir := t.TempDir()
	marker := FamilyMarker{GitDir: dir, CommonDir: dir}
	writeIn(t, dir, "HEAD", "ref: refs/heads/alias\n")
	writeIn(t, dir, "refs/heads/alias", "ref: refs/heads/topic\n")
	writeIn(t, dir, "refs/heads/topic", strings.Repeat("a", 40)+"\n")
	evidence := marker.CaptureHeadEvidence()
	writeIn(t, dir, "refs/heads/topic", strings.Repeat("b", 40)+"\n")
	if evidence.Unchanged() {
		t.Fatal("an intermediate symbolic ref masked a HEAD change")
	}
}

func TestConfirmsPinnedHeadRejectsReplacementOverrides(t *testing.T) {
	dir := t.TempDir()
	marker := FamilyMarker{GitDir: dir, CommonDir: dir}
	commit := strings.Repeat("a", 40)
	writeIn(t, dir, "HEAD", commit+"\n")
	if !marker.ConfirmsPinnedHead("", commit) {
		t.Fatal("plain detached HEAD did not confirm")
	}
	for _, key := range []string{"GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE", "GIT_CONFIG_PARAMETERS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "1")
			if marker.ConfirmsPinnedHead("", commit) {
				t.Fatalf("confirmed cached tree with %s set", key)
			}
		})
	}
	for _, config := range []string{"config", "config.worktree"} {
		t.Run(config, func(t *testing.T) {
			path := writeIn(t, dir, config, "[include]\n\tpath = elsewhere\n")
			if marker.ConfirmsPinnedHead("", commit) {
				t.Fatalf("confirmed cached tree with include in %s", config)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConfirmsPinnedHeadRejectsAmbiguousMarkers(t *testing.T) {
	const branch = "refs/heads/topic"
	commit := strings.Repeat("a", 64)
	dir := t.TempDir()
	dirs := FamilyMarker{GitDir: dir, CommonDir: dir}
	writeIn(t, dir, "HEAD", "ref: "+branch+"\n")
	packed := writeIn(t, dir, "packed-refs", commit+" "+branch+"\r\n")
	if !dirs.ConfirmsPinnedHead(branch, commit) {
		t.Fatal("could not confirm packed SHA-256 reference")
	}
	for _, name := range []string{"reftable", "refs/replace"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if dirs.ConfirmsPinnedHead(branch, commit) {
			t.Fatalf("confirmed with %s present", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	writeIn(t, dir, branch, commit+"\n")
	if err := os.Remove(packed); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(packed, 0o755); err != nil {
		t.Fatal(err)
	}
	if dirs.ConfirmsPinnedHead(branch, commit) {
		t.Fatal("confirmed through a non-regular packed-refs")
	}
}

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
		{name: "peel repeated", file: match + "^" + nextOID + "\n^" + nextOID + "\n"},
		{name: "different hash size", file: match + strings.Repeat("a", 64) + " refs/tags/tag\n"},
		{name: "zero OID", file: match + strings.Repeat("0", 40) + " refs/tags/tag\n"},
		{name: "invalid ref", file: match + nextOID + " refs/tags/invalid..name\n"},
		{name: "incomplete last line", file: match + nextOID + " refs/tags/tag"},
		{name: "overlong record", file: match + nextOID + " refs/tags/" + strings.Repeat("t", maxWorktreeMarkerBytes) + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := bufio.NewReaderSize(strings.NewReader(tc.file), maxWorktreeMarkerBytes)
			got, ok := routePackedRefOID(reader, branch, len(oldOID), false)
			if ok != (tc.want != "") || ok && got != tc.want {
				t.Fatalf("routePackedRefOID = (%q, %t), want %q", got, ok, tc.want)
			}
		})
	}
}
