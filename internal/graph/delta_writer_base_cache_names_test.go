package graph

// stackNames is stackNamesChecked for a load that does not fail, for the
// cache tests. Production loads go through stackNamesChecked, so a failed
// load keeps nothing.
func (c *BaseProjectionCache) stackNames(scopeKey string, names []string, allowEvict bool, load func([]string) map[string][]*Node) map[string][]*Node {
	out, _ := c.stackNamesChecked(scopeKey, names, allowEvict, func(missing []string) (map[string][]*Node, error) {
		return load(missing), nil
	})
	return out
}
