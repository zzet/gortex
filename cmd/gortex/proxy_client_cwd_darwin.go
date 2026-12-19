//go:build darwin && cgo

package main

/*
#include <libproc.h>
*/
import "C"

import (
	"os"
	"unsafe"
)

// parentProcessCWD reads the current working directory of the process that
// spawned this proxy — the MCP host — with proc_pidinfo. It returns "" when
// there is no meaningful parent (orphaned to launchd), the call fails, or the
// directory was deleted.
func parentProcessCWD() string {
	ppid := os.Getppid()
	if ppid <= 1 {
		return ""
	}
	var info C.struct_proc_vnodepathinfo
	size := C.int(unsafe.Sizeof(info))
	if C.proc_pidinfo(C.int(ppid), C.PROC_PIDVNODEPATHINFO, 0, unsafe.Pointer(&info), size) != size {
		return ""
	}
	// proc_pidinfo still reports a deleted directory's old path.
	cwd := C.GoString(&info.pvi_cdir.vip_path[0])
	if _, err := os.Stat(cwd); err != nil {
		return ""
	}
	return cwd
}
