package indexer

import (
	"testing"
	"unicode/utf16"
)

// utf16LEWithBOM encodes s as UTF-16LE with the byte-order mark a Windows
// tooling writer puts on the file.
func utf16LEWithBOM(t *testing.T, s string) []byte {
	t.Helper()
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, 2+len(units)*2)
	out = append(out, 0xFF, 0xFE)
	for _, u := range units {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

// utf16BEWithBOM encodes s as UTF-16BE with the byte-order mark.
func utf16BEWithBOM(t *testing.T, s string) []byte {
	t.Helper()
	units := utf16.Encode([]rune(s))
	out := make([]byte, 0, 2+len(units)*2)
	out = append(out, 0xFE, 0xFF)
	for _, u := range units {
		out = append(out, byte(u>>8), byte(u))
	}
	return out
}
