package graph

import (
	"slices"
	"strconv"
	"strings"
)

const (
	// MetaArgPosition is the position of the argument an arg_of edge stands for.
	MetaArgPosition = "arg_position"
	// MetaArgPositions lists every position, ascending and separated by commas,
	// at which one call takes the same value. An edge has it only when there is
	// more than one. Each edge the dataflow pass derives from it keeps the list,
	// so any of them can lead back to all the parameters.
	MetaArgPositions = "arg_positions"
	// MetaArgSharedLine marks an arg_of edge of a method call whose line has
	// another call of that name on a different receiver. The line alone does not
	// say which of them takes the value.
	MetaArgSharedLine = "arg_shared_line"
)

// AddArgPosition records that the value of an arg_of edge is passed at position too.
func AddArgPosition(e *Edge, position int) {
	positions := ArgPositions(e)
	if slices.Contains(positions, position) {
		return
	}
	positions = append(positions, position)
	slices.Sort(positions)
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	e.Meta[MetaArgPosition] = positions[0]
	if len(positions) > 1 {
		parts := make([]string, len(positions))
		for i, p := range positions {
			parts[i] = strconv.Itoa(p)
		}
		e.Meta[MetaArgPositions] = strings.Join(parts, ",")
	}
}

// ArgPositions returns the positions an arg_of edge stands for, ascending, or
// nil when it records none.
func ArgPositions(e *Edge) []int {
	if e == nil || e.Meta == nil {
		return nil
	}
	if list, _ := e.Meta[MetaArgPositions].(string); list != "" {
		var positions []int
		for part := range strings.SplitSeq(list, ",") {
			if p, err := strconv.Atoi(part); err == nil {
				positions = append(positions, p)
			}
		}
		return positions
	}
	// The metadata roundtrip can yield int or float64 depending on origin
	// (extractor vs JSON deserialisation), so accept both.
	switch p := e.Meta[MetaArgPosition].(type) {
	case int:
		return []int{p}
	case int64:
		return []int{int(p)}
	case float64:
		return []int{int(p)}
	}
	return nil
}
