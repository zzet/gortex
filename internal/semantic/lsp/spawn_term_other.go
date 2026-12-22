//go:build !unix

package lsp

import "os"

// Detached children on Windows have no portable graceful signal after
// protocol shutdown. Preserve the existing direct KILL fallback.
func ownedChildTermSignal() os.Signal { return nil }
