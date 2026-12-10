package scip

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// A corrupt protobuf length can truncate to a negative int and pass the old
// pos+int(length) bounds check, then panic when the slice is taken. Both the
// read path and the skip path must reject it.
func TestDecodeSCIPProtobufRejectsOverflowingLengths(t *testing.T) {
	tests := []struct {
		name string
		tag  []byte
	}{
		{"document length", appendTag(nil, 2, 2)},
		{"skipped field length", appendTag(nil, 5, 2)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := binary.AppendUvarint(tt.tag, math.MaxUint64)
			_, err := decodeSCIPProtobuf(data)
			require.Error(t, err)
		})
	}
}
