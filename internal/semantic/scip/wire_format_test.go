package scip

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDecodeSCIPProtobufUsesPublishedFieldNumbers pins the decoder to the field
// numbers of the published schema (scip.proto in github.com/sourcegraph/scip):
//
//	Document:     relative_path = 1, language = 4
//	Relationship: is_reference = 2, is_implementation = 3
//
// The bytes are assembled tag by tag here rather than through
// encodeSCIPForTesting, so the test cannot share an assumption with the decoder.
// A round trip through a helper that mirrors the decoder passes with any field
// numbers; an index written by a real indexer does not.
func TestDecodeSCIPProtobufUsesPublishedFieldNumbers(t *testing.T) {
	const (
		wireVarint = 0
		wireBytes  = 2
	)

	implementation := appendBytes(appendTag(nil, 1, wireBytes), []byte("sym IDevice#"))
	implementation = binary.AppendUvarint(appendTag(implementation, 3, wireVarint), 1) // is_implementation

	reference := appendBytes(appendTag(nil, 1, wireBytes), []byte("sym Other#"))
	reference = binary.AppendUvarint(appendTag(reference, 2, wireVarint), 1) // is_reference

	symbol := appendBytes(appendTag(nil, 1, wireBytes), []byte("sym DeviceA#"))
	symbol = appendBytes(appendTag(symbol, 4, wireBytes), implementation)
	symbol = appendBytes(appendTag(symbol, 4, wireBytes), reference)

	document := appendBytes(appendTag(nil, 4, wireBytes), []byte("C#"))             // language
	document = appendBytes(appendTag(document, 1, wireBytes), []byte("DeviceA.cs")) // relative_path
	document = appendBytes(appendTag(document, 3, wireBytes), symbol)

	index := appendBytes(appendTag(nil, 2, wireBytes), document)

	decoded, err := decodeSCIPProtobuf(index)
	require.NoError(t, err)
	require.Len(t, decoded.Documents, 1)

	doc := decoded.Documents[0]
	assert.Equal(t, "DeviceA.cs", doc.RelativePath, "relative_path is field 1; field 4 is the document's language")

	require.Len(t, doc.Symbols, 1)
	require.Len(t, doc.Symbols[0].Relationships, 2)

	impl := doc.Symbols[0].Relationships[0]
	assert.Equal(t, "sym IDevice#", impl.Symbol)
	assert.True(t, impl.IsImplementation, "is_implementation is field 3")
	assert.False(t, impl.IsReference)

	ref := doc.Symbols[0].Relationships[1]
	assert.Equal(t, "sym Other#", ref.Symbol)
	assert.True(t, ref.IsReference, "is_reference is field 2")
	assert.False(t, ref.IsImplementation)
}
