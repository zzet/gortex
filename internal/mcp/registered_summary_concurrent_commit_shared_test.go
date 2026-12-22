package mcp

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// rewriteKeepingStamp changes bytes in place without changing the file's size
// or disk stamp, so only a byte check can notice the write.
func rewriteKeepingStamp(path string, stamp diskStamp, old, replacement string) error {
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	changed := strings.Replace(string(current), old, replacement, 1)
	if changed == string(current) || len(changed) != len(current) {
		return fmt.Errorf("rewrite of %q must change bytes and keep the length", old)
	}
	if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
		return err
	}
	if err := os.Chtimes(path, stamp.info.ModTime(), stamp.info.ModTime()); err != nil {
		return err
	}
	after, err := statDiskStamp(path)
	if err != nil {
		return err
	}
	if !stamp.matches(after) {
		return errors.New("rewrite changed the disk stamp")
	}
	return nil
}
