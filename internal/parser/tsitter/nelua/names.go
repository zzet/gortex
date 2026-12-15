package nelua

import (
	"strings"

	"github.com/zzet/gortex/internal/parser/tsitter"
)

// FunctionName returns the receiver and leaf name used by both symbol
// extraction and selective body compression. In M.A:run, M.A is the name
// field and run is a sibling. In M.A.run the field contains all three.
func FunctionName(decl *tsitter.Node, src []byte) (receiver, name string) {
	id := decl.ChildByFieldName("name")
	if id == nil || id.IsMissing() || id.HasError() || strings.Contains(id.Content(src), "#|") {
		return "", ""
	}
	for next := id.NextNamedSibling(); next != nil; next = next.NextNamedSibling() {
		if next.Type() == "comment" {
			continue
		}
		if next.Type() == "preprocess_name" {
			return "", ""
		}
		if next.Type() == "identifier" {
			return id.Content(src), next.Content(src)
		}
		break
	}
	full := id.Content(src)
	if dot := strings.LastIndexByte(full, '.'); dot > 0 {
		return strings.TrimSpace(full[:dot]), strings.TrimSpace(full[dot+1:])
	}
	return "", full
}
