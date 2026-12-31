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

// A static call shares its line with instance calls of the same name, one of
// them on a library type, nested in its argument (`ExceptionUtils.getCause(
// cause.getCause().getCause())` beside `cause.getCause()`). The two open
// calls share a row: the type analysis links the static call on a row of its
// own, and the library call keeps the open row, in either argument order, in
// the index and after a save of the caller or the callee.
func TestOpenMemberCallsTypeAnalysisLinksTheStaticCallBesideNestedCalls(t *testing.T) {
	for name, line := range map[string]string{
		"instance call first": "assertSame(cause.getCause(), ExceptionUtils.getCause(cause.getCause().getCause()));",
		"static call first":   "assertSame(ExceptionUtils.getCause(cause.getCause().getCause()), cause.getCause());",
	} {
		t.Run(name, func(t *testing.T) { openMemberCallsNestedStaticCase(t, line) })
	}
}

func openMemberCallsNestedStaticCase(t *testing.T, line string) {
	const p = "src/org/x/"
	const callee = "package org.x;\n\npublic class ExceptionUtils {\n    public static Throwable getCause(final Throwable throwable) {\n        return null;\n    }\n\n    public static Throwable getCause(final Throwable throwable, String[] methodNames) {\n        return null;\n    }\n}\n"
	test := "package org.x;\n\npublic class ExceptionUtilsTest {\n" +
		"    private static final class NestableException extends Exception {\n        @Override\n        public synchronized Throwable getCause() {\n            return null;\n        }\n    }\n\n" +
		"    private static final class ExceptionWithCause extends Exception {\n        @Override\n        public synchronized Throwable getCause() {\n            return null;\n        }\n    }\n\n" +
		"    private ExceptionWithCause cause;\n\n" +
		"    void t() {\n        " + line + "\n    }\n\n" +
		"    static void assertSame(Object a, Object b) {}\n}\n"
	dir := t.TempDir()
	writeFileMk(t, filepath.Join(dir, p+"ExceptionUtils.java"), callee)
	writeFileMk(t, filepath.Join(dir, p+"ExceptionUtilsTest.java"), test)
	idx := typedIndex(t, dir)
	const caller = p + "ExceptionUtilsTest.java::ExceptionUtilsTest.t"
	check := func(step string) {
		t.Helper()
		var static, instance, open *graph.Edge
		for _, e := range idx.graph.GetOutEdges(caller) {
			if e.Kind != graph.EdgeCalls || e.Line != 21 {
				continue
			}
			switch {
			case e.To == p+"ExceptionUtils.java::ExceptionUtils.getCause":
				static = e
			case e.To == p+"ExceptionUtilsTest.java::ExceptionWithCause.getCause":
				instance = e
			case graph.IsUnresolvedTarget(e.To):
				open = e
			}
		}
		require.NotNil(t, static, "%s: the static call is linked", step)
		require.Equal(t, "ExceptionUtils", static.Meta["receiver_name"], "%s: by its own receiver", step)
		require.Nil(t, static.Meta["receiver_type"], "%s: not another call's", step)
		require.NotNil(t, instance, "%s: the typed instance call is linked", step)
		require.NotNil(t, open, "%s: the library call stays open", step)
		require.Equal(t, "Throwable", open.Meta["receiver_type"], "%s: on its own row", step)
		require.Nil(t, graph.CoReceivers(open), "%s: with no other call left on it", step)
	}
	save := func(rel, body string) {
		writeFileMk(t, filepath.Join(dir, rel), body+"// saved\n")
		_, err := idx.IncrementalReindexPaths(dir, []string{rel})
		require.NoError(t, err)
	}
	check("index")
	save(p+"ExceptionUtilsTest.java", test)
	check("caller saved")
	save(p+"ExceptionUtils.java", callee)
	check("callee saved")
}

// Static calls of two classes on one line, one class deleted
// (`Causes.getCause(…)` beside `ExceptionUtils.getCause(…)`): the other class's
// call keeps its link, as in a fresh index, and the deleted class's call is
// left open on no other call's link.
func TestOpenMemberCallsKeepTheOtherStaticLinkWhenOneClassIsDeleted(t *testing.T) {
	for name, line := range map[string]string{
		"nested":  "assertSame(Causes.getCause(cause.getCause().getCause()), ExceptionUtils.getCause(cause.getCause().getCause()));",
		"in turn": "assertSame(cause.getCause().getCause(), Causes.getCause(th), ExceptionUtils.getCause(th));",
	} {
		t.Run(name, func(t *testing.T) { openMemberCallsDeletedClassCase(t, line) })
	}
}

func openMemberCallsDeletedClassCase(t *testing.T, line string) {
	const p = "src/org/x/"
	const callee = "package org.x;\n\npublic class ExceptionUtils {\n    public static Throwable getCause(final Throwable throwable) {\n        return null;\n    }\n}\n"
	const causes = "package org.x;\n\npublic class Causes {\n    public static Throwable getCause(final Throwable throwable) {\n        return null;\n    }\n}\n"
	test := "package org.x;\n\npublic class ExceptionUtilsTest {\n" +
		"    private static final class NestableException extends Exception {\n        @Override\n        public synchronized Throwable getCause() {\n            return null;\n        }\n    }\n\n" +
		"    private static final class ExceptionWithCause extends Exception {\n        @Override\n        public synchronized Throwable getCause() {\n            return null;\n        }\n    }\n\n" +
		"    private ExceptionWithCause cause;\n\n" +
		"    void t(Throwable th) {\n        " + line + "\n    }\n\n" +
		"    static void assertSame(Object a, Object b) {}\n    static void assertSame(Object a, Object b, Object c) {}\n}\n"
	dir := t.TempDir()
	writeFileMk(t, filepath.Join(dir, p+"ExceptionUtils.java"), callee)
	writeFileMk(t, filepath.Join(dir, p+"Causes.java"), causes)
	writeFileMk(t, filepath.Join(dir, p+"ExceptionUtilsTest.java"), test)
	idx := typedIndex(t, dir)
	const caller = p + "ExceptionUtilsTest.java::ExceptionUtilsTest.t"
	save := func(rel string) {
		_, err := idx.IncrementalReindexPaths(dir, []string{rel})
		require.NoError(t, err)
	}
	writeFileMk(t, filepath.Join(dir, p+"ExceptionUtilsTest.java"), test+"// saved\n")
	save(p + "ExceptionUtilsTest.java")
	writeFileMk(t, filepath.Join(dir, p+"ExceptionUtils.java"), callee+"// saved\n")
	save(p + "ExceptionUtils.java")
	require.NoError(t, os.Remove(filepath.Join(dir, p+"ExceptionUtils.java")))
	save(p + "ExceptionUtils.java")
	var causesLink *graph.Edge
	for _, e := range idx.graph.GetOutEdges(caller) {
		if e.Kind != graph.EdgeCalls || e.Line != 21 {
			continue
		}
		if e.To == p+"Causes.java::Causes.getCause" {
			causesLink = e
		} else if !graph.IsUnresolvedTarget(e.To) {
			require.NotEqual(t, "ExceptionUtils", e.Meta["receiver_name"], "the deleted class's call takes no link: %s", e.To)
		}
	}
	require.NotNil(t, causesLink, "the call of the class still there keeps its link")
	require.Equal(t, "Causes", causesLink.Meta["receiver_name"], "on its own receiver")
}
