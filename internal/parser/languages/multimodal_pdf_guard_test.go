package languages

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// withinTime fails the test instead of hanging when f does not return: the
// bugs pinned here are loops that never end.
func withinTime[T any](t *testing.T, f func() T) T {
	t.Helper()
	limit := 10 * time.Second
	if raceDetectorOn {
		limit = time.Minute // the race detector slows the byte-by-byte scan about tenfold
	}
	done := make(chan T, 1)
	go func() { done <- f() }()
	select {
	case v := <-done:
		return v
	case <-time.After(limit):
		t.Fatalf("did not return within %v", limit)
		panic("unreachable")
	}
}

func TestPDFInterpretEnds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		ends    bool
	}{
		{"normal text", "BT /F1 10 Tf (ab) Tj [(c) -20 (d)] TJ ET", true},
		{"empty", "", true},
		{"open array", "BT [ 1 2", false},
		{"open nested array", "[ [ 1 ]", false},
		{"open hex string", "<41", false},
		{"open hex string after one digit", "<4", false},
		{"lone angle bracket at the end", "1 0 0 1 0 0 cm <", false},
		{"bracket inside a literal string", "(a [ b) Tj", true},
		{"bracket inside a comment", "% [\nBT (x) Tj ET", true},
		{"comment at the end", "BT (x) Tj ET % [", true},
		{"open literal string", "(a [ b", true},
		{"open dictionary", "<< /A 1", true},
		{"array open in a dictionary", "<< /A [ 1", false},
		{"dictionary end inside an array", "[ 1 >> 2", false},
		{"operator inside an array", "[ 1 Tj", true},
		{"stray closing bracket", "] [", true},
		{"non-name dictionary key", "<< 1 [", true},
		{"invalid escape stops the reader", `(\q) [`, true},
		{"malformed hex string stops the reader", "<4G> [", true},
		{"integer out of range stops the reader", "99999999999999999999 [", true},
		{"inline image bytes read as tokens", "BI /W 1 /H 1 ID \x00\x01[", false},
		{"inline image with a closed array", "BI /W 1 ID [ 1 ] EI", true},
		{"inline image with an operator in an array", "BI /W 1 ID [ EI", true},
		{"very long array", "BT [" + strings.Repeat("(ab) -10 ", 200_000) + "] TJ ET", true},
		{"long numbers", "BT 123456789012345678 -1234567890.12345 Td ET", true},
		{"deep but bounded nesting", strings.Repeat("[ ", 400) + strings.Repeat("] ", 400), true},
		{"nesting over the bound", strings.Repeat("[ ", pdfStreamMaxNesting+1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := withinTime(t, func() bool { return pdfInterpretEnds(strings.NewReader(tc.content)) })
			require.Equal(t, tc.ends, got)
		})
	}
}

// spaces is an endless stream of blanks.
type spaces struct{}

func (spaces) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

// pdfNormalPage repeats ordinary page content up to size bytes.
func pdfNormalPage(size int) string {
	var b strings.Builder
	for b.Len() < size {
		b.WriteString("BT /F1 10 Tf 72 700 Td [(Hello) -250 (world)] TJ (and more) Tj ET 0.5 0 0 RG 10 10 m 20 20 l S\n")
	}
	return b.String()
}

// pdfScanMaxAllocs bounds the allocations of one scan. The scan allocates its
// reader, the reader's buffer, its own state and a few slice growths, a handful
// whatever the size of the stream; work per token would show as more than a
// hundred thousand on the 1 MiB page below. testing.AllocsPerRun counts the
// whole process, so the bound leaves room for goroutines of earlier tests.
const pdfScanMaxAllocs = 1000

// TestPDFInterpretEndsDoesNoWorkPerToken checks the cost of the scan through
// its allocations, which do not depend on the speed of the machine. The scan
// runs over every content stream of every indexed PDF, so its own cost on a
// normal page has to stay small.
func TestPDFInterpretEndsDoesNoWorkPerToken(t *testing.T) {
	content := pdfNormalPage(1 << 20)
	allocs := testing.AllocsPerRun(3, func() {
		if !pdfInterpretEnds(strings.NewReader(content)) {
			t.Fatal("a normal page ends")
		}
	})
	t.Logf("%v allocations to scan %d bytes", allocs, len(content))
	require.LessOrEqual(t, allocs, float64(pdfScanMaxAllocs))
}

// TestPDFInterpretEndsIsCheapOnALargeNormalPage guards against a scan that
// grows faster than its input, and nothing finer: the limit leaves room for a
// slow machine. The race detector slows every byte too much for a time limit.
func TestPDFInterpretEndsIsCheapOnALargeNormalPage(t *testing.T) {
	if testing.Short() || raceDetectorOn {
		t.Skip("timing check skipped under -short and the race detector")
	}
	content := pdfNormalPage(5 << 20)
	start := time.Now()
	require.True(t, pdfInterpretEnds(strings.NewReader(content)))
	took := time.Since(start)
	t.Logf("scanned %d bytes in %v", len(content), took)
	require.Less(t, took, 5*time.Second)
}

func TestPDFInterpretEndsBoundsTheBytesRead(t *testing.T) {
	// The real bound is pdfStreamScanMaxBytes; a smaller one keeps the test
	// short, the race detector's slowdown included.
	const bound = 1 << 20
	r := &countingReader{r: spaces{}}
	got := withinTime(t, func() bool { return pdfInterpretEndsWithin(r, bound) })
	require.False(t, got, "a stream over the bound is left out")
	require.LessOrEqual(t, r.n, int64(bound+64<<10))
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// pdfShiftCMap maps a and b to X and Y, so text shown without the font
// differs from text shown with it.
const pdfShiftCMap = `/CIDInit /ProcSet findresource begin
12 dict begin
begincmap
1 begincodespacerange
<00> <FF>
endcodespacerange
1 beginbfrange
<61> <62> <0058>
endbfrange
endcmap
CMapName currentdict /CMap defineresource pop
end
end`

// buildContentsPDF renders a one-page PDF whose /Contents is an array of the
// given streams and whose font F1 carries cmap as its ToUnicode CMap.
func buildContentsPDF(t *testing.T, cmap string, contents ...string) []byte {
	t.Helper()
	deflate := func(s string) []byte {
		var b bytes.Buffer
		zw := zlib.NewWriter(&b)
		_, err := zw.Write([]byte(s))
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		return b.Bytes()
	}
	stream := func(s string) []byte {
		data := deflate(s)
		return fmt.Appendf(nil, "<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", len(data), data)
	}
	// Objects: 1 catalog, 2 pages, 3 font, 4 cmap, 5 page, 6.. contents.
	refs := make([]string, len(contents))
	for i := range contents {
		refs[i] = fmt.Sprintf("%d 0 R", 6+i)
	}
	objs := [][]byte{
		[]byte("<< /Type /Catalog /Pages 2 0 R >>"),
		[]byte("<< /Type /Pages /Kids [5 0 R] /Count 1 >>"),
		[]byte("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /ToUnicode 4 0 R >>"),
		stream(cmap),
		fmt.Appendf(nil, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents [%s] >>", strings.Join(refs, " ")),
	}
	for _, c := range contents {
		objs = append(objs, stream(c))
	}
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, body := range objs {
		offsets[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return out.Bytes()
}

func pdfPageTexts(t *testing.T, data []byte) []string {
	t.Helper()
	type result struct {
		nodes []*graph.Node
		err   error
	}
	// The extraction runs off the test goroutine, so it reports back
	// instead of failing there.
	got := withinTime(t, func() result {
		var r result
		r.err = NewPDFExtractor().ExtractStream("doc.pdf", bytes.NewReader(data), int64(len(data)),
			func(n *graph.Node, _ []*graph.Edge) { r.nodes = append(r.nodes, n) })
		return r
	})
	require.NoError(t, got.err)
	var texts []string
	for _, n := range pdfPageNodes(got.nodes) {
		texts = append(texts, n.Meta["section_text"].(string))
	}
	return texts
}

func TestPDFExtractor_UnfinishedStreamsAreLeftOut(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cmap     string
		contents []string
		want     []string
	}{
		{
			name:     "normal page",
			contents: []string{"BT /F1 10 Tf (ab) Tj ET", "BT (cd) Tj ET"},
			want:     []string{"ab cd"},
		},
		{
			// No bound of the scan may cut the text of a long valid array;
			// only the page's own text cap does.
			name:     "very long array",
			contents: []string{"BT /F1 10 Tf [" + strings.Repeat("(ab) -10 ", 200_000) + "] TJ ET"},
			want:     []string{strings.Repeat("ab", pdfPageTextCap/2)},
		},
		{
			name:     "open array",
			contents: []string{"BT /F1 10 Tf (ab) Tj [ 1 2"},
		},
		{
			name:     "open hex string",
			contents: []string{"BT /F1 10 Tf <41"},
		},
		{
			// The format allows an array to span streams; the library
			// starts a new tokenizer for each, so the first never ends.
			// Only that stream is left out. The second panics at its
			// stray bracket, which ends only that stream.
			name:     "array split over two streams",
			contents: []string{"BT /F1 10 Tf (ab) Tj ET", "BT [ (cd)", "(ef) ] TJ ET", "BT (gh) Tj ET"},
			want:     []string{"ab gh"},
		},
		{
			// A token split between two streams that both end: the reader
			// keeps its operands across them, so the text and the font
			// survive. The CMap maps a and b to X and Y, so a lost font
			// would show as "ab".
			name:     "operand split over streams",
			cmap:     pdfShiftCMap,
			contents: []string{"BT /F1 10 Tf (ab)", "Tj ET"},
			want:     []string{"XY"},
		},
		{
			name:     "font operands split over streams",
			cmap:     pdfShiftCMap,
			contents: []string{"BT /F1 10", "Tf (ab) Tj ET"},
			want:     []string{"XY"},
		},
		{
			// With a stream that would not end, each stream starts with an
			// empty operand stack: the string split from its Tj is lost,
			// while the font set before the split carries over.
			name:     "operand split on a page with an unfinished stream",
			cmap:     pdfShiftCMap,
			contents: []string{"BT /F1 10 Tf (ab)", "Tj (ab) Tj ET", "BT [ (ab)"},
			want:     []string{"XY"},
		},
		{
			name:     "broken ToUnicode decodes raw",
			cmap:     "/CIDInit /ProcSet findresource begin begincmap 1 beginbfchar <41",
			contents: []string{"BT /F1 10 Tf (ab) Tj ET"},
			want:     []string{"ab"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmap := tc.cmap
			if cmap == "" {
				cmap = pdfToUnicodeCMap
			}
			require.Equal(t, tc.want, pdfPageTexts(t, buildContentsPDF(t, cmap, tc.contents...)))
		})
	}
}
