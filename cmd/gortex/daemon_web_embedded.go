//go:build gortex_web

package main

import (
	"embed"
	"io/fs"
)

// Include Next's _next directory and client-side navigation payloads.
//
//go:embed all:webdist
var webExport embed.FS

func init() {
	var err error
	embeddedDaemonWeb, err = fs.Sub(webExport, "webdist")
	if err != nil {
		panic(err)
	}
}
