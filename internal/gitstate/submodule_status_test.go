package gitstate

import (
	"path/filepath"
	"strings"
	"testing"
)

// submoduleCheckout returns an outer repository with an initialized
// submodule at "mod" (holding seed.txt), committed.
func submoduleCheckout(t *testing.T) (outer, mod string) {
	t.Helper()
	root := tempRoot(t)
	inner := initRepo(t, filepath.Join(root, "inner"))
	outer = initRepo(t, filepath.Join(root, "outer"))
	if out, err := tryGit(t, outer, "-c", "protocol.file.allow=always", "submodule", "add", "-q", "--", inner, "mod"); err != nil {
		t.Skipf("git refused to add a local submodule: %v\n%s", err, out)
	}
	git(t, outer, "commit", "-q", "-m", "add submodule")
	return outer, filepath.Join(outer, "mod")
}

func contentFor(snap DirtySnapshot, path string) (DirtyContent, bool) {
	for _, c := range snap.Contents {
		if c.Path == path {
			return c, true
		}
	}
	return DirtyContent{}, false
}

// An edit inside an initialized submodule is a file of the sample, and the
// fingerprint follows its bytes. Before expansion only the opaque gitlink was
// reported, so two different edits to the same submodule file produced the
// same fingerprint and the working-tree layer never rebuilt.
func TestSampleDirtyExpandsSubmoduleEdits(t *testing.T) {
	outer, mod := submoduleCheckout(t)
	clean := sampleDirtyOK(t, outer)
	if len(clean.Entries) != 0 {
		t.Fatalf("clean checkout reports %s", quotedPaths(clean))
	}

	writeIn(t, mod, "seed.txt", "first edit\n")
	writeIn(t, mod, "fresh.txt", "untracked in the submodule\n")
	first := sampleDirtyOK(t, outer)
	if e := dirtyEntryFor(t, first, "mod"); !e.Submodule {
		t.Errorf("the gitlink entry lost its opaque submodule flag: %+v", e)
	}
	if e := dirtyEntryFor(t, first, "mod/seed.txt"); e.Kind != DirtyModified || e.Submodule || !e.Unstaged {
		t.Errorf("edited submodule file = %+v, want an unstaged modification of a plain file", e)
	}
	if e := dirtyEntryFor(t, first, "mod/fresh.txt"); e.Kind != DirtyUntracked {
		t.Errorf("untracked submodule file = %+v", e)
	}
	if c, ok := contentFor(first, "mod/seed.txt"); !ok || c.State != DirtyContentPresent || c.HeadEqual {
		t.Errorf("submodule file content = %+v (found %v), want hashed and different from HEAD", c, ok)
	}

	writeIn(t, mod, "seed.txt", "second edit\n")
	second := sampleDirtyOK(t, outer)
	if first.Fingerprint == second.Fingerprint {
		t.Fatal("two different edits inside the submodule share one fingerprint")
	}

	// Restoring the pinned content makes the file HEAD-equal again.
	writeIn(t, mod, "seed.txt", "seed\n")
	restored := sampleDirtyOK(t, outer)
	if hasDirtyEntry(restored, "mod/seed.txt") {
		t.Errorf("a submodule file restored to its pinned content is still reported: %s", quotedPaths(restored))
	}
}

// A configured submodule ignore policy does not hide edits the mounted view
// indexes. git status inherits submodule.<name>.ignore unless told otherwise,
// and expansion only visits the gitlinks status reports, so the sample and its
// fence pass an explicit policy.
func TestSampleDirtyExpandsSubmoduleDespiteIgnorePolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(t *testing.T, outer string)
	}{
		{"config ignore=all", func(t *testing.T, outer string) {
			git(t, outer, "config", "submodule.mod.ignore", "all")
		}},
		{"gitmodules ignore=dirty", func(t *testing.T, outer string) {
			git(t, outer, "config", "-f", ".gitmodules", "submodule.mod.ignore", "dirty")
			commitAll(t, outer, "ignore a dirty submodule")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outer, mod := submoduleCheckout(t)
			tc.configure(t, outer)
			writeIn(t, mod, "seed.txt", "edited under an ignore policy\n")
			for _, line := range strings.Split(git(t, outer, "status", "--porcelain=v2"), "\n") {
				if strings.HasSuffix(line, " mod") {
					t.Fatalf("precondition: the policy does not hide the submodule from a default status: %q", line)
				}
			}
			snap := sampleDirtyOK(t, outer)
			if e := dirtyEntryFor(t, snap, "mod/seed.txt"); e.Kind != DirtyModified || e.Submodule {
				t.Errorf("edited submodule file under an ignore policy = %+v, want a plain modification", e)
			}
			if c, ok := contentFor(snap, "mod/seed.txt"); !ok || c.HeadEqual {
				t.Errorf("submodule file content = %+v (found %v), want hashed and different from HEAD", c, ok)
			}
		})
	}
}

// A submodule checked out at another commit than HEAD pins is described
// relative to the pinned commit — the content the committed layers hold.
func TestSampleDirtyRebasesSubmoduleOntoPinnedCommit(t *testing.T) {
	outer, mod := submoduleCheckout(t)
	writeIn(t, mod, "added.txt", "only after the pinned commit\n")
	writeIn(t, mod, "seed.txt", "changed after the pinned commit\n")
	commitAll(t, mod, "advance the submodule")
	git(t, mod, "rm", "-q", "--", "added.txt")
	git(t, mod, "commit", "-q", "-m", "drop it again")
	writeIn(t, mod, "later.txt", "committed later\n")
	commitAll(t, mod, "and add another")

	snap := sampleDirtyOK(t, outer)
	if e := dirtyEntryFor(t, snap, "mod"); !e.Submodule {
		t.Errorf("gitlink entry = %+v", e)
	}
	if e := dirtyEntryFor(t, snap, "mod/seed.txt"); e.Kind != DirtyModified {
		t.Errorf("seed.txt changed since the pinned commit = %+v, want modified", e)
	}
	if e := dirtyEntryFor(t, snap, "mod/later.txt"); e.Kind != DirtyAdded {
		t.Errorf("later.txt absent from the pinned commit = %+v, want added", e)
	}
	if hasDirtyEntry(snap, "mod/added.txt") {
		t.Errorf("a file absent from both the pinned and the checked-out commit is reported: %s", quotedPaths(snap))
	}

	// The submodule's working tree then edits seed.txt back to the pinned
	// bytes: equal to what the committed layers hold, so it is HEAD-equal.
	writeIn(t, mod, "seed.txt", "seed\n")
	back := sampleDirtyOK(t, outer)
	if c, ok := contentFor(back, "mod/seed.txt"); ok && !c.HeadEqual {
		t.Errorf("seed.txt equal to the pinned blob is not HEAD-equal: %+v", c)
	}
}

// Nested submodules are expanded with their full path.
func TestSampleDirtyExpandsNestedSubmodule(t *testing.T) {
	root := tempRoot(t)
	leaf := initRepo(t, filepath.Join(root, "leaf"))
	inner := initRepo(t, filepath.Join(root, "inner"))
	if out, err := tryGit(t, inner, "-c", "protocol.file.allow=always", "submodule", "add", "-q", "--", leaf, "deps/leaf"); err != nil {
		t.Skipf("git refused to add a local submodule: %v\n%s", err, out)
	}
	git(t, inner, "commit", "-q", "-m", "nest leaf")
	outer := initRepo(t, filepath.Join(root, "outer"))
	git(t, outer, "-c", "protocol.file.allow=always", "submodule", "add", "-q", "--", inner, "mod")
	git(t, outer, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init", "--recursive")
	git(t, outer, "commit", "-q", "-m", "add submodule")

	writeIn(t, filepath.Join(outer, "mod", "deps", "leaf"), "seed.txt", "edited two levels down\n")
	snap := sampleDirtyOK(t, outer)
	if e := dirtyEntryFor(t, snap, "mod/deps/leaf/seed.txt"); e.Kind != DirtyModified || e.Submodule {
		t.Errorf("nested submodule file = %+v, want a plain modification", e)
	}
	if e := dirtyEntryFor(t, snap, "mod/deps/leaf"); !e.Submodule {
		t.Errorf("nested gitlink entry = %+v, want opaque submodule", e)
	}
}

// An uninitialized submodule has nothing to expand and stays opaque.
func TestSampleDirtyLeavesUninitializedSubmoduleOpaque(t *testing.T) {
	outer, _ := submoduleCheckout(t)
	clone := filepath.Join(filepath.Dir(outer), "clone")
	git(t, "", "clone", "-q", "--", outer, clone)
	// Point the gitlink at another commit in the index without a checkout.
	git(t, clone, "update-index", "--cacheinfo", "160000,"+git(t, outer, "rev-parse", "HEAD")+",mod")
	snap := sampleDirtyOK(t, clone)
	for _, e := range snap.Entries {
		if len(e.Path) > len("mod/") && e.Path[:len("mod/")] == "mod/" {
			t.Errorf("uninitialized submodule was expanded: %+v", e)
		}
	}
	if statusHasExpandedSubmodules([]byte("1 .M N... 100644 100644 100644 a a x\x00")) {
		t.Error("plain status reported as expanded")
	}
}
