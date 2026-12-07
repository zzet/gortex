package gitcmd

import (
	"bytes"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
)

// logger receives gitcmd's warnings; a no-op until SetLogger installs the
// daemon's.
var logger atomic.Pointer[zap.Logger]

func init() { logger.Store(zap.NewNop()) }

// SetLogger installs the logger gitcmd warns through. nil restores the
// no-op logger.
func SetLogger(l *zap.Logger) {
	if l == nil {
		l = zap.NewNop()
	}
	logger.Store(l)
}

// maxWarnedPartial bounds the set of repositories already warned about;
// when it fills, it starts over, so a repository may be warned about again.
const maxWarnedPartial = 1024

var (
	warnedMu      sync.Mutex
	warnedPartial = map[string]bool{}
)

func noteMissingObjects(dir string, stderr []byte) {
	if !bytes.Contains(stderr, []byte("lazy fetching disabled")) && !bytes.Contains(stderr, []byte("from promisor remote")) {
		return
	}
	key := cacheKey(dir)
	warnedMu.Lock()
	if warnedPartial[key] {
		warnedMu.Unlock()
		return
	}
	if len(warnedPartial) >= maxWarnedPartial {
		clear(warnedPartial)
	}
	warnedPartial[key] = true
	warnedMu.Unlock()
	logger.Load().Warn("gitcmd: partial clone with objects missing locally; Gortex never fetches them, so history-derived results (blame, churn, co-change) for this repository are partial",
		zap.String("repo", key))
}
