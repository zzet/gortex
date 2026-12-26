package graph

import "strings"

// RustAnnotationName accepts both extractor IDs and repository-prefixed IDs.
func RustAnnotationName(id string) string {
	name, ok := strings.CutPrefix(id[strings.LastIndexByte(id, '/')+1:], "annotation::rust::")
	if !ok {
		return ""
	}
	return name
}

// RustHarnessKind is the shared attribute rule for test discovery and
// reachability. Attribute arguments are separate from the path on the edge.
func RustHarnessKind(name string) string {
	switch name {
	case "bench":
		return "rust:bench"
	case "test", "rstest", "test_case", "googletest", "wasm_bindgen_test", "quickcheck", "proptest":
		return "rust:test"
	}
	if strings.HasSuffix(name, "::test") || strings.HasSuffix(name, "::quickcheck") || strings.HasSuffix(name, "::proptest") {
		return "rust:test"
	}
	if strings.HasSuffix(name, "::bench") {
		return "rust:bench"
	}
	return ""
}

func rustHarnessCandidate(n *Node) bool {
	return n.Language == "rust" && (n.Kind == KindFunction || n.Kind == KindMethod)
}

// HasRustHarnessAttribute recognizes direct evidence even in an older
// index or overlay without an entry-point stamp. The broader is_test flag
// includes every helper in a test file and cannot establish a harness root.
func HasRustHarnessAttribute(out []*Edge) bool {
	for _, e := range out {
		if e.Kind == EdgeAnnotated && RustHarnessKind(RustAnnotationName(e.To)) != "" {
			return true
		}
	}
	return false
}
