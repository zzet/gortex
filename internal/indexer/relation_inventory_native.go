//go:build linux || windows

package indexer

import (
	"context"
	"os"
	"time"
)

type relationInventory struct {
	directories map[string]struct{}
	entries     []relationFileObservation
	uncertain   bool
	rehash      bool
	cutoff      time.Time
}

func (i *relationInventory) record(path, rel string, d os.DirEntry) {
	if d.IsDir() {
		i.directories[rel] = struct{}{}
	}
	if i.uncertain {
		return
	}
	if i.cutoff.IsZero() {
		// Linux timestamps can lag time.Now by a jiffy (gitstate read-set
		// margin). A racy observation never becomes trustworthy by aging.
		i.cutoff = time.Now().Add(-50 * time.Millisecond)
	}
	if stamp, ok := observeRelationFile(path, d); ok {
		if stamp.ambiguous(i.cutoff) {
			i.rehash = true
		}
		i.entries = append(i.entries, stamp)
		return
	}
	i.uncertain = true
	i.entries = nil
}

func (i *relationInventory) unchanged(ctx context.Context) bool {
	if i.uncertain {
		return false
	}
	for _, was := range i.entries {
		if ctx.Err() != nil {
			return false
		}
		if now, ok := observeRelationFile(was.path, nil); !ok || now != was {
			return false
		}
	}
	return true
}
