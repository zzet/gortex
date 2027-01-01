#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
number=3738
pin=02a729a24a9388f42428650d7beaf798efc33294
base=9b34505bd31df60cee09075f279316e9e8cafcda
git fetch -q origin "+refs/pull/$number/head:refs/remotes/pr/$number"
test "$(git rev-parse "refs/remotes/pr/$number")" = "$pin"
git worktree add -q --detach "$RUNNER_TEMP/exact-$number" "$pin"
cd "$RUNNER_TEMP/exact-$number"
cat > internal/indexer/community_watcher_stop_context_test.go <<'GOTEST'
//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"sync"
	"testing"
)

func TestCommunityWatcherReadsAfterIndexerReplacement(t *testing.T) {
	stopCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old, replacement := &Indexer{}, &Indexer{}
	w := &Watcher{
		indexer: old,
		stopCtx: stopCtx,
		currentIndexer: func() *Indexer {
			return replacement
		},
	}
	start := make(chan struct{})
	var work sync.WaitGroup
	for range 2 {
		work.Go(func() {
			<-start
			if w.currentMutationIndexer() != replacement {
				t.Error("watcher did not select the replacement indexer")
			}
			if replacement.stopContext() != stopCtx {
				t.Error("replacement did not inherit the watcher context")
			}
		})
	}
	close(start)
	work.Wait()
}
GOTEST
go test -trimpath -race '-gcflags=modernc.org/sqlite/lib=-race=false' '-gcflags=modernc.org/libc/...=-race=false' -tags gortex_indexer_sharded,gortex_indexer_shard1 ./internal/indexer -run '^Test(CommunityWatcherReadsAfterIndexerReplacement|CurrentMutationIndexerConcurrentFirstUseAfterReplace)$' -count=8 -timeout 15m -v
