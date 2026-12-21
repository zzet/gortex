package indexer

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const (
	goListHoldEnv    = "GORTEX_INDEXER_TEST_GO_LIST_HOLD"
	goListRealEnv    = "GORTEX_INDEXER_TEST_REAL_GO"
	goListMarkEnv    = "GORTEX_INDEXER_TEST_GO_LIST_MARK"
	goListReleaseEnv = "GORTEX_INDEXER_TEST_GO_LIST_RELEASE"
)

// The running test binary is also a portable go-command shim. TestMain
// dispatches here before flag parsing, so genuine go arguments stay intact.
func runGoListHoldHelper() (int, bool) {
	if os.Getenv(goListHoldEnv) != "1" || (filepath.Base(os.Args[0]) != "go" && filepath.Base(os.Args[0]) != "go.exe") {
		return 0, false
	}
	for _, arg := range os.Args[1:] {
		if arg != "list" {
			continue
		}
		if err := os.WriteFile(os.Getenv(goListMarkEnv), nil, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1, true
		}
		for {
			if _, err := os.Stat(os.Getenv(goListReleaseEnv)); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		break
	}
	cmd := exec.Command(os.Getenv(goListRealEnv), os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode(), true
		}
		fmt.Fprintln(os.Stderr, err)
		return 1, true
	}
	return 0, true
}
