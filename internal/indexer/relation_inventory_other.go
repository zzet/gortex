//go:build !linux && !windows

package indexer

import (
	"context"
	"os"
)

// These backends have no ordered native barrier. Never cache the full scan.
type relationInventory struct {
	directories map[string]struct{}
	rehash      bool
}

func (i *relationInventory) record(_, rel string, d os.DirEntry) {
	if d.IsDir() {
		i.directories[rel] = struct{}{}
	}
}
func (*relationInventory) unchanged(context.Context) bool { return false }
