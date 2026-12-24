//go:build windows && (!gortex_mcp_sharded || gortex_mcp_shard2)

package mcp

import (
	"testing"

	"golang.org/x/sys/windows"
)

// Antivirus scanners and editors keep files open while allowing their
// replacement. NTFS then gives the installed file the creation time of the one
// it replaced, which must not read as somebody else's file.
func TestInstallPhysicalBatchFileWhileAnotherProgramReadsTheTarget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restore bool
	}{{"forward", false}, {"restore", true}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPhysicalBatchIOCase(t, tc.restore)
			name, err := windows.UTF16PtrFromString(c.path)
			if err != nil {
				t.Fatal(err)
			}
			reader, err := windows.CreateFile(name, windows.GENERIC_READ,
				windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
				nil, windows.OPEN_EXISTING, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = windows.CloseHandle(reader) }()
			if err := c.install(func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			c.assertEntry(t, c.stage.Identity, c.after)
		})
	}
}
