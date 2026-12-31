//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The type analysis confirms the call of a line that names the type. The
// resolver can bind another receiver's call of the same name to the same
// method by name (`annotation.hashCode()` beside
// `AnnotationUtils.hashCode(annotation)`, the local typed by a namesake in the
// next method, and another hashCode in the repository): the confirmed row must still carry the static call's
// receiver, or a later save binds it again by the other one's type. It keeps
// that through a save of the callee, the deletion and restore of a file the
// callee uses, and a comment-only save of the caller, with the static call
// first on the line or second; the instance call's row keeps its own receiver.
func TestOpenMemberCallsTypeAnalysisConfirmsTheCallOfItsReceiver(t *testing.T) {
	for name, line := range map[string]string{
		"instance call first": "assertEquals(annotation.hashCode(), AnnotationUtils.hashCode(annotation));",
		"static call first":   "assertEquals(AnnotationUtils.hashCode(annotation), annotation.hashCode());",
	} {
		t.Run(name, func(t *testing.T) { openMemberCallsTypeAnalysisCase(t, line) })
	}
}

func openMemberCallsTypeAnalysisCase(t *testing.T, line string) {
	const p = "src/org/x/"
	const strings = "package org.x;\n\npublic class StringUtils {\n    public static boolean isEmpty(String s) { return s == null; }\n}\n"
	const callee = "package org.x;\n\nimport java.lang.annotation.Annotation;\n\npublic class AnnotationUtils {\n    public static int hashCode(Annotation a) {\n        return StringUtils.isEmpty(\"x\") ? 0 : 1;\n    }\n}\n"
	test := "package org.x;\n\npublic class AnnotationUtilsTest {\n" +
		"    public @interface FunctionAnnotation {\n    }\n\n    public @interface ThrowingSupplierAnnotation {\n        String value() default \"m\";\n    }\n\n" +
		"    void t() {\n        final FunctionAnnotation annotation = AnnotationUtilsTest.class.getAnnotation(FunctionAnnotation.class);\n" +
		"        " + line + "\n    }\n\n" +
		"    void u() {\n        final ThrowingSupplierAnnotation annotation = AnnotationUtilsTest.class.getAnnotation(ThrowingSupplierAnnotation.class);\n" +
		"        assertEquals(\"m\", annotation.value());\n    }\n\n" +
		"    static void assertEquals(Object a, Object b) {}\n}\n"
	files := map[string]string{
		p + "StringUtils.java":         strings,
		p + "AnnotationUtils.java":     callee,
		p + "ArrayUtilsTest.java":      "package org.x;\n\npublic class ArrayUtilsTest {\n    void contains() {\n        class Local {\n            @Override\n            public int hashCode() {\n                return 0;\n            }\n        }\n    }\n}\n",
		p + "AnnotationUtilsTest.java": test,
	}
	dir := t.TempDir()
	for rel, body := range files {
		writeFileMk(t, filepath.Join(dir, rel), body)
	}
	idx := typedIndex(t, dir)
	const caller, target = p + "AnnotationUtilsTest.java::AnnotationUtilsTest.t", p + "AnnotationUtils.java::AnnotationUtils.hashCode"
	check := func(step string) {
		t.Helper()
		var link *graph.Edge
		for _, e := range idx.graph.GetOutEdges(caller) {
			if e.Kind != graph.EdgeCalls || e.Line != 13 {
				continue
			}
			if e.To == target {
				link = e
			} else if graph.IsUnresolvedTarget(e.To) {
				require.Nil(t, e.Meta["receiver_name"], "%s: the instance call's row keeps its own receiver", step)
				require.NotNil(t, e.Meta["receiver_type"], "%s: the instance call's row keeps its own receiver", step)
			}
		}
		require.NotNil(t, link, "%s: the call to AnnotationUtils.hashCode is linked", step)
		require.Equal(t, graph.OriginASTResolved, link.Origin, "%s: and confirmed", step)
		require.Equal(t, "AnnotationUtils", link.Meta["receiver_name"], "%s: by its own receiver", step)
		require.Nil(t, link.Meta["receiver_type"], "%s: not the instance call's", step)
	}
	save := func(rel string) {
		_, err := idx.IncrementalReindexPaths(dir, []string{rel})
		require.NoError(t, err)
	}
	check("index")
	writeFileMk(t, filepath.Join(dir, p+"AnnotationUtils.java"), callee+"// saved\n")
	save(p + "AnnotationUtils.java")
	check("callee saved")
	require.NoError(t, os.Remove(filepath.Join(dir, p+"StringUtils.java")))
	save(p + "StringUtils.java")
	check("used file deleted")
	writeFileMk(t, filepath.Join(dir, p+"StringUtils.java"), strings)
	save(p + "StringUtils.java")
	check("used file restored")
	writeFileMk(t, filepath.Join(dir, p+"AnnotationUtilsTest.java"), test+"// saved\n")
	save(p + "AnnotationUtilsTest.java")
	check("caller saved")
}
