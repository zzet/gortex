package tsitter

// Direct C navigation for the hot child-access path.
//
// go-tree-sitter's Node navigation (Child / NamedChild / Parent, the cursor,
// even the []Node value-slice helpers) funnels through newNode, which
// heap-allocates a *ts.Node for every visited node. Profiling a large index
// put that at ~43% of all bytes allocated — 95% of it NamedChild + Child +
// Parent in the extractor child loops — and the resulting GC churn dominated
// CPU under a memory cap.
//
// The tree-sitter C API returns nodes BY VALUE (TSNode is a 32-byte struct).
// We call those C functions directly and drop the returned value straight
// into the pooled Node arena, so a child visit costs one bump-allocated
// wrapper and zero heap garbage.
//
// The functions are declared here rather than pulled from <tree_sitter/api.h>
// so this file needs no -I path into the go-tree-sitter module cache (which
// is version- and machine-specific). The symbols themselves are defined in
// the tree-sitter C library that go-tree-sitter already compiles and links
// into the binary; C has no name mangling, so a local prototype with the
// identical ABI resolves to them at link time.

/*
#include <stdint.h>

// Mirror of tree-sitter's TSNode (include/tree_sitter/api.h): a 4-word
// context plus two opaque pointers. Layout must match exactly — it is
// reinterpreted from ts.Node, whose sole field is this struct.
typedef struct { uint32_t context[4]; const void *id; const void *tree; } GxTSNode;

// Mirror of TSTreeCursor — reinterpreted from *ts.TreeCursor (whose sole
// field is this struct) so the cursor's current node can be read by value.
typedef struct { const void *tree; const void *id; uint32_t context[3]; } GxTSTreeCursor;

extern GxTSNode ts_node_child(GxTSNode, uint32_t);
extern GxTSNode ts_node_named_child(GxTSNode, uint32_t);
extern GxTSNode ts_node_parent(GxTSNode);
extern GxTSNode ts_node_next_sibling(GxTSNode);
extern GxTSNode ts_node_prev_sibling(GxTSNode);
extern GxTSNode ts_node_next_named_sibling(GxTSNode);
extern GxTSNode ts_node_prev_named_sibling(GxTSNode);
extern GxTSNode ts_node_child_by_field_name(GxTSNode, const char *, uint32_t);
extern GxTSNode ts_tree_cursor_current_node(const GxTSTreeCursor *);
extern _Bool ts_tree_cursor_goto_first_child(GxTSTreeCursor *);
extern _Bool ts_tree_cursor_goto_next_sibling(GxTSTreeCursor *);
extern _Bool ts_tree_cursor_goto_parent(GxTSTreeCursor *);
extern _Bool ts_node_is_named(GxTSNode);
extern uint16_t ts_node_symbol(GxTSNode);

typedef struct { GxTSNode node; uint32_t depth; uint16_t kind; } GxNamedNode;

#define GX_WALK_DONE UINT32_MAX

// gx_next_named copies the next named nodes of a walk in source order, a node
// before its children, and returns how many. *depth is the depth below the node
// the cursor was made for; it becomes GX_WALK_DONE with the last block. Like a
// walk over ts_node_named_child, this one does not look below unnamed nodes.
static uint32_t gx_next_named(GxTSTreeCursor *cursor, uint32_t *depth, GxNamedNode *out, uint32_t cap) {
	uint32_t n = 0;
	while (n < cap) {
		GxTSNode node = ts_tree_cursor_current_node(cursor);
		_Bool named = ts_node_is_named(node);
		if (named) {
			out[n].node = node;
			out[n].depth = *depth;
			out[n].kind = ts_node_symbol(node);
			n++;
			if (ts_tree_cursor_goto_first_child(cursor)) {
				(*depth)++;
				continue;
			}
		}
		while (!ts_tree_cursor_goto_next_sibling(cursor)) {
			if (*depth == 0 || !ts_tree_cursor_goto_parent(cursor)) {
				*depth = GX_WALK_DONE;
				return n;
			}
			(*depth)--;
		}
	}
	return n;
}
*/
import "C"

import (
	"unsafe"

	ts "github.com/tree-sitter/go-tree-sitter"
)

// init fails fast if a tree-sitter upgrade ever changes the TSNode layout
// out from under the reinterpret casts below, rather than silently corrupting
// navigated nodes at runtime.
func init() {
	if unsafe.Sizeof(ts.Node{}) != unsafe.Sizeof(C.GxTSNode{}) {
		panic("tsitter: ts.Node and TSNode size mismatch — tree-sitter ABI changed, update node_cnav.go")
	}
	if unsafe.Sizeof(ts.TreeCursor{}) != unsafe.Sizeof(C.GxTSTreeCursor{}) {
		panic("tsitter: ts.TreeCursor and TSTreeCursor size mismatch — tree-sitter ABI changed, update node_cnav.go")
	}
}

// asC reinterprets an upstream ts.Node as the locally-declared C node. ts.Node
// is `struct { _inner C.TSNode }`, so its bytes are exactly a TSNode and the
// two share an identical ABI layout.
func asC(n ts.Node) C.GxTSNode { return *(*C.GxTSNode)(unsafe.Pointer(&n)) }

// asGo reinterprets a C node back into an upstream ts.Node value.
func asGo(c C.GxTSNode) ts.Node { return *(*ts.Node)(unsafe.Pointer(&c)) }

// childDirect returns parent's i-th child as a value, with no heap
// allocation. ok is false for a null child (index past the end).
func childDirect(parent ts.Node, i int) (ts.Node, bool) {
	c := C.ts_node_child(asC(parent), C.uint32_t(i))
	if c.id == nil {
		return ts.Node{}, false
	}
	return asGo(c), true
}

// namedChildDirect is childDirect over named children only.
func namedChildDirect(parent ts.Node, i int) (ts.Node, bool) {
	c := C.ts_node_named_child(asC(parent), C.uint32_t(i))
	if c.id == nil {
		return ts.Node{}, false
	}
	return asGo(c), true
}

// parentDirect returns n's parent as a value. ok is false at the root.
func parentDirect(n ts.Node) (ts.Node, bool) {
	c := C.ts_node_parent(asC(n))
	if c.id == nil {
		return ts.Node{}, false
	}
	return asGo(c), true
}

func nextSiblingDirect(n ts.Node) (ts.Node, bool) {
	c := C.ts_node_next_sibling(asC(n))
	if c.id == nil {
		return ts.Node{}, false
	}
	return asGo(c), true
}

func prevSiblingDirect(n ts.Node) (ts.Node, bool) {
	c := C.ts_node_prev_sibling(asC(n))
	if c.id == nil {
		return ts.Node{}, false
	}
	return asGo(c), true
}

func nextNamedSiblingDirect(n ts.Node) (ts.Node, bool) {
	c := C.ts_node_next_named_sibling(asC(n))
	if c.id == nil {
		return ts.Node{}, false
	}
	return asGo(c), true
}

func prevNamedSiblingDirect(n ts.Node) (ts.Node, bool) {
	c := C.ts_node_prev_named_sibling(asC(n))
	if c.id == nil {
		return ts.Node{}, false
	}
	return asGo(c), true
}

// cursorCurrentNode returns a tree cursor's current node by value, avoiding
// TreeCursor.Node's per-step heap *Node. The cursor walk itself (GotoFirstChild
// / GotoNextSibling) stays O(total children); only the node read is changed.
func cursorCurrentNode(cursor *ts.TreeCursor) ts.Node {
	return asGo(C.ts_tree_cursor_current_node((*C.GxTSTreeCursor)(unsafe.Pointer(cursor))))
}

// startOf and startPointOf read where a node starts. A TSNode carries it in its
// first three context words, which is all that ts_node_start_byte and
// ts_node_start_point return.
func startOf(n *ts.Node) uint32 {
	return uint32((*C.GxTSNode)(unsafe.Pointer(n)).context[0])
}

func startPointOf(n *ts.Node) Point {
	c := &(*C.GxTSNode)(unsafe.Pointer(n)).context
	return Point{Row: uint32(c[1]), Column: uint32(c[2])}
}

// namedNodes calls add for the node root and its named descendants in source
// order, with the depth of each below root and the id of its kind.
func namedNodes(root ts.Node, add func(n ts.Node, depth int, kind uint16)) {
	cursor := root.Walk()
	defer cursor.Close()
	var block [256]C.GxNamedNode
	for depth := C.uint32_t(0); depth != C.GX_WALK_DONE; {
		n := C.gx_next_named((*C.GxTSTreeCursor)(unsafe.Pointer(cursor)), &depth, &block[0], C.uint32_t(len(block)))
		for i := range block[:n] {
			add(asGo(block[i].node), int(block[i].depth), uint16(block[i].kind))
		}
	}
}

// childByFieldNameDirect returns parent's child for a grammar field name. The
// name's bytes are passed to C by pointer+length (ts_node_child_by_field_name
// does not require NUL termination and reads them only for the duration of the
// call), so no C string is allocated. ok is false when no such field exists.
func childByFieldNameDirect(parent ts.Node, name string) (ts.Node, bool) {
	if name == "" {
		return ts.Node{}, false
	}
	c := C.ts_node_child_by_field_name(
		asC(parent),
		(*C.char)(unsafe.Pointer(unsafe.StringData(name))),
		C.uint32_t(len(name)),
	)
	if c.id == nil {
		return ts.Node{}, false
	}
	return asGo(c), true
}
