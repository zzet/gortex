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
// Only the last segment of the path counts. A name that ends in `_test` marks a
// test as well, which covers aliases such as `maybe_tokio_test`: a `use … as …`
// is not followed, and mistaking a function for a test is the cheaper error.
func RustHarnessKind(name string) string {
	last := name[strings.LastIndexByte(name, ':')+1:]
	switch last {
	case "bench":
		return "rust:bench"
	case "test", "rstest", "test_case", "googletest", "quickcheck", "proptest":
		return "rust:test"
	}
	if strings.HasSuffix(last, "_test") {
		return "rust:test"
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
