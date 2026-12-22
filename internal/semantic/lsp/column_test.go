package lsp

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestIdentifierColumn(t *testing.T) {
	src := []byte("package main\n\n// blank doc\nfunc (f *Foo) Bar() error {\n\treturn nil\n}\n")
	cases := []struct {
		name string
		line int
		want int
	}{
		// "func (f *Foo) Bar() error {" — Bar starts at col 14.
		{"Bar", 4, 14},
		// "package main" — main at col 8.
		{"main", 1, 8},
		// Identifier not on the requested line — fall back to 0.
		{"Bar", 1, 0},
		// Empty name is the fallback path.
		{"", 4, 0},
		// Past EOF — fallback.
		{"Bar", 99, 0},
	}
	for _, c := range cases {
		got := identifierColumn(src, c.line, c.name)
		if got != c.want {
			t.Errorf("identifierColumn(_, line=%d, name=%q) = %d, want %d", c.line, c.name, got, c.want)
		}
	}
}

func TestIdentifierColumn_HandlesIndentedDefs(t *testing.T) {
	// Indented method declaration — col=0 was the bug (would
	// resolve to whitespace), col=index_of_name is the fix.
	src := []byte("class Foo {\n  def hello() {\n  }\n}\n")
	got := identifierColumn(src, 2, "hello")
	if got != 6 {
		t.Errorf("expected col 6 for indented method, got %d", got)
	}
}

func TestIdentifierColumn_FirstOccurrenceWins(t *testing.T) {
	// When the name appears multiple times on the same line we
	// pick the first — matches what tree-sitter and most LSP
	// servers expect for hover/refs at the declaration site.
	src := []byte("func foo() { foo() }\n")
	got := identifierColumn(src, 1, "foo")
	if got != 5 {
		t.Errorf("expected col 5 (declaration site), got %d", got)
	}
}

func TestIdentifierColumn_StaticReceiverDisambiguatesSameLineMember(t *testing.T) {
	src := []byte("function run() { Buffer.from(\"a\"); Array.from(\"b\"); }\n")
	bufCol := IdentifierColumn(src, 1, "Buffer.from")
	arrCol := IdentifierColumn(src, 1, "Array.from")
	bareCol := IdentifierColumn(src, 1, "from")

	if bufCol <= 0 || arrCol <= 0 {
		t.Fatalf("expected both Receiver.member columns, got Buffer=%d Array=%d", bufCol, arrCol)
	}
	if bufCol >= arrCol {
		t.Fatalf("Buffer.from member column %d should precede Array.from column %d", bufCol, arrCol)
	}
	if bareCol != bufCol {
		t.Fatalf("bare from should still hit the first member (%d), got %d", bufCol, bareCol)
	}

	// Ambiguous duplicate Receiver.member → refuse (column 0).
	dup := []byte("Buffer.from(1); Buffer.from(2);\n")
	if col := IdentifierColumn(dup, 1, "Buffer.from"); col != 0 {
		t.Fatalf("duplicate Buffer.from must refuse unique locate, got col=%d", col)
	}
}

func TestIdentifierColumn_StaticReceiverOptionalChainAndCommentForms(t *testing.T) {
	opt := []byte("Buffer?.from(\"a\");\n")
	if col := IdentifierColumn(opt, 1, "Buffer.from"); col <= 0 {
		t.Fatalf("Buffer?.from should resolve member column, got %d", col)
	}

	withComment := []byte("Buffer /* comment */ .from(\"a\");\n")
	if col := IdentifierColumn(withComment, 1, "Buffer.from"); col <= 0 {
		t.Fatalf("Buffer /*comment*/ .from should resolve member column, got %d", col)
	}

	// Keep refusal on non-unique same-receiver same-member sites.
	dupOpt := []byte("Buffer?.from(1); Buffer?.from(2);\n")
	if col := IdentifierColumn(dupOpt, 1, "Buffer.from"); col != 0 {
		t.Fatalf("duplicate Buffer?.from must refuse unique locate, got col=%d", col)
	}
}

// LSP positions count UTF-16 code units. A string literal with a multibyte
// character ahead of the call site (`"héllo"`, `"😀"`) used to shift the
// requested column past the identifier by the extra UTF-8 bytes.
func TestIdentifierColumn_CountsUTF16UnitsAfterMultibyteText(t *testing.T) {
	cases := []struct {
		name string
		line string
		want int
	}{
		// é is 2 bytes, 1 UTF-16 unit.
		{"run", `msg := "héllo"; run()`, 16},
		// U+1F600 is 4 bytes, 2 UTF-16 units.
		{"run", `msg := "😀"; run()`, 13},
		// Receiver.member form takes the same path.
		{"Buffer.from", `s = "é"; Buffer.from(x)`, 16},
	}
	for _, c := range cases {
		got := identifierColumn([]byte(c.line+"\n"), 1, c.name)
		if got != c.want {
			t.Errorf("identifierColumn(%q, %q) = %d, want %d", c.line, c.name, got, c.want)
		}
	}
}

// The server reports the second member's column in UTF-16 units; the tie
// break must compare it against columns in the same unit, or the first
// member wins whenever the line carries non-ASCII text before them.
func TestDisambiguateSameLine_ColumnAfterMultibyteText(t *testing.T) {
	line := "/* é */ void Tally() {} void Fetch() {}\n"
	tally := &graph.Node{ID: "a.cs::Tally", Name: "Tally", StartLine: 1, EndLine: 1}
	fetch := &graph.Node{ID: "a.cs::Fetch", Name: "Fetch", StartLine: 1, EndLine: 1}
	site := lspSite{
		line: 1,
		// "/* é */ void Tally() {} void " is 29 UTF-16 units (30 bytes).
		col: 29,
		src: func() []byte { return []byte(line) },
	}
	got := disambiguateSameLine([]*graph.Node{tally, fetch}, site)
	if got != fetch {
		t.Fatalf("disambiguateSameLine picked %v, want Fetch", got)
	}
}
