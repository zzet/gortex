package scip

import (
	"encoding/binary"
	"math"
	"testing"
)

// FuzzDecodeSCIPProtobuf asserts that no byte sequence can panic the decoder:
// a malformed index is a provider error, never a daemon crash.
func FuzzDecodeSCIPProtobuf(f *testing.F) {
	f.Add([]byte{})
	f.Add(appendTag(nil, 2, 2))
	f.Add(encodeSCIPForTesting(&SCIPIndex{
		Documents: []SCIPDocument{{RelativePath: "main.go"}},
	}))
	hugeLength := appendTag(nil, 2, 2)
	hugeLength = binary.AppendUvarint(hugeLength, math.MaxUint64)
	f.Add(hugeLength)

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = decodeSCIPProtobuf(data)
	})
}
