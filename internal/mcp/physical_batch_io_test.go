//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/zzet/gortex/internal/gitstate"
)

func stagePhysicalBatchFile(path, parentID string, data []byte, mode os.FileMode) (physicalBatchStage, error) {
	stage, file, err := reservePhysicalBatchStage(path, parentID, newPhysicalStageName(), mode)
	if err != nil {
		return physicalBatchStage{}, err
	}
	err = fillPhysicalBatchStage(path, parentID, stage, file, data, mode)
	return stage, errors.Join(err, file.Close())
}

type physicalBatchIOCase struct {
	path, before, after string
	expected            physicalBatchID
	mode                os.FileMode
	stage               physicalBatchStage
}

func (c physicalBatchIOCase) temp() string {
	return filepath.Join(filepath.Dir(c.path), c.stage.Name)
}

func (c physicalBatchIOCase) install(guard func() error) error {
	return installPhysicalBatchFile(c.path, c.stage, c.expected, digestBatchBytes([]byte(c.before)), digestBatchBytes([]byte(c.after)), c.mode, guard)
}

func (c physicalBatchIOCase) cleanup() error {
	return cleanupPhysicalBatchStage(c.path, c.expected.Parent, c.stage, digestBatchBytes([]byte(c.after)), c.mode)
}

func (c physicalBatchIOCase) stageNext(t *testing.T) physicalBatchStage {
	t.Helper()
	stage, err := stagePhysicalBatchFile(c.path, c.expected.Parent, []byte(c.after), c.mode)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkPhysicalBatchStage(c.path, c.expected.Parent, stage, digestBatchBytes([]byte(c.after)), c.mode); err != nil {
		t.Fatal(err)
	}
	return stage
}

func newPhysicalBatchIOTarget(t *testing.T) physicalBatchIOCase {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "subdir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	c := physicalBatchIOCase{path: filepath.Join(dir, "target"), before: "original", after: "modified"}
	if err := os.WriteFile(c.path, []byte(c.before), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c.path, 0o644); err != nil {
		t.Fatal(err)
	}
	data, info, id, err := readPhysicalBatchFile(c.path)
	if err != nil {
		// Check support independently so a broken capture cannot skip a test.
		f, fileErr := os.Open(c.path)
		if fileErr != nil {
			t.Fatal(fileErr)
		}
		defer f.Close()
		parent, parentErr := os.Open(dir)
		if parentErr != nil {
			t.Fatal(parentErr)
		}
		defer parent.Close()
		if gitstate.OpenFileIdentity(f) == "" || gitstate.OpenDirectoryIdentity(parent) == "" {
			t.Skipf("no stable identity on test volume: %v", err)
		}
		t.Fatal(err)
	}
	if string(data) != c.before || id.File == "" || id.Parent == "" {
		t.Fatalf("initial capture = %q, %+v", data, id)
	}
	c.expected, c.mode = id, info.Mode().Perm()
	return c
}

func newPhysicalBatchIOCase(t *testing.T, restore bool) physicalBatchIOCase {
	t.Helper()
	c := newPhysicalBatchIOTarget(t)
	c.stage = c.stageNext(t)
	if restore {
		// Restore tests start with a genuine installed forward object.
		if err := c.install(func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		c.expected.File = c.stage.Identity
		c.before, c.after = c.after, c.before
		c.stage = c.stageNext(t)
	}
	return c
}

func (c physicalBatchIOCase) assertEntry(t *testing.T, identity, data string) {
	t.Helper()
	id, hash, mode, err := inspectPhysicalBatchFile(c.path)
	if err != nil || id.File != identity || id.Parent != c.expected.Parent || hash != digestBatchBytes([]byte(data)) || mode != c.mode {
		t.Fatalf("entry: id=%+v, hash=%q, mode=%o, err=%v; want %s containing %q, mode=%o", id, hash, mode, err, identity, data, c.mode)
	}
}

func (c *physicalBatchIOCase) withReservation(t *testing.T, run func(*os.File)) {
	t.Helper()
	stage, file, err := reservePhysicalBatchStage(c.path, c.expected.Parent, newPhysicalStageName(), c.mode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	}()
	c.stage = stage
	run(file)
}

func (c physicalBatchIOCase) cleanupReservation() error {
	return cleanupPhysicalBatchReservation(c.path, c.expected.Parent, c.stage, digestBatchBytes([]byte(c.after)), c.mode)
}

func TestPhysicalBatchReservationCleanup(t *testing.T) {
	for _, state := range []string{"empty", "filled"} {
		t.Run(state, func(t *testing.T) {
			c := newPhysicalBatchIOTarget(t)
			c.mode = 0o444
			c.withReservation(t, func(file *os.File) {
				if err := checkPhysicalBatchStage(c.path, c.expected.Parent, c.stage, digestBatchBytes(nil), c.mode); err != nil {
					t.Fatalf("empty reservation: %v", err)
				}
				if state == "filled" {
					if err := fillPhysicalBatchStage(c.path, c.expected.Parent, c.stage, file, []byte(c.after), c.mode); err != nil {
						t.Fatal(err)
					}
				}
			})
			if state == "empty" && c.cleanup() == nil {
				t.Fatal("strict cleanup accepted an unfilled reservation")
			}
			if err := c.cleanupReservation(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(c.temp()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("reservation not removed: %v", err)
			}
		})
	}
}

func TestPhysicalBatchReservationPreservesExistingEntry(t *testing.T) {
	c := newPhysicalBatchIOCase(t, false)
	if _, file, err := reservePhysicalBatchStage(c.path, c.expected.Parent, c.stage.Name, c.mode); err == nil {
		file.Close()
		t.Fatal("reserved an occupied name")
	}
	if err := checkPhysicalBatchStage(c.path, c.expected.Parent, c.stage, digestBatchBytes([]byte(c.after)), c.mode); err != nil {
		t.Fatalf("failed reservation disturbed the existing entry: %v", err)
	}
}

func TestPhysicalBatchReservationRefusesDrift(t *testing.T) {
	faults := []string{"identity", "replacement", "bytes", "symlink", "hardlink"}
	if runtime.GOOS != "windows" {
		faults = append(faults, "mode")
	}
	for _, fault := range faults {
		t.Run(fault, func(t *testing.T) {
			c := newPhysicalBatchIOTarget(t)
			var external os.FileInfo
			c.withReservation(t, func(file *os.File) {
				switch fault {
				case "identity":
					c.stage.Identity = c.expected.File
				case "hardlink":
					if err := os.Link(c.temp(), c.temp()+".alias"); err != nil {
						t.Fatal(err)
					}
				default:
					disturbPhysicalBatchEntry(t, c.temp(), fault, "", c.mode)
				}
				var err error
				external, err = os.Lstat(c.temp())
				if err != nil {
					t.Fatal(err)
				}
				if err := fillPhysicalBatchStage(c.path, c.expected.Parent, c.stage, file, []byte(c.after), c.mode); err == nil {
					t.Fatal("filled a changed reservation")
				}
				if held, err := file.Stat(); err != nil || (fault != "bytes" && held.Size() != 0) {
					t.Fatalf("retained file changed: %v, %v", held, err)
				}
			})
			if err := c.cleanupReservation(); err == nil {
				t.Fatal("removed an unproven reservation")
			}
			want := ""
			if fault == "bytes" {
				want = "external"
			}
			assertPhysicalBatchEntryUnchanged(t, c.temp(), external, want)
			c.assertEntry(t, c.expected.File, c.before)
		})
	}
}

func TestPhysicalBatchCleanupRefusesInstalledAlias(t *testing.T) {
	c := newPhysicalBatchIOCase(t, false)
	if err := c.install(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(c.path, c.temp()); err != nil {
		t.Fatal(err)
	}
	if err := c.cleanup(); err == nil {
		t.Fatal("unlinked a new alias of the installed target")
	}
	c.assertEntry(t, c.stage.Identity, c.after)
	c.path = c.temp()
	c.assertEntry(t, c.stage.Identity, c.after)
}

func assertPhysicalBatchEntryUnchanged(t *testing.T, path string, external os.FileInfo, content string) {
	t.Helper()
	named, err := os.Lstat(path)
	if err != nil || named.Mode() != external.Mode() || !os.SameFile(named, external) {
		t.Fatalf("external entry changed: %v, %v", named, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != content {
		t.Fatalf("external bytes = %q, %v", data, err)
	}
}

func TestPhysicalBatchInstallAndCleanup(t *testing.T) {
	for _, direction := range []string{"forward", "restore"} {
		t.Run(direction, func(t *testing.T) {
			c := newPhysicalBatchIOCase(t, direction == "restore")
			refused := errors.New("lease withdrawn")
			if err := c.install(func() error { return refused }); !errors.Is(err, refused) {
				t.Fatalf("guard refusal = %v", err)
			}
			c.assertEntry(t, c.expected.File, c.before)
			if err := c.install(func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(c.temp()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stage not consumed: %v", err)
			}
			if err := c.cleanup(); err != nil {
				t.Fatal(err)
			}
			c.assertEntry(t, c.stage.Identity, c.after)
		})
	}
}

func physicalBatchSymlink(t *testing.T, to, path string) {
	t.Helper()
	if err := os.Symlink(to, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
}

// Change exactly one piece of evidence. A same-byte replacement keeps the old
// object alive; the symlink points at the very object required by the proof.
func disturbPhysicalBatchEntry(t *testing.T, path, fault, content string, mode os.FileMode) {
	t.Helper()
	switch fault {
	case "replacement", "symlink":
		if err := os.Rename(path, path+".saved"); err != nil {
			t.Fatal(err)
		}
		if fault == "symlink" {
			physicalBatchSymlink(t, filepath.Base(path)+".saved", path)
			return
		}
	case "bytes":
		content = "external"
	case "mode":
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestPhysicalBatchInstallRefusesDrift(t *testing.T) {
	for _, direction := range []string{"forward", "restore"} {
		for _, entry := range []string{"source", "destination"} {
			faults := []string{"replacement", "bytes", "symlink"}
			if runtime.GOOS != "windows" {
				faults = append(faults, "mode")
			}
			for _, fault := range faults {
				t.Run(direction+"/"+entry+"/"+fault, func(t *testing.T) {
					c := newPhysicalBatchIOCase(t, direction == "restore")
					path, content := c.path, c.before
					if entry == "source" {
						path, content = c.temp(), c.after
					}
					// Windows: hold the source without FILE_SHARE_DELETE. The
					// second guard runs only after a real failed rename and its
					// sharing delay; release then substitute before revalidation.
					var held *os.File
					wantChecks := 1
					if runtime.GOOS == "windows" {
						var err error
						held, err = os.Open(c.temp())
						if err != nil {
							t.Fatal(err)
						}
						defer held.Close()
						wantChecks = 2
					}
					var external os.FileInfo
					checks := 0
					err := c.install(func() error {
						checks++
						if checks < wantChecks {
							return nil
						}
						if checks > wantChecks {
							t.Fatal("retried after refusal")
						}
						if held != nil {
							if err := held.Close(); err != nil {
								t.Fatal(err)
							}
						}
						disturbPhysicalBatchEntry(t, path, fault, content, c.mode)
						var err error
						external, err = os.Lstat(path)
						if err != nil {
							t.Fatal(err)
						}
						return nil
					})
					if err == nil || checks != wantChecks {
						t.Fatalf("install = %v after %d attempts, want refusal on attempt %d", err, checks, wantChecks)
					}
					if entry == "source" {
						if err := c.cleanup(); err == nil {
							t.Fatal("accepted foreign stage for cleanup")
						}
						c.assertEntry(t, c.expected.File, c.before)
					} else {
						if err := c.cleanup(); err != nil {
							t.Fatal(err)
						}
						if _, err := os.Lstat(c.temp()); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("unused owned stage survived: %v", err)
						}
					}
					if fault == "bytes" {
						content = "external"
					}
					assertPhysicalBatchEntryUnchanged(t, path, external, content)
				})
			}
		}
	}
}

func TestPhysicalBatchRefusesChangedParent(t *testing.T) {
	for _, fault := range []string{"missing", "new-directory", "symlink"} {
		t.Run(fault, func(t *testing.T) {
			c := newPhysicalBatchIOCase(t, false)
			dir := filepath.Dir(c.path)
			saved := dir + "-saved"
			if err := os.Rename(dir, saved); err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "new-directory":
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				for _, path := range []string{c.path, c.temp()} {
					if err := os.Link(filepath.Join(saved, filepath.Base(path)), path); err != nil {
						t.Fatal(err)
					}
				}
			case "symlink":
				physicalBatchSymlink(t, saved, dir)
			}
			if _, err := stagePhysicalBatchFile(c.path, c.expected.Parent, []byte(c.after), c.mode); err == nil {
				t.Fatal("staged in an unverified directory")
			}
			if err := c.install(func() error { return nil }); err == nil {
				t.Fatal("installed in an unverified directory")
			}
			if err := c.cleanup(); err == nil {
				t.Fatal("accepted an unverified parent during cleanup")
			}
			if fault == "missing" {
				if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing directory recreated: %v", err)
				}
			} else if data, err := os.ReadFile(c.temp()); err != nil || string(data) != c.after {
				t.Fatalf("foreign temp changed: %q, %v", data, err)
			}
			c.path = filepath.Join(saved, filepath.Base(c.path))
			c.assertEntry(t, c.expected.File, c.before)
		})
	}
}

func TestPhysicalBatchRefusesSymlinkCapture(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "other"), []byte("text"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "link")
	physicalBatchSymlink(t, "other", path)
	if _, _, _, err := readPhysicalBatchFile(path); !errors.Is(err, errNotRegularFile) {
		t.Fatalf("link capture = %v", err)
	}
	if to, err := os.Readlink(path); err != nil || to != "other" {
		t.Fatalf("link changed: %q, %v", to, err)
	}
}

func TestPhysicalBatchStageDoesNotAuthorizeTargetRemoval(t *testing.T) {
	c := newPhysicalBatchIOCase(t, false)
	// Use the generated entry itself as the target: the name, parent,
	// identity, mode and bytes all match, but cleanup must not remove it.
	c.path = c.temp()
	if err := c.cleanup(); err == nil {
		t.Fatal("accepted the destination as its own stage")
	}
	c.assertEntry(t, c.stage.Identity, c.after)
}
