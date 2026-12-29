//go:build !linux

package indexer

import (
	"context"
	"os"
	"runtime"
)

// Only the Windows recursive native stream supports the marker fast path
// without per-directory registration. Other backends verify in full.
type relationInventory struct {
	directories map[string]struct{}
	rehash      bool
}

func (i *relationInventory) record(_, rel string, d os.DirEntry) {
	if d.IsDir() {
		i.directories[rel] = struct{}{}
	}
}

func (i *relationInventory) unchanged(ctx context.Context) bool {
	return runtime.GOOS == "windows" && ctx.Err() == nil
}
