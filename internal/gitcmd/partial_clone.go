package gitcmd

import (
	"bytes"
	"errors"
	"log"
	"os/exec"
	"sync"
)

// warnedPartial records the repositories already warned about.
var warnedPartial sync.Map

// NoteMissingObjects logs, once per repository, that a git command in dir
// failed because a partial clone lacks objects Gortex will not fetch. It is
// for callers that run a gitcmd.Command themselves; Run and Output call it
// on their own. Any other error is ignored.
func NoteMissingObjects(dir string, err error) {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		noteMissingObjects(dir, exitErr.Stderr)
	}
}

func noteMissingObjects(dir string, stderr []byte) {
	if !bytes.Contains(stderr, []byte("lazy fetching disabled")) && !bytes.Contains(stderr, []byte("from promisor remote")) {
		return
	}
	if _, seen := warnedPartial.LoadOrStore(cacheKey(dir), true); seen {
		return
	}
	log.Printf("gitcmd: %s is a partial clone with objects missing locally; Gortex never fetches them, so history-derived results (blame, churn, co-change) for this repository are partial", cacheKey(dir))
}
