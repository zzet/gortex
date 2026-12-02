package mcp

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// errNotRegularFile marks a read refused because the path is a FIFO, socket,
// device or other non-regular file. Opening a FIFO for reading blocks until a
// writer appears, so serving one would hold the request (and a goroutine)
// until its deadline.
var errNotRegularFile = errors.New("not a regular file")

// openRegularFile opens path for reading only when it is a regular file. The
// open itself does not block (O_NONBLOCK on POSIX), and the descriptor's own
// mode is checked, so a path swapped for a FIFO after a Stat is still refused.
// Every MCP read of a caller- or graph-named file goes through it.
func openRegularFile(path string) (*os.File, error) {
	f, err := openPhysicalEvidenceFile(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %s (%s)", errNotRegularFile, path, info.Mode().Type())
	}
	return f, nil
}

// readRegularFile is os.ReadFile behind openRegularFile.
func readRegularFile(path string) ([]byte, error) {
	f, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	size := 512
	if info, err := f.Stat(); err == nil && info.Size() > 0 && info.Size() < 1<<40 {
		size = int(info.Size()) + 1
	}
	data := make([]byte, 0, size)
	for {
		n, err := f.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if err != nil {
			if err == io.EOF {
				return data, nil
			}
			return nil, err
		}
		if len(data) >= cap(data) {
			data = append(data, 0)[:len(data)]
		}
	}
}
