package mcp

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"

	wire "github.com/gortexhq/gcx-go"
)

const gcxTruncationComment = "# truncated_by_budget=true original_rows=%d kept_rows=%d"

// gcxSection is one header with its lines, rows and comments in order.
type gcxSection struct {
	header   string
	lines    []string
	rows     int // rows still present
	rowBytes int
	original int // rows before any budget trim, this one or an earlier one
	trimmed  bool
	clipped  bool
}

func gcxIsRow(line string) bool {
	return line != "" && !strings.HasPrefix(line, wire.CommentPrefix)
}

func parseGCXSections(payload string) []*gcxSection {
	var sections []*gcxSection
	for line := range strings.SplitSeq(strings.TrimSuffix(payload, wire.RowSep), wire.RowSep) {
		if strings.HasPrefix(line, wire.Tag+" ") {
			sections = append(sections, &gcxSection{header: line})
			continue
		}
		if len(sections) == 0 {
			return nil
		}
		sec := sections[len(sections)-1]
		var original, kept int
		if n, _ := fmt.Sscanf(line, gcxTruncationComment, &original, &kept); n == 2 {
			// Rewritten on render, still counting from the first trim.
			sec.trimmed = true
			sec.original += original - kept
			continue
		}
		sec.lines = append(sec.lines, line)
		if gcxIsRow(line) {
			sec.rows++
			sec.original++
			sec.rowBytes += len(line) + 1
		}
	}
	return sections
}

func (sec *gcxSection) comment() string {
	comment := fmt.Sprintf(gcxTruncationComment, sec.original, sec.rows)
	if sec.clipped {
		comment += " clipped_values=true"
	}
	return comment
}

func (sec *gcxSection) size() int {
	size := len(sec.header) + 1
	for _, line := range sec.lines {
		size += len(line) + 1
	}
	if sec.trimmed {
		size += len(sec.comment()) + 1
	}
	return size
}

func (sec *gcxSection) dropLastRow() {
	for i := len(sec.lines) - 1; i >= 0; i-- {
		if gcxIsRow(sec.lines[i]) {
			sec.rowBytes -= len(sec.lines[i]) + 1
			sec.rows--
			sec.trimmed = true
			sec.lines = append(sec.lines[:i], sec.lines[i+1:]...)
			return
		}
	}
}

// trimGCXSections drops tail rows from whichever section holds the most row
// bytes until the payload fits, leaving each section a row for as long as
// possible. The first section carries the verdict, so it never loses its last
// row; clipValues allows that row's longest values to be shortened, marked
// with "…". The result can still exceed maxBytes when headers alone do.
func trimGCXSections(payload []byte, maxBytes int, clipValues bool) []byte {
	if maxBytes <= 0 || len(payload) <= maxBytes {
		return payload
	}
	sections := parseGCXSections(string(payload))
	if len(sections) == 0 {
		return payload
	}
	size := 0
	for _, sec := range sections {
		size += sec.size()
	}
	for floor := 1; floor >= 0 && size > maxBytes; floor-- {
		for size > maxBytes {
			var largest *gcxSection
			for i, sec := range sections {
				if sec.rows <= floor || i == 0 && sec.rows <= 1 {
					continue
				}
				if largest == nil || sec.rowBytes > largest.rowBytes {
					largest = sec
				}
			}
			if largest == nil {
				break
			}
			size -= largest.size()
			largest.dropLastRow()
			size += largest.size()
		}
	}
	if clipValues && size > maxBytes {
		sections[0].clipLastRow(size - maxBytes)
	}
	var out bytes.Buffer
	for _, sec := range sections {
		out.WriteString(sec.header + wire.RowSep)
		for _, line := range sec.lines {
			out.WriteString(line + wire.RowSep)
		}
		if sec.trimmed {
			out.WriteString(sec.comment() + wire.RowSep)
		}
	}
	return out.Bytes()
}

// clipLastRow shortens the longest values of the section's remaining row to
// save at least excess bytes, where the row is long enough.
func (sec *gcxSection) clipLastRow(excess int) {
	const (
		mark    = "…"
		minimum = 24 // values this short are ids, flags and counts
	)
	row := -1
	for i, line := range sec.lines {
		if gcxIsRow(line) {
			row = i
		}
	}
	if row < 0 {
		return
	}
	before := sec.size()
	sec.trimmed, sec.clipped = true, true
	excess += sec.size() - before
	values := strings.Split(sec.lines[row], wire.FieldSep)
	for excess > 0 {
		longest := 0
		for i := range values {
			if len(values[i]) > len(values[longest]) {
				longest = i
			}
		}
		value := values[longest]
		if len(value) <= minimum+len(mark) {
			break
		}
		cut := max(minimum, len(value)-excess-len(mark))
		for cut > 0 && !utf8.RuneStart(value[cut]) {
			cut--
		}
		head := value[:cut]
		// Never split a two-byte escape sequence.
		if (len(head)-len(strings.TrimRight(head, `\`)))%2 == 1 {
			head = head[:len(head)-1]
		}
		values[longest] = head + mark
		excess -= len(value) - len(values[longest])
	}
	sec.lines[row] = strings.Join(values, wire.FieldSep)
}
