//go:build unix

package lsp

import (
	"os"
	"syscall"
)

func ownedChildTermSignal() os.Signal { return syscall.SIGTERM }
