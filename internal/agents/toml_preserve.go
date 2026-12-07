package agents

import (
	"bytes"
	"fmt"
	"reflect"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

// TOML table headers and assignments carry a file-level namespace and,
// when present, an immediate child. This is enough to keep neighboring
// servers, feature settings and hook trust tables out of a rewrite.
type tomlRegion struct {
	root, child string
	nested      bool
}

type tomlStatement struct {
	region, table tomlRegion
	start, end    int
	header        bool
	inTable       bool
}

func preserveTOML(source, encoded []byte) ([]byte, error) {
	var before, after map[string]any
	if err := toml.Unmarshal(source, &before); err != nil {
		return nil, err
	}
	if err := toml.Unmarshal(encoded, &after); err != nil {
		return nil, err
	}
	oldStatements, err := tomlStatements(source)
	if err != nil {
		return nil, err
	}
	newStatements, err := tomlStatements(encoded)
	if err != nil {
		return nil, err
	}
	regions := changedTOMLRegions(before, after, oldStatements, newStatements)
	if len(regions) == 0 {
		return source, nil
	}

	// An existing declaration may constrain whether its child can be
	// emitted as a separate table. If so, replace the changed namespace.
	for _, edits := range []map[tomlRegion]bool{regions, tomlRootRegions(regions)} {
		rewritten := spliceTOML(source, encoded, oldStatements, newStatements, edits)
		var parsed map[string]any
		if toml.Unmarshal(rewritten, &parsed) == nil && equalTOMLValue(parsed, after) {
			return rewritten, nil
		}
	}
	return nil, fmt.Errorf("could not preserve TOML settings around the requested change")
}

func changedTOMLRegions(before, after map[string]any, original, generated []tomlStatement) map[tomlRegion]bool {
	regions := map[tomlRegion]bool{}
	for key, old := range before {
		if next, exists := after[key]; !exists || !equalTOMLValue(old, next) {
			regions[tomlRegion{root: key}] = true
		}
	}
	for key := range after {
		if _, exists := before[key]; !exists {
			regions[tomlRegion{root: key}] = true
		}
	}

	for root := range tomlRootRegions(regions) {
		old, wasTable := before[root.root].(map[string]any)
		next, isTable := after[root.root].(map[string]any)
		if !wasTable || !isTable || len(next) == 0 {
			continue
		}
		children := map[tomlRegion]bool{}
		for key, oldValue := range old {
			if nextValue, exists := next[key]; !exists || !equalTOMLValue(oldValue, nextValue) {
				children[tomlRegion{root: root.root, child: key, nested: true}] = true
			}
		}
		for key := range next {
			if _, exists := old[key]; !exists {
				children[tomlRegion{root: root.root, child: key, nested: true}] = true
			}
		}
		if canSpliceTOMLChildren(root, children, original, generated) {
			delete(regions, root)
			for child := range children {
				regions[child] = true
			}
		}
	}
	return regions
}

func canSpliceTOMLChildren(root tomlRegion, children map[tomlRegion]bool, original, generated []tomlStatement) bool {
	for _, stmt := range original {
		if stmt.region == root && !stmt.header {
			// A root-level inline table is a single assignment.
			return false
		}
	}
	for _, stmt := range generated {
		if children[stmt.region] && !stmt.header && stmt.inTable && stmt.table == root {
			// Appending this assignment would require reopening its parent.
			return false
		}
	}
	return true
}

func equalTOMLValue(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	// NaN is a valid TOML value and does not compare equal to itself.
	left, lerr := toml.Marshal(map[string]any{"value": a})
	right, rerr := toml.Marshal(map[string]any{"value": b})
	return lerr == nil && rerr == nil && bytes.Equal(left, right)
}

func tomlRootRegions(regions map[tomlRegion]bool) map[tomlRegion]bool {
	roots := make(map[tomlRegion]bool, len(regions))
	for region := range regions {
		roots[tomlRegion{root: region.root}] = true
	}
	return roots
}

func spliceTOML(source, encoded []byte, original, generated []tomlStatement, edits map[tomlRegion]bool) []byte {
	selected := func(stmt tomlStatement) bool {
		return edits[stmt.region] || edits[tomlRegion{root: stmt.region.root}]
	}
	var assignments, tables []byte
	for _, stmt := range generated {
		if !selected(stmt) {
			continue
		}
		part := encoded[stmt.start:stmt.end]
		if stmt.inTable {
			tables = append(tables, part...)
		} else {
			assignments = append(assignments, part...)
		}
	}
	lineEnd := []byte("\n")
	if n := bytes.Count(source, lineEnd); n > 0 && n == bytes.Count(source, []byte("\r\n")) {
		lineEnd = []byte("\r\n")
		assignments = bytes.ReplaceAll(assignments, []byte("\n"), lineEnd)
		tables = bytes.ReplaceAll(tables, []byte("\n"), lineEnd)
	}
	appendStatements := func(out, statements []byte) []byte {
		if len(statements) == 0 {
			return out
		}
		if len(out) > 0 && out[len(out)-1] != '\n' {
			out = append(out, lineEnd...)
		}
		return append(out, statements...)
	}

	out := make([]byte, 0, len(source)+len(assignments)+len(tables))
	offset := 0
	for _, stmt := range original {
		out = append(out, source[offset:stmt.start]...)
		if stmt.header && len(assignments) > 0 {
			out = appendStatements(out, assignments)
			assignments = nil
		}
		if !selected(stmt) {
			out = append(out, source[stmt.start:stmt.end]...)
		}
		offset = stmt.end
	}
	out = append(out, source[offset:]...)
	out = appendStatements(out, assignments)
	return appendStatements(out, tables)
}

func tomlStatements(data []byte) ([]tomlStatement, error) {
	var p unstable.Parser
	const bom = "\xef\xbb\xbf"
	input := bytes.TrimPrefix(data, []byte(bom))
	p.Reset(input)
	base := len(data) - len(input)
	var statements []tomlStatement
	var table tomlRegion
	inTable := false
	for p.NextExpression() {
		node := p.Expression()
		keys := node.Key()
		keys.Next()
		first := keys.Node()
		header := node.Kind == unstable.Table || node.Kind == unstable.ArrayTable
		region := tomlRegion{root: string(first.Data)}
		if keys.Next() {
			region.child, region.nested = string(keys.Node().Data), true
		}
		start, end := int(node.Raw.Offset), int(node.Raw.Offset+node.Raw.Length)
		if header {
			start, end = int(first.Raw.Offset), int(first.Raw.Offset+first.Raw.Length)
			table, inTable = region, true
		} else if inTable {
			region = table
			if !region.nested {
				region.child, region.nested = string(first.Data), true
			}
		}
		start = bytes.LastIndexByte(input[:start], '\n') + 1
		if n := bytes.IndexByte(input[end:], '\n'); n >= 0 {
			end += n + 1
		} else {
			end = len(input)
		}
		statements = append(statements, tomlStatement{
			region: region, table: table, start: base + start, end: base + end, header: header, inTable: inTable,
		})
	}
	return statements, p.Error()
}
