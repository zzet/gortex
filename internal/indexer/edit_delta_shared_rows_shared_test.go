package indexer

const sharedRowsModule = "example.com/shared"

func sharedRowsTree() map[string]string {
	return map[string]string{
		"go.mod": "module " + sharedRowsModule + "\n\ngo 1.22\n",
		"a/a.go": `package a

import "errors"

func A() error {
	return errors.New("boom")
}

func Size(xs []int) int {
	return len(xs)
}
`,
		"b/b.go": `package b

import "errors"

func B() error {
	return errors.New("boom")
}
`,
		"c/c.go": `package c

func C() int {
	return 3
}
`,
	}
}
