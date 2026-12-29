//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// Every method here has a name that only one type declares, so a call of a
// library type that says nothing about its type used to get a link to it
// (#2856). A save must leave the links a new index makes.
func TestJavaCallsOfOutsideTypesStayOpen(t *testing.T) {
	root := t.TempDir()
	method := func(name, params, call string) string {
		return "    void " + name + "(" + params + ") {\n        " + call + "\n    }\n"
	}
	files := map[string]string{
		"own/Nums.java": "package own;\n\npublic class Nums {\n    public static int max(int a, int b) { return a; }\n" +
			"    public static Nums create(String s) { return null; }\n    public boolean isAssignableFrom(Class<?> c) { return true; }\n" +
			"    public static void fail(String s) {}\n    public static Nums randomUUID() { return null; }\n}\n",
		"own/Normalizer.java": "package own;\n\npublic class Normalizer {\n    public static String lower(String s) { return s; }\n    public void trim() {}\n" +
			"    public static class Inner {\n        public void nested() {}\n    }\n" +
			"    public Normalizer(int a) {}\n    public static void twice(int a) {}\n    public static void twice(String a) {}\n}\n",
		"own/Asserts.java": "package own;\n\npublic class Asserts {\n    public static void ensure() {}\n    public static void verify() {}\n}\n",
		"acme/Math.java":   "package acme;\n\npublic class Math {\n    public static int abs(int a) { return a; }\n}\n",
		"acme/Near.java":   "package acme;\n\nclass Near {\n" + method("samePackage", "", "Math.abs(1);") + "}\n",
		"app/Helper.java":  "package app;\n\nclass Helper {\n    static void help() {}\n}\n",
		"app/Base.java":    "package app;\n\nimport own.Normalizer;\n\nclass Base {\n    static final Normalizer NORMAL = null;\n    static final Normalizer Pool = null;\n    void check() {}\n}\n",
		"app/Named.java":   "package app;\n\nimport acme.Math;\n\nclass Named {\n" + method("imported", "", "Math.abs(1);") + "}\n",
		"app/Main.java": "package app;\n\nimport java.net.URI;\nimport java.util.*;\nimport own.Normalizer;\nimport static org.junit.jupiter.api.Assertions.*;\n" +
			"import static own.Asserts.ensure;\n\nclass Main extends Base {\n" +
			method("typeName", "", "Integer.max(1, 2);") +
			method("importedType", "String text", "URI.create(text);") +
			method("starType", "", "UUID.randomUUID();") +
			method("qualified", "", "java.lang.Math.max(1, 2);") +
			method("classLiteral", "Class<?> type", "Map.class.isAssignableFrom(type);") +
			method("parameter", "Class<?> supertype", "supertype.isAssignableFrom(null);") +
			method("staticStar", "", "fail(\"text\");") +
			method("namesake", "", "Math.abs(1);") +
			method("ownType", "String text", "Normalizer.lower(text);") +
			method("ownQualified", "String text", "own.Normalizer.lower(text);") +
			method("ownParameter", "Normalizer n", "n.trim();") +
			method("ownNested", "Normalizer.Inner n", "n.nested();") +
			"    <T extends Normalizer> void ownBound(T n) {\n        n.trim();\n    }\n" +
			method("ownOverloads", "", "Normalizer.twice(1);") +
			method("ownConstructor", "", "new Normalizer(1);") +
			method("overridden", "java.math.BigInteger n", "n.size();") +
			// Each of these variables has the name of one with another type.
			method("loop", "List<Normalizer> all", "for (Normalizer v : all) { v.trim(); }") +
			method("local", "", "Class<?> v = null; v.isAssignableFrom(null);") +
			method("lambda", "Set<String> w", "Runner r = (Normalizer w2) -> w2.trim();") +
			method("ownStatic", "", "ensure();") +
			method("ownPackage", "", "Helper.help();") +
			method("inheritedConstant", "", "NORMAL.trim();") +
			method("constantLikeAType", "", "Pool.trim();") +
			method("constantOfAnotherType", "", "Base.Pool.trim();") +
			method("inherited", "", "check();") +
			"    class Part {\n" + method("enclosing", "", "check();") + "    }\n" +
			"}\n",
		"own/Utils.kt":      "package own\n\nfun slug() {}\n\nfun String.shout() {}\n",
		"own/Registry.kt":   "package own\n\nobject Registry {\n    fun register() {}\n}\n",
		"own/Derived.java":  "package own;\n\npublic class Derived extends Normalizer {\n}\n",
		"own/Outer.java":    "package own;\n\npublic class Outer extends java.util.ArrayList<String> {\n}\n",
		"rule/Rule.java":    "package rule;\n\ninterface Rule {\n    int estimate();\n}\n",
		"rule/Wide.java":    "package rule;\n\ninterface Wide extends Rule {\n    int width();\n}\n",
		"rule/Print.java":   "package rule;\n\nclass Print {\n" + method("estimate", "Wide wide", "wide.estimate();") + "}\n",
		"app/Defaults.java": "package app;\n\nimport own.Normalizer;\n\ninterface Defaults {\n    Normalizer POOL = null;\n}\n",
		"app/More.java": "package app;\n\nimport own.*;\nimport static vendor.Checks.verify;\nimport static own.Asserts.*;\n\nclass More {\n" +
			method("staticByNameFirst", "", "verify();") +
			method("kotlinFile", "", "UtilsKt.slug();") +
			method("kotlinObject", "", "Registry.INSTANCE.register();") +
			method("constantOfInterface", "", "Defaults.POOL.trim();") +
			method("nestedOfSupertype", "Derived.Inner n", "n.nested();") +
			method("fromOutsideSupertype", "Outer all", "all.trim();") +
			method("anotherItem", "java.nio.file.Path item", "item.trim();") +
			method("lambdaWithoutType", "", "all(item -> item.trim());") +
			method("starOfOwnType", "", "StringBuilder all = null; all.trim();") +
			method("resource", "", "try (Normalizer item = null) { item.trim(); }") +
			method("caught", "", "try { } catch (Exception item) { item.trim(); }") +
			method("inferred", "", "var item = new Normalizer(1); item.trim();") +
			"    <T extends Normalizer & Runnable> void twoBounds(T item) {\n        item.trim();\n    }\n" +
			"}\n",
		"app/Plain.java": "package app;\n\nclass Plain implements Defaults {\n" + method("inheritedConstant", "", "POOL.trim();") +
			method("laterType", "", "Widget.check();") + method("laterSubtype", "Gadget gadget", "gadget.check();") + "}\n",
		"app/Gadget.java": "package app;\n\nclass Gadget extends Widget {\n}\n",
		"app/Shape.java":  "package app;\n\ninterface Shape {\n    default void describe() {}\n    default void draw() {}\n}\n",
		"app/Color.java":  "package app;\n\nenum Color implements Shape {\n    RED;\n}\n",
		"app/Root.java":   "package app;\n\nclass Root {\n    public void draw() {}\n}\n",
		"app/Middle.java": "package app;\n\nclass Middle extends Root {\n}\n",
		"app/Leaf.java":   "package app;\n\nclass Leaf extends Middle implements Shape {\n}\n",
		"app/Late.java": "package app;\n\nimport java.util.*;\nimport own.Normalizer;\nimport static own.UtilsKt.slug;\n\nclass Late implements Defaults {\n    java.nio.file.Path item;\n" +
			method("enumOfInterface", "Color color", "color.describe();") +
			method("superclassFirst", "Leaf leaf", "leaf.draw();") +
			"    List stream() { return null; }\n" +
			"    java.util.Optional<Normalizer> config;\n    Normalizer config() { return null; }\n" +
			method("accessor", "", "config().trim();") +
			method("chain", "", "stream().trim();") +
			method("chainOfVariable", "Box<Normalizer> box", "box.get().trim();") +
			"    static class Box<T> {\n        T get() { return null; }\n    }\n" +
			method("kotlinStatic", "", "slug();") +
			method("kotlinExtension", "", "own.UtilsKt.shout(\"a\");") +
			method("constantBesideStar", "", "POOL.trim();") +
			"    class Part {\n        Normalizer item;\n" + method("ownField", "", "this.item.trim();") + "    }\n}\n",
		// Two types are called Pair, and the import of the class tells which one it extends.
		"pair/Pair.java": "package pair;\n\npublic class Pair {\n    public void left() {}\n}\n",
		"swap/Pair.java": "package swap;\n\npublic class Pair {\n    public void left() {}\n}\n",
		"swap/Diff.java": "package swap;\n\nimport pair.Pair;\n\npublic class Diff extends Pair {\n}\n",
		"app/Uses.java":  "package app;\n\nimport swap.Diff;\n\nclass Uses {\n" + method("inheritedByImport", "Diff diff", "diff.left();") + "}\n",
		"app/Wrap.java":  "package app;\n\nrecord Wrap(Class<?> type) {\n" + method("component", "", "type.isAssignableFrom(null);") + "}\n",
		"num/Twice.java": "package num;\n\nclass Twice {\n    static void twice(int a) {}\n}\n",
		"num/One.java":   "package num;\n\nclass One extends Number {\n    public int size() { return 1; }\n}\n",
		"num/Two.java":   "package num;\n\nclass Two extends Number {\n    public int size() { return 2; }\n}\n",
		"app/Star.java": "package app;\n\nimport static org.junit.jupiter.api.Assertions.*;\nimport static own.Asserts.*;\n\nclass Star {\n" +
			method("ownStar", "", "verify();") + method("otherStar", "", "fail(\"text\");") + "}\n",
	}
	for rel, text := range files {
		writeFileMk(t, filepath.Join(root, filepath.FromSlash(rel)), text)
	}
	repo := config.RepoEntry{Name: "repo", Path: root}
	mi, store := ambiguousCallIndexer(t, repo)
	want := map[string]string{
		"app/Main.java::Main.typeName":              "",
		"app/Main.java::Main.importedType":          "",
		"app/Main.java::Main.starType":              "",
		"app/Main.java::Main.qualified":             "",
		"app/Main.java::Main.classLiteral":          "",
		"app/Main.java::Main.parameter":             "",
		"app/Main.java::Main.staticStar":            "",
		"app/Main.java::Main.namesake":              "",
		"app/Star.java::Star.otherStar":             "",
		"app/More.java::More.staticByNameFirst":     "",
		"app/More.java::More.kotlinFile":            "own/Utils.kt::slug",
		"app/More.java::More.kotlinObject":          "own/Registry.kt::Registry.register",
		"app/More.java::More.constantOfInterface":   "own/Normalizer.java::Normalizer.trim",
		"app/More.java::More.nestedOfSupertype":     "own/Normalizer.java::Inner.nested",
		"app/More.java::More.fromOutsideSupertype":  "",
		"app/More.java::More.anotherItem":           "",
		"app/More.java::More.lambdaWithoutType":     "own/Normalizer.java::Normalizer.trim",
		"app/More.java::More.starOfOwnType":         "",
		"app/More.java::More.resource":              "own/Normalizer.java::Normalizer.trim",
		"app/More.java::More.caught":                "",
		"app/More.java::More.inferred":              "own/Normalizer.java::Normalizer.trim",
		"app/More.java::More.twoBounds":             "own/Normalizer.java::Normalizer.trim",
		"app/Plain.java::Plain.inheritedConstant":   "own/Normalizer.java::Normalizer.trim",
		"app/Plain.java::Plain.laterSubtype":        "",
		"app/Plain.java::Plain.laterType":           "",
		"app/Late.java::Late.enumOfInterface":       "app/Shape.java::describe",
		"app/Late.java::Late.superclassFirst":       "app/Root.java::Root.draw",
		"app/Late.java::Late.accessor":              "own/Normalizer.java::Normalizer.trim",
		"app/Late.java::Late.chain":                 "",
		"app/Late.java::Late.chainOfVariable":       "own/Normalizer.java::Normalizer.trim",
		"app/Late.java::Late.kotlinStatic":          "own/Utils.kt::slug",
		"app/Late.java::Late.kotlinExtension":       "own/Utils.kt::String.shout",
		"app/Late.java::Late.constantBesideStar":    "own/Normalizer.java::Normalizer.trim",
		"app/Late.java::Part.ownField":              "own/Normalizer.java::Normalizer.trim",
		"app/Uses.java::Uses.inheritedByImport":     "pair/Pair.java::Pair.left",
		"app/Wrap.java::component":                  "",
		"rule/Print.java::Print.estimate":           "rule/Rule.java::estimate",
		"app/Main.java::Main.overridden":            "",
		"app/Main.java::Main.loop":                  "own/Normalizer.java::Normalizer.trim",
		"app/Main.java::Main.lambda":                "own/Normalizer.java::Normalizer.trim",
		"app/Main.java::Main.local":                 "",
		"app/Main.java::Main.ownOverloads":          "own/Normalizer.java::Normalizer.twice",
		"app/Main.java::Main.ownConstructor":        "own/Normalizer.java::Normalizer.<init>",
		"app/Main.java::Main.ownType":               "own/Normalizer.java::Normalizer.lower",
		"app/Main.java::Main.ownQualified":          "own/Normalizer.java::Normalizer.lower",
		"app/Main.java::Main.ownParameter":          "own/Normalizer.java::Normalizer.trim",
		"app/Main.java::Main.ownBound":              "own/Normalizer.java::Normalizer.trim",
		"app/Main.java::Main.ownNested":             "own/Normalizer.java::Inner.nested",
		"app/Main.java::Main.ownStatic":             "own/Asserts.java::Asserts.ensure",
		"app/Main.java::Main.ownPackage":            "app/Helper.java::Helper.help",
		"app/Main.java::Main.inheritedConstant":     "own/Normalizer.java::Normalizer.trim",
		"app/Main.java::Main.constantLikeAType":     "own/Normalizer.java::Normalizer.trim",
		"app/Main.java::Main.constantOfAnotherType": "own/Normalizer.java::Normalizer.trim",
		"app/Main.java::Main.inherited":             "app/Base.java::Base.check",
		"app/Main.java::Part.enclosing":             "app/Base.java::Base.check",
		"app/Star.java::Star.ownStar":               "own/Asserts.java::Asserts.verify",
		"app/Named.java::Named.imported":            "acme/Math.java::Math.abs",
		"acme/Near.java::Near.samePackage":          "acme/Math.java::Math.abs",
	}
	check := func(step string) {
		t.Helper()
		for from, to := range want {
			calls := callTargets(store, "repo/"+from)
			if len(calls) != 1 {
				t.Errorf("%s: %s has %d calls: %v", step, from, len(calls), calls)
			}
			for _, got := range calls {
				if to == "" && !graph.IsUnresolvedTarget(got) || to != "" && got != "repo/"+to {
					t.Errorf("%s: %s calls %s, want %q", step, from, got, to)
				}
			}
		}
		_, fresh := ambiguousCallIndexer(t, repo)
		require.Equal(t, callRows(fresh), callRows(store), step)
	}
	save := func(step, rel, text string) {
		t.Helper()
		file := filepath.Join(root, filepath.FromSlash(rel))
		writeFileMk(t, file, text)
		_, err := mi.IncrementalReindexRepo("repo", []string{file})
		require.NoError(t, err)
		check(step)
	}
	remove := func(step, rel string) {
		t.Helper()
		file := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.Remove(file))
		_, err := mi.IncrementalReindexRepo("repo", []string{file})
		require.NoError(t, err)
		check(step)
	}
	check("new index")

	main := files["app/Main.java"]
	save("a comment", "app/Main.java", main+"// More.\n")

	want["app/Main.java::Main.namesake"] = "acme/Math.java::Math.abs"
	save("an own type imported", "app/Main.java", strings.Replace(main, "import own.Normalizer;", "import own.Normalizer; import acme.Math;", 1))
	want["app/Main.java::Main.namesake"] = ""
	save("the import removed", "app/Main.java", main)

	want["app/Main.java::Main.ownStatic"] = ""
	save("the static import removed", "app/Main.java", strings.Replace(main, "import static own.Asserts.ensure;", "", 1))
	want["app/Main.java::Main.ownStatic"] = "own/Asserts.java::Asserts.ensure"
	save("the static import back", "app/Main.java", main)

	want["app/Plain.java::Plain.laterType"] = "app/Base.java::Base.check"
	want["app/Plain.java::Plain.laterSubtype"] = "app/Base.java::Base.check"
	const widget = "package app;\n\nclass Widget extends Base {\n}\n"
	save("an own type that inherits the method", "app/Widget.java", widget)
	want["app/Plain.java::Plain.laterType"] = ""
	want["app/Plain.java::Plain.laterSubtype"] = ""
	save("its superclass removed", "app/Widget.java", strings.Replace(widget, " extends Base", "", 1))
	want["app/Plain.java::Plain.laterType"] = "app/Base.java::Base.check"
	want["app/Plain.java::Plain.laterSubtype"] = "app/Base.java::Base.check"
	save("its superclass back", "app/Widget.java", widget)
	want["app/Plain.java::Plain.laterType"] = ""
	want["app/Plain.java::Plain.laterSubtype"] = ""
	remove("the own type removed", "app/Widget.java")

	want["app/Main.java::Main.namesake"] = "app/Math.java::Math.abs"
	save("an own type in the package", "app/Math.java", "package app;\n\nclass Math {\n    static int abs(int a) { return a; }\n}\n")

	want["app/Main.java::Main.namesake"] = ""
	remove("that type removed", "app/Math.java")

	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
	check("a start")
}

// A type of another repository counts if the import names it, and a library type
// of the same name doesn't lead there.
func TestJavaCallsOfOutsideTypesStayOpenAcrossRepositories(t *testing.T) {
	lib, app := t.TempDir(), t.TempDir()
	writeFileMk(t, filepath.Join(lib, "text", "Text.java"), "package lib.text;\n\npublic class Text {\n    public static void lower() {}\n    public static void upper() {}\n}\n")
	head := "package app;\n\nimport lib.text.*;\n"
	body := func(class string) string {
		return "\nclass " + class + " {\n    void type() { Text.lower(); }\n    void bare() { upper(); }\n}\n"
	}
	writeFileMk(t, filepath.Join(app, "app", "Own.java"), head+"import lib.text.Text;\nimport static lib.text.Text.upper;\n"+body("Own"))
	writeFileMk(t, filepath.Join(app, "app", "Other.java"), head+"import vendor.Text;\nimport static vendor.Text.*;\n"+body("Other"))
	_, store := ambiguousCallIndexer(t,
		config.RepoEntry{Name: "lib", Path: lib, Workspace: "work"}, config.RepoEntry{Name: "app", Path: app, Workspace: "work"})
	require.Equal(t, "lib/text/Text.java::Text.lower", callTargets(store, "app/app/Own.java::Own.type")[8])
	require.Equal(t, "lib/text/Text.java::Text.upper", callTargets(store, "app/app/Own.java::Own.bare")[9])
	for line, name := range map[int]string{8: "type", 9: "bare"} {
		got := callTargets(store, "app/app/Other.java::Other."+name)[line]
		require.True(t, graph.IsUnresolvedTarget(got), "%s: %q", name, got)
	}
}
