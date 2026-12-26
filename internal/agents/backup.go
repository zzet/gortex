package agents

import (
	"errors"
	"fmt"
	"os"
)

// writeUniqueBackup writes data to base, or to base.1, base.2, ... when
// base already exists as a regular file. O_EXCL makes the choice atomic
// so a new backup can never replace an older one, even under concurrent
// runs. An existing directory (or other non-regular path) is returned as
// an error rather than skipped, matching the old failure behavior.
func writeUniqueBackup(base string, data []byte, perm os.FileMode) (string, error) {
	path := base
	for i := 1; ; i++ {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if errors.Is(err, os.ErrExist) {
			info, statErr := os.Lstat(path)
			if statErr == nil && info.Mode().IsRegular() {
				path = fmt.Sprintf("%s.%d", base, i)
				continue
			}
		}
		if err != nil {
			return path, err
		}
		_, writeErr := f.Write(data)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			_ = os.Remove(path)
			return path, err
		}
		return path, nil
	}
}
