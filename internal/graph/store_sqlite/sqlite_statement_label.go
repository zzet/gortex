package store_sqlite

import (
	"regexp"
	"strings"
)

const (
	// statementLabelMax bounds the statement text of one log line.
	statementLabelMax = 320
	// statementLabelHead is how much of a longer statement is kept in front of
	// its FROM.
	statementLabelHead = 100
	// statementLabelScan bounds the text a label is made from: an IN list or a
	// VALUES list can make a statement hundreds of kilobytes long, and a label
	// may be made while the writer is held.
	statementLabelScan = 16 << 10

	statementLabelCut = " ... "
)

var statementPlaceholders = regexp.MustCompile(`\?\d*(?:, ?\?\d*){3,}`)

// statementLabel renders a statement for one log line. A statement that fits is
// only joined to one line. A longer one keeps its start and then goes on at its
// main FROM: the column list of a full-row read alone is longer than a label,
// and the tables and conditions are what tells its caller from the others.
func statementLabel(query string) string {
	if len(query) > statementLabelScan {
		query = query[:statementLabelScan]
	}
	label := strings.Join(strings.Fields(query), " ")
	if len(label) <= statementLabelMax {
		return label
	}
	label = statementPlaceholders.ReplaceAllString(label, "?,...")
	if len(label) <= statementLabelMax {
		return label
	}
	from := statementFrom(label)
	if from <= statementLabelHead {
		return label[:statementLabelMax]
	}
	tail := label[from:]
	if room := statementLabelMax - statementLabelHead - len(statementLabelCut); len(tail) > room {
		tail = tail[:room]
	}
	return label[:statementLabelHead] + statementLabelCut + tail
}

// statementFrom is the offset of the statement's own FROM: the first one outside
// parentheses and string literals, or the first one in a subquery when the
// statement has none of its own. -1 when there is no FROM.
func statementFrom(statement string) int {
	const from = " FROM "
	depth, nested, quoted := 0, -1, false
	for i := 0; i < len(statement); i++ {
		switch c := statement[i]; {
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ' ' && i+len(from) <= len(statement) && strings.EqualFold(statement[i:i+len(from)], from):
			if depth == 0 {
				return i + 1
			}
			if nested < 0 {
				nested = i + 1
			}
		}
	}
	return nested
}
