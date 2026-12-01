package gitcmd

import (
	"bytes"
	"encoding/binary"
	"os"
	"slices"
)

// indexReadMaxBytes caps the index file readIndexGitlinks will load.
const indexReadMaxBytes = 512 << 20

// readIndexGitlinks returns the paths of the gitlink (mode 160000) entries
// in the index file at path, reading it directly instead of spawning
// `git ls-files`. ok is false for anything it does not fully understand —
// a version other than 2-4, a split index (whose entries live in a shared
// index), a sparse index (whose directory entries hide paths), or any
// truncation — and the caller then asks git.
func readIndexGitlinks(path string, hashSize int) (links []string, ok bool) {
	info, err := os.Stat(path)
	if err != nil || info.Size() < 12 || info.Size() > indexReadMaxBytes {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 12+hashSize || !bytes.Equal(data[:4], []byte("DIRC")) {
		return nil, false
	}
	version := binary.BigEndian.Uint32(data[4:8])
	if version < 2 || version > 4 {
		return nil, false
	}
	count := int(binary.BigEndian.Uint32(data[8:12]))
	fixed := 40 + hashSize + 2 // stat fields, object id, flags
	offset := 12
	var previous []byte
	for i := 0; i < count; i++ {
		if offset+fixed > len(data) {
			return nil, false
		}
		entry := data[offset:]
		mode := binary.BigEndian.Uint32(entry[24:28])
		flags := binary.BigEndian.Uint16(entry[40+hashSize : fixed])
		header := fixed
		if flags&0x4000 != 0 {
			if version < 3 {
				return nil, false
			}
			header += 2
		}
		if offset+header > len(data) {
			return nil, false
		}
		rest := data[offset+header:]
		var name []byte
		if version == 4 {
			strip, n := binary.Uvarint(rest)
			if n <= 0 || strip > uint64(len(previous)) {
				return nil, false
			}
			end := bytes.IndexByte(rest[n:], 0)
			if end < 0 {
				return nil, false
			}
			name = append(append([]byte(nil), previous[:len(previous)-int(strip)]...), rest[n:n+end]...)
			previous = name
			offset += header + n + end + 1
		} else {
			end := bytes.IndexByte(rest, 0)
			if end < 0 {
				return nil, false
			}
			name = rest[:end]
			offset += (header + end + 8) &^ 7 // NUL-padded to a multiple of eight
		}
		if mode&0o170000 == 0o160000 {
			if p := string(name); !slices.Contains(links, p) {
				links = append(links, p)
			}
		}
	}
	// Extensions follow the entries, then the trailing checksum.
	for offset+8 <= len(data)-hashSize {
		signature := data[offset : offset+4]
		length := int(binary.BigEndian.Uint32(data[offset+4 : offset+8]))
		if bytes.Equal(signature, []byte("link")) || bytes.Equal(signature, []byte("sdir")) {
			return nil, false
		}
		if length < 0 || offset+8+length > len(data)-hashSize {
			return nil, false
		}
		offset += 8 + length
	}
	if offset != len(data)-hashSize {
		return nil, false
	}
	return links, true
}
