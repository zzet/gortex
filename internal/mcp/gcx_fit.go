package mcp

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	wire "github.com/gortexhq/gcx-go"
)

const (
	gcxTruncationComment = "# truncated_by_budget=true original_rows=%d kept_rows=%d"
	gcxClippedMark       = " clipped_values=true"
)

// gcxProseColumns are the only columns clipping may shorten. Ids, paths,
// signatures, joined lists and embedded JSON stop working when cut.
var gcxProseColumns = map[string]bool{
	"summary": true, "warning": true, "note": true, "risk_upgrade": true,
	"zero_impact_warning": true, "message": true, "description": true,
	"critique_reason": true, "attribution_note": true,
}

// gcxSection is one header with its lines, rows and comments in order.
type gcxSection struct {
	header   string
	lines    []string
	rows     int // rows still present
	rowBytes int
	bytes    int // header and lines, without the truncation comment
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
			sections = append(sections, &gcxSection{header: line, bytes: len(line) + 1})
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
			sec.clipped = sec.clipped || strings.HasSuffix(line, gcxClippedMark)
			sec.original += original - kept
			continue
		}
		sec.lines = append(sec.lines, line)
		sec.bytes += len(line) + 1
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
		comment += gcxClippedMark
	}
	return comment
}

func (sec *gcxSection) size() int {
	if sec.trimmed {
		return sec.bytes + len(sec.comment()) + 1
	}
	return sec.bytes
}

func (sec *gcxSection) dropLastRow() {
	for i := len(sec.lines) - 1; i >= 0; i-- {
		if gcxIsRow(sec.lines[i]) {
			sec.rowBytes -= len(sec.lines[i]) + 1
			sec.bytes -= len(sec.lines[i]) + 1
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
// row; clipValues allows that row's prose columns to be shortened, marked with
// "…". An impact header's paging fields follow the entry rows that are left.
// The result can still exceed maxBytes, when the headers and that row do.
func trimGCXSections(payload []byte, maxBytes int, clipValues bool) []byte {
	if maxBytes <= 0 || len(payload) <= maxBytes {
		return payload
	}
	sections := parseGCXSections(string(payload))
	if len(sections) == 0 {
		return payload
	}
	syncPaging := trackImpactPaging(sections)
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
	syncPaging()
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

// trackImpactPaging gives an impact summary header the paging fields it needs
// once entry rows are cut, so their size is counted before trimming. The
// returned func then sets them from the rows left, or restores the header when
// no entry row was cut.
func trackImpactPaging(sections []*gcxSection) func() {
	const summaryTag, entriesTag = "tool=explain_change_impact.summary ", "tool=explain_change_impact.entries "
	var entries *gcxSection
	for _, sec := range sections[1:] {
		if strings.HasPrefix(sec.header, wire.Tag+" "+entriesTag) {
			entries = sec
		}
	}
	summary := sections[0]
	if entries == nil || entries.rows == 0 || !strings.HasPrefix(summary.header, wire.Tag+" "+summaryTag) {
		return func() {}
	}
	setHeader := func(header string) {
		summary.bytes += len(header) - len(summary.header)
		summary.header = header
	}
	original, before := summary.header, entries.rows
	header := original
	if _, paged := gcxHeaderToken(header, "by_depth_offset"); !paged {
		header += " by_depth_offset=0"
	}
	header = setGCXHeaderToken(header, "by_depth_truncated", "true")
	setHeader(setGCXHeaderToken(header, "by_depth_returned", strconv.Itoa(before)))
	return func() {
		if entries.rows == before {
			setHeader(original)
			return
		}
		setHeader(setGCXHeaderToken(summary.header, "by_depth_returned", strconv.Itoa(entries.rows)))
	}
}

func gcxHeaderToken(header, key string) (string, bool) {
	for token := range strings.SplitSeq(header, " ") {
		if value, ok := strings.CutPrefix(token, key+"="); ok {
			return value, true
		}
	}
	return "", false
}

func setGCXHeaderToken(header, key, value string) string {
	tokens := strings.Split(header, " ")
	for i, token := range tokens {
		if strings.HasPrefix(token, key+"=") {
			tokens[i] = key + "=" + value
			return strings.Join(tokens, " ")
		}
	}
	return header + " " + key + "=" + value
}

// clipLastRow shortens the prose columns of the section's remaining row,
// longest first, to save at least excess bytes. When they cannot save that
// much the row is left whole: the reply is refused either way.
func (sec *gcxSection) clipLastRow(excess int) {
	const (
		mark    = "…"
		minimum = 24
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
	unclipped := *sec
	before := sec.size()
	sec.trimmed, sec.clipped = true, true
	excess += sec.size() - before
	names, _ := gcxHeaderToken(sec.header, "fields")
	columns := strings.Split(names, ",")
	values := strings.Split(sec.lines[row], wire.FieldSep)
	for excess > 0 {
		longest := -1
		for i := range values {
			if i < len(columns) && gcxProseColumns[columns[i]] && (longest < 0 || len(values[i]) > len(values[longest])) {
				longest = i
			}
		}
		if longest < 0 || len(values[longest]) <= minimum+len(mark) {
			*sec = unclipped
			return
		}
		value := values[longest]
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
	line := strings.Join(values, wire.FieldSep)
	sec.bytes += len(line) - len(sec.lines[row])
	sec.lines[row] = line
}
