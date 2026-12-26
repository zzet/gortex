package rustparams

import (
	"strings"

	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// DeclarationHeader renders the part of a declaration item before its
// body (visibility, unsafe, name, generics, bounds, where clause) as a
// canonical token string via the same token walker parameter comparison
// uses: comments dropped, literal contents preserved, tokens separated
// by NUL. Identical declarations normalize identically regardless of
// formatting. Returns "" when the item has no body to bound the header.
func DeclarationHeader(item *sitter.Node, src []byte) string {
	if item == nil {
		return ""
	}
	body := item.ChildByFieldName("body")
	if body == nil {
		return ""
	}
	var b strings.Builder
	var uses []importUse
	for i, _nc := 0, int(item.ChildCount()); i < _nc; i++ {
		c := item.Child(i)
		if c == nil || c.Equal(body) {
			break
		}
		writeTypeTokens(&b, c, src, nil, &uses)
	}
	return b.String()
}
