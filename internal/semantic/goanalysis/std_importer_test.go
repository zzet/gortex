package goanalysis

import (
	"context"
	"go/build"
	"go/importer"
	"go/types"
	"sync"
)

var stdImporterGoRoot sync.Once

// stdImporter returns the default importer, able to find the standard library
// even when the test binary was built with -trimpath, as `make test` builds
// it. A trimmed binary has no GOROOT of its own, so without GOROOT in the
// environment go/build looks for "fmt" and "io" only under GOPATH and every
// type check that imports them fails. The root is taken from the same
// discovery the provider uses, once, before the first import.
func stdImporter() types.Importer {
	stdImporterGoRoot.Do(func() {
		if build.Default.GOROOT == "" {
			build.Default.GOROOT = goRoot(context.Background())
		}
	})
	return importer.Default()
}
