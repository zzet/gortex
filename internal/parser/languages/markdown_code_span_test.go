package languages

import (
	"strings"
	"testing"
)

func TestMaskMarkdownCodeSpans(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "inline links and wiki links",
			input: "Use `[a](x.md)` and `[[Wiki]]`.",
			want:  "Use " + strings.Repeat(" ", len("`[a](x.md)`")) + " and " + strings.Repeat(" ", len("`[[Wiki]]`")) + ".",
		},
		{
			name:  "newlines preserved",
			input: "`[a](x.md)\n[[b]]`",
			want:  strings.Repeat(" ", len("`[a](x.md)")) + "\n" + strings.Repeat(" ", len("[[b]]`")),
		},
		{
			name:  "matching backtick run",
			input: "`` `[a](x.md)` ``",
			want:  strings.Repeat(" ", len("`` `[a](x.md)` ``")),
		},
		{
			name:  "unmatched opener unchanged",
			input: "`[a](x.md)",
			want:  "`[a](x.md)",
		},
		{
			name:  "escaped backticks open no span",
			input: "\\`[a](x.md)\\`",
			want:  "\\`[a](x.md)\\`",
		},
		{
			name:  "escaped backtick before a real span",
			input: "\\` `[a](x.md)`",
			want:  "\\` " + strings.Repeat(" ", len("`[a](x.md)`")),
		},
		{
			name:  "backslash inside a span is literal",
			input: "`\\`[a](x.md)",
			want:  "   [a](x.md)",
		},
		{
			name:  "link next to code span",
			input: "`x`[real](y.md)",
			want:  "   [real](y.md)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := maskMarkdownCodeSpans(tt.input)
			if got != tt.want {
				t.Fatalf("maskMarkdownCodeSpans() = %q, want %q", got, tt.want)
			}
			if len(got) != len(tt.input) {
				t.Fatalf("mask changed byte length: %d != %d", len(got), len(tt.input))
			}
		})
	}
}
