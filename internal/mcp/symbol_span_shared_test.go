package mcp

// repeatedFragmentSource has the same body in two functions, so a fragment
// matched against the wrong range edits the wrong function.
const repeatedFragmentSource = "package sample\n\nfunc first() error {\n\treturn nil\n}\n\n// second documents itself.\nfunc second() error {\n\treturn nil\n}\n"
