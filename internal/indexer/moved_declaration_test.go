//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// Where the calls of a file that nobody saves again lead while their targets move, come
// back beside the moved ones, or get another name.
func TestCallsAfterTheirTargetsMoved(t *testing.T) {
	type files = map[string]string
	const (
		conf     = "pub struct Config {\n    pub v: u8,\n}\nimpl Config {\n    pub fn new() -> Self {\n        Config { v: 1 }\n    }\n    pub fn load(&self) -> u8 {\n        self.v\n    }\n}\n"
		twin     = "pub struct Config {\n    pub name: String,\n    pub deep: bool,\n}\nimpl Config {\n    pub fn new() -> Self {\n        todo!()\n    }\n    pub fn other(&self) {}\n}\n"
		useOne   = "use one::Config;\npub fn go(c: Config) {\n    c.load();\n    Config::new();\n    one::Config::new().load();\n}\n"
		deleted  = "-"
		note     = "use crate::gone::Gone;\nuse crate::Styled;\npub struct Note<'a> {\n    pub text: &'a str,\n    pub gone: Gone,\n}\nimpl<'a> Note<'a> {\n    pub fn new() -> Self {\n        todo!()\n    }\n    pub fn plain(self) -> Self {\n        self\n    }\n    pub fn style(self, v: u8) -> Self {\n        self\n    }\n}\nimpl Styled for Note<'_> {\n    fn style(&self) -> u8 {\n        2\n    }\n}\n"
		toml     = "[package]\nname = \"one\"\nversion = \"0.1.0\"\n"
		inner    = "mod inner;\npub use inner::Config;\n"
		split    = "use crate::x::Config;\nimpl Config {\n    pub fn new() -> Self {\n        Config\n    }\n    pub fn load(&self) -> u8 {\n        1\n    }\n}\n"
		useSplit = "use crate::x::Config;\npub fn go(c: Config) {\n    c.load();\n    Config::load(&c);\n    crate::x::Config::new();\n}\n"
		staysInA = "3 src/a.rs::Config.load, 4 src/a.rs::Config.new, 5 src/a.rs::Config.new, 6 open, 6 src/a.rs::Config.new"
		// The functions of two files and the calls of the one that the crate exports.
		rs, rs2, rsNone = "pub fn area(w: u16) -> u16 {\n    w\n}\n", "pub fn area(w: u16, h: u16) -> u16 {\n    w * h\n}\n", "// nothing\n"
		pyNone          = "# nothing\n"
		rsUser          = "use crate::area;\npub fn go() {\n    area(1);\n    crate::area(2);\n}\n"
	)
	use := func(module string) string {
		return "use " + module + "::Config;\npub fn go(c: Config) {\n    c.load();\n    Config::new();\n    " + module + "::Config::new();\n    Config::new().load();\n}\n"
	}
	lib := func(from string) string {
		return "pub mod first;\npub mod second;\npub mod third;\npub mod user;\npub use " + from + "::area;\n"
	}
	rect := func(args string) string {
		return "class Rect:\n    def area(self, " + args + "):\n        return w\n"
	}
	area := func(args string) string { return strings.ReplaceAll(rect(args), "Rect", "Area") }
	sharp := func(above string) string {
		return "public class T {\n" + above + "    public void F(int a) {}\n\n    public void F(int a, int b) {}\n\n    public void F(int a, int b, int c) {}\n}\n"
	}
	goOne := func(name, args string) string {
		return "package one\n\ntype " + name + " struct{}\n\nfunc Make() *" + name + " { return &" + name + "{} }\n\nfunc (o *" + name + ") Turn(" + args + ") int { return 1 }\n"
	}
	const goBeside = "\ntype One struct{}\n\nfunc (o *One) Turn() int { return 1 }\n"
	made := func(name string) string {
		return strings.ReplaceAll(conf, "Config", name) + "pub fn make() -> " + name + " {\n    todo!()\n}\n"
	}
	only := func(name, more string) string {
		return "pub struct " + name + ";\nimpl " + name + " {\n    pub fn new() -> Self {\n        " + name + "\n    }\n" + more + "}\n"
	}
	cargo := func(name string) string { return strings.Replace(toml, "one", name, 1) }
	cell := only("Cell", "    pub fn turn(&self) {}\n")
	unit := func(names string) string {
		return "#[cfg(test)]\nmod tests {\n    use " + names + ";\n    #[test]\n    fn works() {\n        assert_eq!(Config::new().v, 1);\n        const ONE: Config = Config::new();\n    }\n}\nimpl From<u8> for Config {\n    fn from(v: u8) -> Self {\n        Self::new()\n    }\n}\nimpl Config {\n    pub fn more(&self) -> u8 {\n        self.load()\n    }\n}\n"
	}
	beside := files{"src/lib.rs": "pub mod a;\npub mod far;\npub mod user;\n", "src/a.rs": made("Config"), "src/far.rs": rsNone, "src/user.rs": "pub fn go() {\n    crate::a::make().load();\n}\n"}
	const box = "public class Box {\n    public int Go(int x) { return 1; }\n}\n"
	const useBox = "class User {\n    void One(Box b) {\n        b.Go(1);\n    }\n}\nclass Mine {\n    public int Go(int x) { return 9; }\n}\n"
	const inside = "mod tests {\n    use super::*;\n    fn works(c: &Config) {\n        Config::load(c);\n    }\n}\n"
	const testTurn = "mod tests {\n    fn turn() {}\n}\n"
	two := files{"src/lib.rs": "pub mod a;\npub mod b;\npub mod user;\n", "src/a.rs": conf, "src/b.rs": twin, "src/user.rs": use("crate::a")}
	for _, tc := range []struct {
		name  string
		files files
		steps []files  // "" removes the file, deleted does it in a batch with the files that use it
		want  []string // the calls after each step, where they have changed
	}{
		{"moved, declared again, and the moved one changes", files{"src/lib.rs": lib("first"), "src/first.rs": rs, "src/second.rs": rsNone, "src/user.rs": rsUser},
			[]files{{"src/first.rs": rsNone, "src/second.rs": rs, "src/lib.rs": lib("second")}, {"src/first.rs": rs}, {"src/second.rs": rs2}},
			[]string{"3 src/second.rs::area, 4 src/second.rs::area", "", ""}},
		// The use line leads to the one that the crate exports. A path call has no such line.
		{"moved to two places, declared again", files{"src/lib.rs": lib("first"), "src/first.rs": rs, "src/second.rs": rsNone, "src/third.rs": rsNone, "src/user.rs": rsUser},
			[]files{{"src/first.rs": rsNone, "src/second.rs": rs, "src/third.rs": rs, "src/lib.rs": lib("second")}, {"src/first.rs": rs}},
			[]string{"3 src/second.rs::area, 4 open", "3 src/second.rs::area, 4 src/first.rs::area"}},
		{"beside another type of the name, in one save", two,
			[]files{{"src/a.rs": inner, "src/a/inner.rs": conf}, {"src/pad1.rs": "pub fn more() {}\n"}},
			[]string{"3 src/a/inner.rs::Config.load, 4 open, 5 src/a/inner.rs::Config.new, 6 open, 6 open", ""}},
		{"beside another type of the name, first the old file", two,
			[]files{{"src/a.rs": inner}, {"src/a/inner.rs": conf}},
			[]string{"3 open, 4 open, 5 open, 6 open, 6 open", "3 src/a/inner.rs::Config.load, 4 open, 5 src/a/inner.rs::Config.new, 6 open, 6 open"}},
		{"beside another type of the name, first the new file", two,
			[]files{{"src/a/inner.rs": conf}, {"src/a.rs": inner}},
			[]string{"3 src/a.rs::Config.load, 4 open, 5 src/a.rs::Config.new, 6 open, 6 open", "3 src/a/inner.rs::Config.load, 4 open, 5 src/a/inner.rs::Config.new, 6 open, 6 open"}},
		{"beside another type of the name, only whole paths", files{"src/lib.rs": "pub mod a;\npub mod b;\npub mod user;\n", "src/a.rs": conf, "src/b.rs": twin,
			"src/user.rs": "pub fn go() {\n    crate::a::Config::new();\n}\npub fn more(c: crate::a::Config) {\n    crate::a::Config::load(&c);\n}\n"},
			[]files{{"src/a.rs": inner, "src/a/inner.rs": conf}, {"src/lib.rs": "pub mod a;\npub mod b;\npub mod user;\npub mod pad1;\n"}, {"src/a/inner.rs": conf + "pub fn x() {}\n"}, {"src/b.rs": rsNone}},
			[]string{"2 src/a/inner.rs::Config.new, 5 src/a/inner.rs::Config.load", "", "", ""}},
		{"a crate to another folder", files{"one/Cargo.toml": toml, "one/src/lib.rs": conf, "two/src/lib.rs": "pub mod user;\n", "two/src/user.rs": useOne},
			[]files{{"one/src/lib.rs": ""}, {"crates/one/Cargo.toml": toml, "crates/one/src/lib.rs": conf}},
			[]string{"3 open, 4 open, 5 open, 5 open", "3 crates/one/src/lib.rs::Config.load, 4 crates/one/src/lib.rs::Config.new, 5 crates/one/src/lib.rs::Config.new, 5 open"}},
		{"to another crate, exported from the old one", files{"one/Cargo.toml": toml, "one/src/lib.rs": conf, "core/Cargo.toml": cargo("core"), "core/src/lib.rs": rsNone, "two/src/lib.rs": "pub mod user;\n", "two/src/user.rs": useOne},
			[]files{{"one/src/lib.rs": "pub use core::Config;\n", "core/src/lib.rs": conf}},
			[]string{"3 core/src/lib.rs::Config.load, 4 core/src/lib.rs::Config.new, 5 core/src/lib.rs::Config.new, 5 open"}},
		// The name of a crate is in its manifest and can be another one than that of its folder.
		{"to a new crate with a longer name than its folder", files{"app/Cargo.toml": cargo("app"), "app/src/lib.rs": "pub mod config;\npub mod user;\npub use config::Config;\n", "app/src/config.rs": conf, "app/src/user.rs": use("crate")},
			[]files{{"app/src/config.rs": "pub use my_settings::Config;\n", "crates/settings/Cargo.toml": cargo("my-settings"), "crates/settings/src/lib.rs": conf}},
			[]string{"3 crates/settings/src/lib.rs::Config.load, 4 crates/settings/src/lib.rs::Config.new, 5 crates/settings/src/lib.rs::Config.new, 6 crates/settings/src/lib.rs::Config.load, 6 crates/settings/src/lib.rs::Config.new"}},
		{"to a crate that gets its longer name in the same save", files{"app/Cargo.toml": cargo("app"), "app/src/lib.rs": "pub mod config;\npub mod user;\npub use config::Config;\n", "app/src/config.rs": conf, "app/src/user.rs": use("crate"), "crates/settings/Cargo.toml": cargo("settings"), "crates/settings/src/lib.rs": rsNone},
			[]files{{"app/src/config.rs": "pub use my_settings::Config;\n", "crates/settings/Cargo.toml": cargo("my-settings"), "crates/settings/src/lib.rs": conf}},
			[]string{"3 crates/settings/src/lib.rs::Config.load, 4 crates/settings/src/lib.rs::Config.new, 5 crates/settings/src/lib.rs::Config.new, 6 crates/settings/src/lib.rs::Config.load, 6 crates/settings/src/lib.rs::Config.new"}},
		{"to a crate whose name has nothing of its folder", files{"app/Cargo.toml": cargo("app"), "app/src/lib.rs": "pub mod config;\npub mod user;\npub use config::Config;\n", "app/src/config.rs": conf, "app/src/user.rs": use("crate"), "crates/settings/Cargo.toml": cargo("options"), "crates/settings/src/lib.rs": rsNone},
			[]files{{"app/src/config.rs": "pub use options::Config;\n", "crates/settings/src/lib.rs": conf}},
			[]string{"3 crates/settings/src/lib.rs::Config.load, 4 crates/settings/src/lib.rs::Config.new, 5 crates/settings/src/lib.rs::Config.new, 6 crates/settings/src/lib.rs::Config.load, 6 crates/settings/src/lib.rs::Config.new"}},
		{"to a member of a workspace whose name has nothing of its folder", files{"Cargo.toml": "[workspace]\nmembers = [\"app\", \"crates/*\"]\n", "app/Cargo.toml": cargo("app"), "app/src/lib.rs": "pub mod config;\npub mod user;\npub use config::Config;\n", "app/src/config.rs": conf, "app/src/user.rs": use("crate"), "crates/settings/Cargo.toml": cargo("options"), "crates/settings/src/lib.rs": rsNone},
			[]files{{"app/src/config.rs": "pub use options::Config;\n", "crates/settings/src/lib.rs": conf}},
			[]string{"3 crates/settings/src/lib.rs::Config.load, 4 crates/settings/src/lib.rs::Config.new, 5 crates/settings/src/lib.rs::Config.new, 6 crates/settings/src/lib.rs::Config.load, 6 crates/settings/src/lib.rs::Config.new"}},
		{"to one of two crates that the name fits", files{"app/Cargo.toml": cargo("app"), "app/src/lib.rs": "pub mod config;\npub mod user;\npub use config::Config;\n", "app/src/config.rs": conf, "app/src/user.rs": use("crate"), "old/settings/src/lib.rs": rsNone},
			[]files{{"app/src/config.rs": "pub use my_settings::Config;\n", "crates/settings/src/lib.rs": conf, "old/settings/src/lib.rs": twin}},
			[]string{"3 open, 4 open, 5 open, 6 open, 6 open"}},
		{"the other one of two goes, in a crate with a longer name than its folder", files{"crates/one/Cargo.toml": cargo("my-one"), "crates/one/src/lib.rs": "pub mod a;\npub mod b;\n", "crates/one/src/a.rs": conf, "crates/one/src/b.rs": twin, "two/Cargo.toml": cargo("two"), "two/src/lib.rs": "pub mod user;\n", "two/src/user.rs": use("my_one::a")},
			[]files{{"crates/one/src/b.rs": rsNone}},
			[]string{"3 crates/one/src/a.rs::Config.load, 4 crates/one/src/a.rs::Config.new, 5 crates/one/src/a.rs::Config.new, 6 crates/one/src/a.rs::Config.new, 6 open"}},
		{"the other one of two goes, in a member of a workspace with another name than its folder", files{"Cargo.toml": "[workspace]\nmembers = [\"crates/*\", \"two\"]\n", "crates/one/Cargo.toml": cargo("options"), "crates/one/src/lib.rs": "pub mod a;\npub mod b;\n", "crates/one/src/a.rs": conf, "crates/one/src/b.rs": twin, "two/Cargo.toml": cargo("two"), "two/src/lib.rs": "pub mod user;\n", "two/src/user.rs": use("options::a")},
			[]files{{"crates/one/src/b.rs": rsNone}},
			[]string{"3 crates/one/src/a.rs::Config.load, 4 crates/one/src/a.rs::Config.new, 5 crates/one/src/a.rs::Config.new, 6 crates/one/src/a.rs::Config.new, 6 open"}},
		{"another name and a new method, exported under the old name", files{"src/lib.rs": "pub mod a;\npub mod user;\npub use a::Config;\n", "src/a.rs": conf, "src/user.rs": use("crate")},
			[]files{{"src/a.rs": strings.ReplaceAll(conf, "Config", "Settings") + "impl Settings {\n    pub fn more(&self) {}\n}\n", "src/lib.rs": "pub mod a;\npub mod user;\npub use a::Settings as Config;\n"}},
			// A new index leaves the calls open that name such a type in their path, and since
			// #2980 also a call on what such a call returns.
			[]string{"3 src/a.rs::Settings.load, 4 open, 5 open, 6 open, 6 open"}},
		{"another type with its only method appears while it is away", files{"src/lib.rs": "pub mod a;\npub mod user;\n", "src/a.rs": only("Config", ""), "src/user.rs": "use crate::a::Config;\npub fn go() {\n    Config::new();\n    crate::a::Config::new();\n}\n"},
			[]files{{"src/a.rs": "mod inner;\npub use inner::Config;\n" + only("Other", "    pub fn load(&self) {}\n")}, {"src/a/inner.rs": only("Config", "")}},
			[]string{"3 open, 4 open", "3 src/a/inner.rs::Config.new, 4 src/a/inner.rs::Config.new"}},
		{"another crate exports its own type under the name while it is away", files{"one/src/lib.rs": "pub mod a;\npub mod user;\n", "one/src/a.rs": conf, "one/src/user.rs": "use crate::a::Config;\npub fn go(c: Config) {\n    c.load();\n    Config::new();\n}\n",
			"two/src/lib.rs": "pub mod x;\n", "two/src/x.rs": only("Mode", "")},
			[]files{{"one/src/a.rs": "mod inner;\npub use inner::Config;\n" + only("Other", "    pub fn load(&self) {}\n"), "two/src/lib.rs": "pub mod x;\npub use x::Mode as Config;\n"}, {"one/src/a/inner.rs": conf}},
			[]string{"3 open, 4 open", "3 one/src/a/inner.rs::Config.load, 4 one/src/a/inner.rs::Config.new"}},
		{"beside a crate with the same type, first the old file", files{"one/Cargo.toml": toml, "one/src/lib.rs": "pub mod a;\npub mod user;\n", "one/src/a.rs": conf, "one/src/user.rs": use("crate::a"), "two/Cargo.toml": cargo("two"), "two/src/lib.rs": conf},
			[]files{{"one/src/a.rs": inner}, {"one/src/a/inner.rs": conf}},
			[]string{"3 open, 4 open, 5 open, 6 open, 6 open",
				"3 one/src/a/inner.rs::Config.load, 4 one/src/a/inner.rs::Config.new, 5 one/src/a/inner.rs::Config.new, 6 one/src/a/inner.rs::Config.load, 6 one/src/a/inner.rs::Config.new"}},
		{"only the methods, beside another type of the name", files{"src/lib.rs": "pub mod x;\npub mod y;\npub mod a;\npub mod user;\n", "src/x.rs": "pub struct Config;\n", "src/y.rs": "pub struct Config { pub deep: bool }\nimpl Config {\n    pub fn other(&self) {}\n}\n", "src/a.rs": split, "src/user.rs": useSplit},
			[]files{{"src/a.rs": rsNone, "src/c.rs": split}, {"src/pad1.rs": "pub fn load() {}\n"}},
			[]string{"3 src/c.rs::Config.load, 4 src/c.rs::Config.load, 5 src/c.rs::Config.new", ""}},
		{"only the methods", files{"src/lib.rs": "pub mod x;\npub mod a;\npub mod user;\n", "src/x.rs": "pub struct Config;\n", "src/a.rs": split, "src/user.rs": useSplit},
			[]files{{"src/a.rs": rsNone, "src/c.rs": split}},
			[]string{"3 src/c.rs::Config.load, 4 src/c.rs::Config.load, 5 src/c.rs::Config.new"}},
		{"away while another crate gets a type of the name", files{"one/Cargo.toml": toml, "one/src/lib.rs": "pub mod a;\npub mod user;\n", "one/src/a.rs": conf, "one/src/user.rs": use("crate::a"), "two/Cargo.toml": cargo("two"), "two/src/lib.rs": rsNone},
			[]files{{"one/src/a.rs": ""}, {"two/src/lib.rs": twin}, {"one/src/a.rs": conf}},
			[]string{"3 open, 4 open, 5 open, 6 open, 6 open", "", "3 one/src/a.rs::Config.load, 4 one/src/a.rs::Config.new, 5 one/src/a.rs::Config.new, 6 one/src/a.rs::Config.load, 6 one/src/a.rs::Config.new"}},
		{"away from a file that exports another module, while another crate gets a type of the name", files{"one/Cargo.toml": toml, "one/src/lib.rs": "pub mod a;\npub mod user;\n", "one/src/a.rs": conf, "one/src/user.rs": use("crate::a"), "two/Cargo.toml": cargo("two"), "two/src/lib.rs": rsNone},
			[]files{{"one/src/a.rs": "pub use crate::user::*;\n"}, {"two/src/lib.rs": twin}, {"one/src/a.rs": conf}},
			[]string{"3 open, 4 open, 5 open, 6 open, 6 open", "", "3 one/src/a.rs::Config.load, 4 one/src/a.rs::Config.new, 5 one/src/a.rs::Config.new, 6 one/src/a.rs::Config.load, 6 one/src/a.rs::Config.new"}},
		// The deletion sends two calls to the third crate, as in a new index.
		{"a crate to another folder, beside a third one with another type of the name", files{"one/Cargo.toml": toml, "one/src/lib.rs": conf, "two/src/lib.rs": "pub mod user;\n", "two/src/user.rs": useOne, "three/Cargo.toml": cargo("three"), "three/src/lib.rs": twin},
			[]files{{"one/src/lib.rs": ""}, {"crates/one/Cargo.toml": toml, "crates/one/src/lib.rs": conf}},
			[]string{"3 open, 4 three/src/lib.rs::Config.new, 5 open, 5 three/src/lib.rs::Config.new", "3 crates/one/src/lib.rs::Config.load, 4 three/src/lib.rs::Config.new, 5 open, 5 three/src/lib.rs::Config.new"}},
		{"a trait method gets another signature, the calling file has a function of the name", files{"src/lib.rs": "pub mod a;\npub mod x;\npub mod user;\n", "src/x.rs": "pub struct X;\n", "src/a.rs": "pub trait Parse { fn parse(&self); }\nimpl Parse for crate::x::X {\n    fn parse(&self) {}\n}\n",
			"src/user.rs": "use crate::a::Parse;\npub fn go(x: &Parse) {\n    x.parse();\n    build().parse();\n}\npub fn parse() {}\n"},
			[]files{{"src/pad1.rs": rsNone}, {"src/a.rs": "pub trait Parse { fn parse(&self, deep: bool); }\nimpl Parse for crate::x::X {\n    fn parse(&self, deep: bool) {}\n}\n"}, {"src/a.rs": "pub trait Parse { fn parse(&self, deep: bool); }\n"}, {"src/a.rs": "pub trait Parse {}\n"}},
			[]string{"3 src/a.rs::Parse.parse, 4 open, 4 open", "", "3 src/a.rs::Parse.parse, 4 open, 4 src/a.rs::Parse.parse", "3 open, 4 open, 4 open"}},
		{"two of one name to mod.rs in one save", two,
			[]files{{"src/a.rs": "", "src/b.rs": "", "src/a/mod.rs": conf, "src/b/mod.rs": twin}},
			[]string{"3 src/a/mod.rs::Config.load, 4 open, 5 src/a/mod.rs::Config.new, 6 open, 6 open"}},
		{"two of one name to mod.rs in one save, and their callers read again", two,
			[]files{{"src/a.rs": deleted, "src/b.rs": deleted, "src/a/mod.rs": conf, "src/b/mod.rs": twin}, {"src/a.rs": conf, "src/b.rs": twin, "src/a/mod.rs": deleted, "src/b/mod.rs": deleted}},
			[]string{"3 src/a/mod.rs::Config.load, 4 open, 5 src/a/mod.rs::Config.new, 6 open, 6 open", "3 src/a.rs::Config.load, 4 open, 5 src/a.rs::Config.new, 6 open, 6 open"}},
		{"two of one name behind re-exports in one save", two,
			[]files{{"src/a.rs": inner, "src/b.rs": inner, "src/a/inner.rs": conf, "src/b/inner.rs": twin}},
			[]string{"3 src/a/inner.rs::Config.load, 4 open, 5 src/a/inner.rs::Config.new, 6 open, 6 open"}},
		{"two of one name to mod.rs, first the old files", two,
			[]files{{"src/b.rs": "", "src/a.rs": ""}, {"src/a/mod.rs": conf, "src/b/mod.rs": twin}},
			[]string{"3 open, 4 open, 5 open, 6 open, 6 open", "3 src/a/mod.rs::Config.load, 4 open, 5 src/a/mod.rs::Config.new, 6 open, 6 open"}},
		// The path names the module of the type that stays, so what was open is not any more.
		{"the other one of two goes, its file exports the first", two, []files{{"src/b.rs": "pub use crate::a::Config;\n"}}, []string{staysInA}},
		{"the other one of two goes", two, []files{{"src/b.rs": deleted}}, []string{staysInA}},
		{"the other one of two gets another name", two, []files{{"src/b.rs": strings.ReplaceAll(twin, "Config", "Options")}}, []string{staysInA}},
		{"the function of the other one gets another name", two, []files{{"src/b.rs": strings.ReplaceAll(twin, "new()", "with_defaults()")}}, []string{staysInA}},
		{"the other function goes", files{"src/lib.rs": "pub mod a;\npub mod b;\npub mod user;\n", "src/a.rs": rs, "src/b.rs": rs, "src/user.rs": "use crate::a;\npub fn go() {\n    crate::a::area(1);\n    a::area(2);\n    super::a::area(3);\n}\n"},
			[]files{{"src/b.rs": rsNone}}, []string{"3 src/a.rs::area, 4 src/a.rs::area, 5 src/a.rs::area"}},
		// The first deletion has the calls read again while two files declare Config.
		{"two types beside their moved ones, which go one after the other", files{"src/lib.rs": "pub mod a;\npub mod cell;\npub mod list;\npub mod draw;\npub use a::Config;\npub use cell::Cell;\n", "src/a.rs": conf, "src/cell.rs": cell,
			"src/list.rs": only("List", "    pub fn load(&self) {}\n"), "src/draw.rs": "pub mod user;\n", "src/draw/user.rs": "use crate::list::List;\nuse crate::{Cell, Config};\npub fn go(c: Config, cell: Cell) {\n    c.load();\n    cell.turn();\n    Config::new();\n    Cell::new();\n}\n"},
			[]files{{"src/a.rs": inner, "src/cell.rs": "mod inner;\npub use inner::Cell;\n"}, {"src/a/inner.rs": conf, "src/cell/inner.rs": cell}, {"src/a.rs": conf, "src/cell.rs": cell}, {"src/cell/inner.rs": deleted}, {"src/a/inner.rs": deleted}},
			[]string{"4 open, 5 open, 6 open, 7 open",
				"4 src/a/inner.rs::Config.load, 5 src/cell/inner.rs::Cell.turn, 6 src/a/inner.rs::Config.new, 7 src/cell/inner.rs::Cell.new", "",
				"4 src/a/inner.rs::Config.load, 5 src/cell.rs::Cell.turn, 6 src/a/inner.rs::Config.new, 7 src/cell.rs::Cell.new",
				"4 src/a.rs::Config.load, 5 src/cell.rs::Cell.turn, 6 src/a.rs::Config.new, 7 src/cell.rs::Cell.new"}},
		// The type moves, but not all of its impl blocks. Its file and the tests in it have the calls.
		{"a type and its unit tests, first the old file back", files{"src/lib.rs": "pub mod far;\npub mod user;\n", "src/far.rs": rsNone, "src/user.rs": conf + unit("super::*")},
			[]files{{"src/user.rs": unit("super::*")}, {"src/far.rs": conf}, {"src/user.rs": conf + unit("super::*")}, {"src/far.rs": rsNone}},
			[]string{"12 open, 17 open, 6 open, 6 open, 7 open",
				"12 src/far.rs::Config.new, 17 src/far.rs::Config.load, 6 open, 6 src/far.rs::Config.new, 7 src/far.rs::Config.new",
				"17 open, 17 open, 18 open, 23 open, 28 src/far.rs::Config.load",
				"17 open, 17 src/user.rs::Config.new, 18 src/user.rs::Config.new, 23 src/user.rs::Config.new, 28 src/user.rs::Config.load"}},
		// The type changes in the same move, and nobody saves the file with the call.
		{"a type that gets another field, first the new file", beside,
			[]files{{"src/far.rs": strings.Replace(conf, "v: u8,", "v: u8, pub w: u8,", 1)}, {"src/a.rs": "pub fn make() -> crate::far::Config {\n    todo!()\n}\n"}},
			[]string{"2 src/a.rs::Config.load, 2 src/a.rs::make", "2 src/a.rs::make, 2 src/far.rs::Config.load"}},
		{"a type whose field gets another name, first the new file", beside,
			[]files{{"src/far.rs": strings.ReplaceAll(conf, "v", "w")}, {"src/a.rs": "use crate::far::Config;\npub fn make() -> Config {\n    todo!()\n}\n"}},
			[]string{"2 src/a.rs::Config.load, 2 src/a.rs::make", "2 src/a.rs::make, 2 src/far.rs::Config.load"}},
		{"a type that loses a method, first the new file", beside,
			[]files{{"src/far.rs": "pub struct Config { pub v: u8 }\nimpl Config {\n    pub fn load(&self) -> u8 {\n        self.v\n    }\n}\n"}, {"src/a.rs": "pub fn make() -> crate::far::Config {\n    todo!()\n}\n"}},
			[]string{"2 src/a.rs::Config.load, 2 src/a.rs::make", "2 src/a.rs::make, 2 src/far.rs::Config.load"}},
		{"a type, and unit tests of another one that goes", files{"src/lib.rs": "pub mod far;\npub mod user;\n", "src/far.rs": conf, "src/user.rs": conf + unit("crate::far::*")},
			[]files{{"src/far.rs": rsNone}},
			[]string{"17 open, 17 open, 18 open, 23 src/user.rs::Config.new, 28 src/user.rs::Config.load"}},
		// note.rs has two methods of the name, as cell.rs has one: only the file tells.
		{"two methods of one name in a file that is read again", files{"src/lib.rs": "pub mod cell;\npub mod draw;\npub mod gone;\npub mod note;\npub trait Styled {\n    fn style(&self) -> u8;\n}\n", "src/cell.rs": only("Cell", "    pub fn style(&self) -> u8 {\n        1\n    }\n"), "src/gone.rs": only("Gone", ""), "src/note.rs": note,
			"src/draw.rs": "pub mod user;\n", "src/draw/user.rs": "use crate::note::Note;\npub fn go() {\n    Note::new().plain().style(1);\n}\n"},
			[]files{{"src/note.rs": note + "// more\n"}, {"src/gone.rs": deleted}},
			[]string{"3 src/note.rs::Note<'a>.new, 3 src/note.rs::Note<'a>.plain, 3 src/note.rs::Note<'a>.style", ""}},
		{"a type goes, its file uses one of a library with a module like the other file", files{"src/lib.rs": "pub mod a;\npub mod b;\npub mod user;\n", "src/a.rs": conf, "src/b.rs": strings.ReplaceAll(twin, "other", "load"), "src/user.rs": "use crate::a::Config;\npub fn go(c: &Config) {\n    c.load();\n}\n"},
			[]files{{"src/a.rs": "use ext::b::Config;\npub fn rest() {}\n"}, {"src/a.rs": conf}},
			[]string{"3 open", "3 src/a.rs::Config.load"}},
		{"two functions of one name, another use line", files{"src/lib.rs": "pub mod a;\npub mod b;\npub mod user;\n", "src/a.rs": rs, "src/b.rs": rs, "src/user.rs": "use crate::a::area;\npub fn go() {\n    area(1);\n}\n"},
			[]files{{"src/user.rs": "use crate::b::area;\npub fn go() {\n    area(1);\n}\n"}, {"src/b.rs": strings.ReplaceAll(rs, "area(", "area(more: u8, ")}, {"src/user.rs": "use crate::a::area;\npub fn go() {\n    area(1);\n}\n"}},
			[]string{"3 src/b.rs::area", "", "3 src/a.rs::area"}},
		{"a method goes and comes back, a function has its name", files{"src/lib.rs": "pub mod cell;\npub mod user;\n", "src/cell.rs": cell + testTurn, "src/user.rs": "pub fn go() {\n    cells()[0].turn();\n}\n"},
			[]files{{"src/cell.rs": only("Cell", "") + testTurn}, {"src/cell.rs": cell + testTurn}, {"src/cell.rs": only("Cell", "") + testTurn}, {"src/user.rs": "pub fn go() {\n    cells()[0].turn();\n}\n// more\n"}},
			[]string{"2 open, 2 open", "2 open, 2 src/cell.rs::Cell.turn", "2 open, 2 open", ""}},
		{"csharp: two lines above overloads that are two lines apart", files{"src/T.cs": sharp(""), "src/user.cs": "class User {\n    void Go(T t) {\n        t.F(1);\n        t.F(1, 2);\n        t.F(1, 2, 3);\n    }\n}\n"},
			[]files{{"src/pad0.rs": "// more\n"}, {"src/T.cs": sharp("    //\n    //\n")}, {"src/T.cs": sharp("    //\n    //\n    //\n")}, {"src/T.cs": sharp("")}},
			[]string{"3 src/T.cs::T.F, 4 src/T.cs::T.F_L4, 5 src/T.cs::T.F_L6", "3 src/T.cs::T.F, 4 src/T.cs::T.F_L6, 5 src/T.cs::T.F_L8", "3 src/T.cs::T.F, 4 src/T.cs::T.F_L7, 5 src/T.cs::T.F_L9", "3 src/T.cs::T.F, 4 src/T.cs::T.F_L4, 5 src/T.cs::T.F_L6"}},
		{"python: two others have it, the package exports one", files{"pkg/__init__.py": "from .first import Rect\n", "pkg/first.py": rect("w"), "pkg/second.py": pyNone, "pkg/third.py": pyNone, "user.py": "from pkg import Rect\n\n\ndef go(r: Rect):\n    return r.area(1)\n"},
			[]files{{"pkg/first.py": pyNone, "pkg/second.py": rect("w"), "pkg/third.py": rect("w"), "pkg/__init__.py": "from .second import Rect\n"}, {"pkg/first.py": rect("w")}},
			[]string{"5 pkg/second.py::Rect.area", ""}},
		{"python: another name, the old one beside it, then the new one changes", files{"pkg/__init__.py": "", "pkg/first.py": rect("w"), "user.py": "from pkg import first\n\n\ndef go(r):\n    return r.area(1)\n"},
			[]files{{"pkg/first.py": area("w")}, {"pkg/first.py": area("w") + "\n\n" + rect("w")}, {"pkg/first.py": area("w, h=1") + "\n\n" + rect("w")}},
			// Nothing says what r is. With two methods of the name the call is open since #2980, as
			// in a new index.
			[]string{"5 pkg/first.py::Area.area", "5 open", ""}},
		{"go: the same", files{"go.mod": "module app\n\ngo 1.22\n", "one/one.go": goOne("One", ""), "use/user.go": "package use\n\nimport \"app/one\"\n\nfunc Use() int { return one.Make().Turn() }\n"},
			[]files{{"one/one.go": goOne("Uno", "")}, {"one/one.go": goOne("Uno", "") + goBeside}, {"one/one.go": goOne("Uno", "n ...int") + goBeside}},
			[]string{"5 one/one.go::Make, 5 one/one.go::Uno.Turn", "5 one/one.go::Make, 5 open", ""}},
		{"rust: the same", files{"src/lib.rs": "pub mod a;\npub mod user;\n", "src/a.rs": made("Config"), "src/user.rs": "use crate::a::make;\npub fn go() {\n    let c = make();\n    c.load();\n    make().load();\n}\n"},
			[]files{{"src/a.rs": made("Settings")}, {"src/a.rs": made("Settings") + conf}, {"src/a.rs": strings.ReplaceAll(made("Settings"), "load(&self)", "load(&self, x: u8)") + conf}},
			[]string{"3 src/a.rs::make, 4 src/a.rs::Settings.load, 5 src/a.rs::Settings.load, 5 src/a.rs::make", "", ""}},
		{"csharp: a class goes while a file that uses it and has a method of the same name is saved, and comes back", files{"src/Box.cs": box, "src/user.cs": useBox},
			[]files{{"src/Box.cs": deleted, "src/user.cs": useBox + "\n"}, {"src/Box.cs": box}},
			[]string{"3 open", "3 open"}},
		// The deletion reads app.rs again. Its own load is as before.
		{"rust: a type is back in its file, the new file goes, and a file that uses it has a method named like one of its", files{"src/lib.rs": "pub mod app;\npub mod user;\n", "src/user.rs": conf + inside, "src/app.rs": "use crate::user::Config;\npub struct App(u8);\nimpl App {\n    fn load(&mut self) {\n        self.0 = 0;\n    }\n}\npub fn go() -> Config {\n    Config { v: 1 }\n}\n"},
			[]files{{"src/user.rs": inner + inside}, {"src/user/inner.rs": "use super::*;\n" + conf}, {"src/user.rs": conf + inside}, {"src/user/inner.rs": deleted}},
			[]string{"6 open", "6 src/user/inner.rs::Config.load", "15 open", "15 src/user.rs::Config.load"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := make(files)
			for name, body := range tc.files {
				tree["app/"+name] = body
			}
			for i := range 6 {
				tree[fmt.Sprintf("app/src/pad%d.rs", i)] = fmt.Sprintf("pub fn pad%d() {}\n", i)
			}
			w := newStartWorkspace(t, tree, languages.NewRustExtractor(), languages.NewPythonExtractor(), languages.NewGoExtractor(), languages.NewTOMLExtractor(), languages.NewCSharpExtractor())
			links := func() string {
				var out []string
				for e := range w.store.EdgesByKind(graph.EdgeCalls) {
					if strings.HasPrefix(filepath.Base(e.FilePath), "user.") {
						to := strings.TrimPrefix(e.To, "app/")
						if graph.IsUnresolvedTarget(e.To) {
							to = "open"
						}
						out = append(out, fmt.Sprintf("%d %s", e.Line, to))
					}
				}
				slices.Sort(out)
				return strings.Join(out, ", ")
			}
			last := links()
			for i, step := range tc.steps {
				var paths []string
				for _, name := range slices.Sorted(maps.Keys(step)) {
					path := filepath.Join(w.repos[0].Path, name)
					if step[name] == deleted {
						require.NoError(t, os.Remove(path))
						paths = append(paths, path)
						continue
					}
					if step[name] == "" {
						require.NoError(t, os.Remove(path))
						_, _, err := w.mi.incrementalEvictRepoRaw("app", name)
						require.NoError(t, err)
						continue
					}
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					bumpMtime(t, path, step[name])
					paths = append(paths, path)
				}
				if len(paths) > 0 {
					_, err := w.mi.IncrementalReindexRepo("app", paths)
					require.NoError(t, err)
				}
				if tc.want[i] != "" {
					last = tc.want[i]
				}
				require.Equal(t, last, links(), "after save %d", i+1)
			}
		})
	}
}

// A call on a value that has lost its method doesn't go to a function of the name, also when
// links between repositories are looked up, which has rules of its own.
func TestRustCallsWithoutTheirMethodStayOpenAmongRepositories(t *testing.T) {
	const without, with = "pub struct Cell;\n", "pub struct Cell;\nimpl Cell {\n    pub fn turn(&self) {}\n}\n"
	for _, function := range []string{"app/src/side.rs", "lib/src/lib.rs"} {
		t.Run(function, func(t *testing.T) {
			files := map[string]string{
				"app/src/lib.rs": "pub mod cell;\npub mod side;\npub mod user;\n", "app/src/cell.rs": with, "app/src/side.rs": "// nothing\n",
				"app/src/user.rs": "extern crate lib;\nuse crate::cell::Cell;\npub fn go(cell: &Cell) { cell.turn(); }\npub fn unknown() { cells()[0].turn(); }\n",
				"lib/Cargo.toml":  "[package]\nname = \"lib\"\n", "lib/src/lib.rs": "// nothing\n",
			}
			files[function] = "pub fn turn() {}\n"
			w := newStartWorkspace(t, files, languages.NewRustExtractor(), languages.NewTOMLExtractor())
			turn := func() (to string) {
				// There is no declaration of cells() or its element type.
				// A unique method name cannot prove this second receiver.
				var unknown []string
				for _, e := range w.store.GetOutEdges("app/src/user.rs::unknown") {
					if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, "turn") {
						unknown = append(unknown, e.To)
					}
				}
				require.Len(t, unknown, 1)
				require.True(t, graph.IsUnresolvedTarget(unknown[0]), unknown[0])
				for _, e := range w.store.GetOutEdges("app/src/user.rs::go") {
					if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, "turn") {
						to += e.To
					}
				}
				return to
			}
			require.Equal(t, "app/src/cell.rs::Cell.turn", turn())
			path := filepath.Join(w.repos[0].Path, "src/cell.rs")
			for _, body := range []string{without, with} {
				bumpMtime(t, path, body)
				_, err := w.mi.IncrementalReindexRepo("app", []string{path})
				require.NoError(t, err)
				if body == with {
					require.Equal(t, "app/src/cell.rs::Cell.turn", turn())
				} else {
					require.True(t, graph.IsUnresolvedTarget(turn()), turn())
				}
			}
		})
	}
}

// The type checker for Java knows what page.all().get(0) is. The rules for names do not,
// so only its memory leads the call back to a method that has another line in its ID now.
func TestCheckedCallsAfterALineAboveTheirOverload(t *testing.T) {
	const caller, element = "app/src/User.java::User.go", "class Element {\n    private String text;\n    public String text() { return text; }\n    public Element text(String t) { return this; }\n}\n"
	w := newStartWorkspace(t, map[string]string{
		"app/src/Leaf.java":    "class Leaf {\n    public String text() { return null; }\n    public Leaf text(String t) { return this; }\n}\n",
		"app/src/Element.java": element,
		"app/src/User.java":    "class User {\n    void go(Page page) {\n        page.all().get(0).text();\n        page.all().get(0).text(\"x\");\n    }\n}\n",
	}, languages.NewJavaExtractor())
	links := func() string {
		var out []string
		for _, e := range w.store.GetOutEdges(caller) {
			if e.Kind == graph.EdgeCalls && strings.Contains(e.To, "text") {
				out = append(out, fmt.Sprintf("%d %s", e.Line, strings.TrimPrefix(e.To, "app/src/Element.java::")))
			}
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	var calls []*graph.Edge
	var open string
	for _, e := range w.store.GetOutEdges(caller) {
		if e.Kind == graph.EdgeCalls && strings.Contains(e.To, "text") {
			require.True(t, graph.IsUnresolvedTarget(e.To), e.To)
			open = e.To
			e.To, e.Origin, e.Confidence = fmt.Sprintf("app/src/Element.java::Element.text_L%d", e.Line), graph.OriginLSPResolved, 1
			calls = append(calls, e)
		}
	}
	require.Len(t, calls, 2)
	require.True(t, w.store.RemoveEdge(caller, open, graph.EdgeCalls))
	w.store.AddBatch(nil, calls)
	require.Equal(t, "3 Element.text_L3, 4 Element.text_L4", links())

	path := filepath.Join(w.repos[0].Path, "src/Element.java")
	for i, body := range []string{"\n" + element, "\n\n\n" + element, element, "\n\n" + element, "\n" + element, element} {
		bumpMtime(t, path, body)
		if i < 3 {
			_, err := w.mi.IncrementalReindexRepo("app", []string{path})
			require.NoError(t, err)
		} else {
			require.NoError(t, w.mi.GetIndexer("app").IndexFile(path))
		}
		above := strings.Index(body, "class")
		require.Equal(t, fmt.Sprintf("3 Element.text_L%d, 4 Element.text_L%d", 3+above, 4+above), links(), "after save %d", i+1)
	}
}

// The method files survive, but the field providing the receiver type
// disappears. The saved graph must make the same choices as a fresh one.
func TestOpenRustCallsBesideACheckedOneAfterADeletion(t *testing.T) {
	const cellBody = "pub struct Cell { pub fg: crate::color::Color }\n"
	files := map[string]string{
		"app/src/lib.rs":   "pub mod cell;\npub mod color;\npub mod user;\n",
		"app/src/cell.rs":  cellBody,
		"app/src/color.rs": "pub struct Color(pub u8);\nimpl Color {\n    pub fn turn(self) {}\n}\n",
		"app/src/user.rs": "use crate::cell::Cell;\npub fn go(cell: Cell) {\n    cell.fg.turn();\n    Change { by: 1 }.turn();\n    cell.fg.turn();\n    unknown().turn();\n}\n" +
			"pub struct Change { pub by: u8 }\nimpl Change {\n    pub fn turn(self) {}\n}\n",
	}
	w := newStartWorkspace(t, files, languages.NewRustExtractor())
	const caller = "app/src/user.rs::go"
	const colorTurn = "app/src/color.rs::Color.turn"
	const changeTurn = "app/src/user.rs::Change.turn"
	targets := func(store graph.Store) map[int]string {
		byLine := make(map[int]string)
		for _, e := range store.GetOutEdges(caller) {
			if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, "turn") {
				byLine[e.Line] = e.To
			}
		}
		return byLine
	}
	initial := targets(w.store)
	require.Equal(t, colorTurn, initial[3], "field-proven link must bind")
	require.Equal(t, changeTurn, initial[4], "literal-proven link must bind")
	require.Equal(t, colorTurn, initial[5], "field-proven link must bind")
	require.True(t, graph.IsUnresolvedTarget(initial[6]), initial[6])
	open := initial[6]

	gone := filepath.Join(w.repos[0].Path, "src/cell.rs")
	require.NoError(t, os.Remove(gone))
	_, err := w.mi.IncrementalReindexRepo("app", []string{gone})
	require.NoError(t, err)
	delete(files, "app/src/cell.rs")
	fresh := targets(newStartWorkspace(t, files, languages.NewRustExtractor()).store)
	require.True(t, graph.IsUnresolvedTarget(fresh[3]), "fresh field call: %v", fresh)
	require.Equal(t, changeTurn, fresh[4])
	require.True(t, graph.IsUnresolvedTarget(fresh[5]), "fresh field call: %v", fresh)
	require.Equal(t, open, fresh[6])
	require.Equal(t, fresh, targets(w.store), "a deleted field cannot prove the method's receiver")

	bumpMtime(t, gone, cellBody)
	_, err = w.mi.IncrementalReindexRepo("app", []string{gone})
	require.NoError(t, err)
	restored := targets(w.store)
	require.Equal(t, colorTurn, restored[3], "restored field evidence must rebind")
	require.Equal(t, changeTurn, restored[4])
	require.Equal(t, colorTurn, restored[5], "restored field evidence must rebind")
	require.Equal(t, open, restored[6])

	// The importer can also be explicitly saved in the deletion batch.
	user := filepath.Join(w.repos[0].Path, "src/user.rs")
	bumpMtime(t, user, files["app/src/user.rs"])
	require.NoError(t, os.Remove(gone))
	_, err = w.mi.IncrementalReindexRepo("app", []string{user, gone})
	require.NoError(t, err)
	require.Equal(t, fresh, targets(w.store))
}
