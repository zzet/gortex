package goanalysis

import (
	"bytes"
	"testing"
)

func TestGoRootOutputWrite(t *testing.T) {
	t.Run("under limit", func(t *testing.T) {
		var out goRootOutput
		p := bytes.Repeat([]byte("a"), goRootOutputLimit/2)
		n, err := out.Write(p)
		if err != nil {
			t.Fatalf("Write returned error: %v", err)
		}
		if n != len(p) {
			t.Fatalf("Write returned %d, want %d", n, len(p))
		}
		if got := out.buf.Len(); got != len(p) {
			t.Fatalf("buffer length = %d, want %d", got, len(p))
		}
		if !bytes.Equal(out.buf.Bytes(), p) {
			t.Fatalf("buffer contents differ from input")
		}
	})

	t.Run("crossing limit", func(t *testing.T) {
		var out goRootOutput
		p := bytes.Repeat([]byte("b"), goRootOutputLimit+100)
		n, err := out.Write(p)
		if err != nil {
			t.Fatalf("Write returned error: %v", err)
		}
		if n != len(p) {
			t.Fatalf("Write returned %d, want original length %d", n, len(p))
		}
		if got := out.buf.Len(); got != goRootOutputLimit {
			t.Fatalf("buffer length = %d, want %d", got, goRootOutputLimit)
		}
		if !bytes.Equal(out.buf.Bytes(), p[:goRootOutputLimit]) {
			t.Fatalf("buffer is not the first %d bytes of input", goRootOutputLimit)
		}
	})

	t.Run("subsequent write after limit", func(t *testing.T) {
		var out goRootOutput
		first := bytes.Repeat([]byte("c"), goRootOutputLimit+50)
		if _, err := out.Write(first); err != nil {
			t.Fatalf("first Write returned error: %v", err)
		}
		extra := []byte("more output that should be dropped")
		n, err := out.Write(extra)
		if err != nil {
			t.Fatalf("second Write returned error: %v", err)
		}
		if n != len(extra) {
			t.Fatalf("second Write returned %d, want %d", n, len(extra))
		}
		if got := out.buf.Len(); got != goRootOutputLimit {
			t.Fatalf("buffer length = %d, want %d", got, goRootOutputLimit)
		}
		if !bytes.Equal(out.buf.Bytes(), first[:goRootOutputLimit]) {
			t.Fatalf("buffer changed after reaching the limit")
		}
	})

	t.Run("exact boundary", func(t *testing.T) {
		var out goRootOutput
		p := bytes.Repeat([]byte("d"), goRootOutputLimit)
		n, err := out.Write(p)
		if err != nil {
			t.Fatalf("Write returned error: %v", err)
		}
		if n != len(p) {
			t.Fatalf("Write returned %d, want %d", n, len(p))
		}
		if got := out.buf.Len(); got != goRootOutputLimit {
			t.Fatalf("buffer length = %d, want %d", got, goRootOutputLimit)
		}
		if !bytes.Equal(out.buf.Bytes(), p) {
			t.Fatalf("buffer contents differ from input")
		}
	})
}
