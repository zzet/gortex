package trigram

import (
	"encoding/binary"
	"errors"
	"io"
	"math/bits"
	"os"
	"slices"
)

// builder makes an Index from a whole corpus without the garbage of adding the
// documents one by one. A build can run beside a save, so its peak counts, not
// only what it leaves behind. It reuses one read buffer and one trigram set
// for all files, keeps the documents packed, and lays out the posting lists
// once, at their final size, when every document is known.
type builder struct {
	ix      *Index
	counts  map[trigram]uint32
	order   []uint32 // docIDs in the order they were added
	seen    []uint64 // one bit per possible trigram
	words   []uint64 // which words of seen are in use
	tgs     []trigram
	packed  []byte
	content []byte
}

func newBuilder() *builder {
	return &builder{
		ix:     New(),
		counts: make(map[trigram]uint32),
		seen:   make([]uint64, 1<<24/64),
		words:  make([]uint64, 1<<24/64/64),
	}
}

// add records a document. Each docID may be added only once.
func (b *builder) add(docID uint32, content []byte) {
	tgs := b.trigrams(content)
	for _, tg := range tgs {
		b.counts[tg]++
	}
	b.packed = appendPacked(b.packed[:0], tgs)
	packed := slices.Clone(b.packed)
	b.ix.docs[docID] = struct{}{}
	b.ix.perDoc[docID] = packed
	b.ix.pairs += int64(len(tgs))
	b.ix.packedBytes += int64(len(packed))
	b.order = append(b.order, docID)
}

// trigrams is the package function of that name with a reused set. The result
// is ascending and valid until the next call.
func (b *builder) trigrams(content []byte) []trigram {
	b.tgs = b.tgs[:0]
	if len(content) < 3 {
		return b.tgs
	}
	tg := uint32(content[0])<<8 | uint32(content[1])
	for _, c := range content[2:] {
		tg = (tg<<8 | uint32(c)) & 0xffffff
		b.seen[tg/64] |= 1 << (tg % 64)
		b.words[tg/64/64] |= 1 << (tg / 64 % 64)
	}
	for i, used := range b.words {
		for ; used != 0; used &= used - 1 {
			word := i*64 + bits.TrailingZeros64(used)
			for set := b.seen[word]; set != 0; set &= set - 1 {
				b.tgs = append(b.tgs, trigram(word*64+bits.TrailingZeros64(set)))
			}
			b.seen[word] = 0
		}
		b.words[i] = 0
	}
	return b.tgs
}

// finish lays out the posting lists and returns the index. The builder must
// not be used afterwards.
func (b *builder) finish() *Index {
	ix := b.ix
	b.seen, b.words, b.tgs, b.packed, b.content = nil, nil, nil, nil, nil
	postings := make([]uint32, ix.pairs)
	ix.post = make(map[trigram][]uint32, len(b.counts))
	for tg, n := range b.counts {
		// The capacity ends with the list, so a later Add copies the list
		// instead of writing into its neighbour.
		ix.post[tg] = postings[:0:n]
		postings = postings[n:]
	}
	b.counts = nil
	for _, docID := range b.order {
		for tg := range unpacked(ix.perDoc[docID]) {
			ix.post[tg] = append(ix.post[tg], docID)
		}
	}
	return ix
}

// read returns the file's content, valid until the next call.
func (b *builder) read(path string, size int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	// One byte more than expected, so that a file of that size ends the loop
	// without growing the buffer.
	b.content = slices.Grow(b.content[:0], int(size)+1)
	for {
		n, err := f.Read(b.content[len(b.content):cap(b.content)])
		b.content = b.content[:len(b.content)+n]
		if errors.Is(err, io.EOF) {
			return b.content, nil
		}
		if err != nil {
			return nil, err
		}
		if len(b.content) == cap(b.content) {
			b.content = slices.Grow(b.content, 512)
		}
	}
}

// appendPacked appends ascending trigrams as the varint gaps between them,
// which takes one or two bytes for most instead of four.
func appendPacked(dst []byte, tgs []trigram) []byte {
	var last trigram
	for _, tg := range tgs {
		dst = binary.AppendUvarint(dst, uint64(tg-last))
		last = tg
	}
	return dst
}

// unpacked yields the trigrams appendPacked stored.
func unpacked(packed []byte) func(yield func(trigram) bool) {
	return func(yield func(trigram) bool) {
		var tg trigram
		for len(packed) > 0 {
			gap, n := binary.Uvarint(packed)
			packed = packed[n:]
			tg += trigram(gap)
			if !yield(tg) {
				return
			}
		}
	}
}
