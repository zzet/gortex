package indexer

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// benchAdmitFiles is large enough that the OS path cache is not answering
// every call from one hot entry, small enough to lay down quickly.
const benchAdmitFiles = 512

// benchFileSize is the size handed to the gate. It stays under any configured
// cap so the size branch never short-circuits the measurement.
const benchFileSize = 4096

// benchUnclaimedNames carry extensions no extractor claims, so
// effectiveLanguage disowns them only after the sniff read.
var benchUnclaimedNames = []string{
	"logo-%d.sketch", "blob-%d.bin", "shard-%d.dat", "pack-%d.pak",
	"NOTICE-%d", "index-%d.idx",
}

// benchClaimedNames carry extensions the registry claims from the path alone.
var benchClaimedNames = []string{
	"mod-%d.go", "app-%d.ts", "util-%d.py", "lib-%d.rs",
}

var benchAdmitPopulations = []struct {
	name      string
	dir       string
	names     []string
	wantAdmit bool
}{
	{name: "unclaimed_included", dir: "assets", names: benchUnclaimedNames},
	{name: "unclaimed_vendored", dir: "node_modules/dpack/assets", names: benchUnclaimedNames},
	{name: "claimed_included", dir: "internal/app", names: benchClaimedNames, wantAdmit: true},
	{name: "claimed_vendored", dir: "node_modules/dpack/lib", names: benchClaimedNames},
}

// benchFileBody is binary filler: long enough to fill a sniff read, and
// shaped so no content probe can claim it as a language.
var benchFileBody = bytes.Repeat([]byte{0x00, 0x01, 0x02, 0x03}, benchFileSize/4)

// writeBenchPopulation lays benchAdmitFiles files down under root/dir, cycling
// through names, and returns their absolute paths.
func writeBenchPopulation(tb testing.TB, root, dir string, names []string) []string {
	tb.Helper()
	abs := filepath.Join(root, filepath.FromSlash(dir))
	if err := os.MkdirAll(abs, 0o755); err != nil {
		tb.Fatal(err)
	}
	paths := make([]string, 0, benchAdmitFiles)
	for i := range benchAdmitFiles {
		p := filepath.Join(abs, fmt.Sprintf(names[i%len(names)], i))
		if err := os.WriteFile(p, benchFileBody, 0o644); err != nil {
			tb.Fatal(err)
		}
		paths = append(paths, p)
	}
	return paths
}
