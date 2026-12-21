package indexer

import (
	"sort"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/contracts"
)

// renderIdentity renders a registry by record identity: ID, type, role, file
// and line. The symbol of a record whose ID two files share is the registry's
// pick among them, which differs between two loads of the same graph (a
// clean index included), so it is not part of the identity.
func renderIdentity(list []contracts.Contract) string {
	lines := make([]string, 0, len(list))
	for _, c := range list {
		lines = append(lines, strings.Join([]string{c.ID, string(c.Type), string(c.Role), c.FilePath, strconv.Itoa(c.Line)}, "|"))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}
