//go:build !unix

package lsp

import (
	"os"
	"testing"
)

func assertChildKilledByPlatformSignal(*testing.T, *os.ProcessState) {}
