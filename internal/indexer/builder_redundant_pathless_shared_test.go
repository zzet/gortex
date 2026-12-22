package indexer

// stubAdjacencyTree is two files that both return a value out of the same
// stdlib function, so the stdlib stub has out-edges (value flows) recorded in
// each of them.
func stubAdjacencyTree(edited bool) map[string]string {
	body := "\treturn fmt.Errorf(\"a\")\n"
	if edited {
		body = "\t_ = 1\n" + body
	}
	return map[string]string{
		"go.mod": "module example.com/fixture\n\ngo 1.22\n",
		"a.go":   "package fixture\n\nimport \"fmt\"\n\n// A errs.\nfunc A() error {\n" + body + "}\n",
		"b.go":   "package fixture\n\nimport \"fmt\"\n\n// B errs.\nfunc B() error {\n\treturn fmt.Errorf(\"b\")\n}\n",
	}
}
