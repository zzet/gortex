// Command ci-durations regenerates internal/citest/durations.json, the
// measured per-test durations that balance the large packages' CI shards.
//
//	go run ./scripts/ci-durations -o internal/citest/durations.json <logs>...
//
// See docs/ci-testing.md for where the logs come from.
package main

import (
	"fmt"
	"os"

	"github.com/zzet/gortex/internal/citest"
)

func main() {
	if err := citest.GenerateDurations(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "ci-durations:", err)
		os.Exit(1)
	}
}
