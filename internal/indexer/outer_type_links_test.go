//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
)

// ownerLinks lists the member_of links of the members recorded in files.
func (r *linkRepo) ownerLinks(files ...string) []string {
	var out []string
	for e := range r.store.EdgesByKind(graph.EdgeMemberOf) {
		file := strings.TrimPrefix(e.FilePath, "repo/")
		if len(files) > 0 && !slices.Contains(files, file) {
			continue
		}
		to := strings.TrimPrefix(e.To, "repo/")
		if graph.IsUnresolvedTarget(e.To) {
			to = "open " + graph.UnresolvedName(e.To)
		}
		out = append(out, fmt.Sprintf("%s -> %s %s %s %v", strings.TrimPrefix(e.From, "repo/"), to, e.Origin, e.Tier, e.Confidence))
	}
	slices.Sort(out)
	return out
}

// saveFile writes one file and indexes only that one, as a hook on a save does.
func (r *linkRepo) saveFile(changed map[string]string) {
	r.t.Helper()
	for name, content := range changed {
		r.files[name] = content
		r.write(name)
		require.NoError(r.t, r.mi.GetIndexer("repo").IndexFile(filepath.Join(r.root, name)))
	}
}

// ownerOf is what the member is linked to: a node's ID, or "open" and the name.
func (r *linkRepo) ownerOf(member string) string {
	r.t.Helper()
	var owners []string
	for e := range r.store.EdgesByKind(graph.EdgeMemberOf) {
		if e.From != "repo/"+member {
			continue
		}
		if r.store.GetNode(e.To) == nil {
			owners = append(owners, "open")
		} else {
			owners = append(owners, strings.TrimPrefix(e.To, "repo/"))
		}
	}
	require.Len(r.t, owners, 1, member)
	return owners[0]
}

func rustOwnerFiles(changed map[string]string) map[string]string {
	files := map[string]string{
		"app/Cargo.toml":    "[package]\nname = \"app\"\nversion = \"0.1.0\"\n",
		"app/src/lib.rs":    "pub mod types;\npub mod ops;\npub mod other;\n",
		"app/src/types.rs":  "pub struct Queue { pub n: u8 }\n",
		"app/src/other.rs":  "pub struct Other;\n",
		"app/src/ops.rs":    "use crate::types::Queue;\nimpl Queue {\n    pub const MAX: u8 = 3;\n    pub fn push(&self) -> u8 { self.n }\n}\n",
		"app/src/aside.rs":  "pub fn aside() -> u8 { 1 }\n",
		"util/Cargo.toml":   "[package]\nname = \"util\"\nversion = \"0.1.0\"\n",
		"util/src/lib.rs":   "pub fn noop() {}\n",
		"util/src/queue.rs": "pub fn later() {}\n",
	}
	maps.Copy(files, changed)
	return files
}

func TestRustMethodsBelongToTheTypeInAnotherFile(t *testing.T) {
	const push = " { pub fn push(&self) {} }\n"
	for name, tc := range map[string]struct {
		files map[string]string
		// member defaults to app/src/ops.rs::Queue.push
		member, want string
	}{
		"use":                       {files: map[string]string{"app/src/ops.rs": "use crate::types::Queue;\nimpl Queue" + push}, want: "app/src/types.rs::Queue"},
		"use in a group":            {files: map[string]string{"app/src/ops.rs": "use crate::{other::Other, types::{self, Queue}};\nimpl Queue" + push}, want: "app/src/types.rs::Queue"},
		"use super":                 {files: map[string]string{"app/src/ops.rs": "use super::types::Queue;\nimpl Queue" + push}, want: "app/src/types.rs::Queue"},
		"glob":                      {files: map[string]string{"app/src/ops.rs": "use crate::types::*;\nimpl Queue" + push}, want: "app/src/types.rs::Queue"},
		"child module, use super":   {files: map[string]string{"app/src/ops.rs": "", "app/src/types/ops.rs": "use super::*;\nimpl Queue" + push}, member: "app/src/types/ops.rs::Queue.push", want: "app/src/types.rs::Queue"},
		"path":                      {files: map[string]string{"app/src/ops.rs": "impl crate::types::Queue" + push}, member: "app/src/ops.rs::crate::types::Queue.push", want: "app/src/types.rs::Queue"},
		"path through a module":     {files: map[string]string{"app/src/ops.rs": "use crate::types;\nimpl types::Queue" + push}, member: "app/src/ops.rs::types::Queue.push", want: "app/src/types.rs::Queue"},
		"another name":              {files: map[string]string{"app/src/ops.rs": "use crate::types::Queue as Line;\nimpl Line" + push}, member: "app/src/ops.rs::Line.push", want: "app/src/types.rs::Queue"},
		"generic":                   {files: map[string]string{"app/src/types.rs": "pub struct Queue<T> { n: T }\n", "app/src/ops.rs": "use crate::types::Queue;\nimpl<T> Queue<T>" + push}, member: "app/src/ops.rs::Queue<T>.push", want: "app/src/types.rs::Queue"},
		"enum":                      {files: map[string]string{"app/src/types.rs": "pub enum Queue { A, B }\n"}, want: "app/src/types.rs::Queue"},
		"constant":                  {member: "app/src/ops.rs::Queue.MAX", want: "app/src/types.rs::Queue"},
		"module in the file":        {files: map[string]string{"app/src/ops.rs": "mod inner {\n    use crate::types::Queue;\n    impl Queue" + push + "}\n"}, want: "app/src/types.rs::Queue"},
		"re-exported":               {files: map[string]string{"app/src/types.rs": "mod queue;\npub use queue::Queue;\n", "app/src/types/queue.rs": "pub struct Queue;\n"}, want: "app/src/types/queue.rs::Queue"},
		"re-exported twice":         {files: map[string]string{"app/src/ops.rs": "use crate::prelude::Queue;\nimpl Queue" + push, "app/src/prelude.rs": "pub use crate::types::{self, Queue};\n", "app/src/types.rs": "mod queue;\npub use queue::*;\n", "app/src/types/queue.rs": "pub struct Queue;\n"}, want: "app/src/types/queue.rs::Queue"},
		"re-exported from the root": {files: map[string]string{"app/src/ops.rs": "use crate::Queue;\nimpl Queue" + push, "app/src/lib.rs": "pub mod types;\npub mod ops;\npub use types::Queue;\n"}, want: "app/src/types.rs::Queue"},
		"the module decides between two": {
			files: map[string]string{"app/src/other.rs": "pub struct Queue;\n"}, want: "app/src/types.rs::Queue"},
		"a trait for a type of another crate": {
			files:  map[string]string{"util/src/lib.rs": "use app::types::Queue;\npub trait Push { fn push(&self); }\nimpl Push for Queue { fn push(&self) {} }\n"},
			member: "util/src/lib.rs::Queue.push", want: "app/src/types.rs::Queue"},

		"an associated type of the name": {
			files: map[string]string{"app/src/types.rs": "pub struct Queue;\npub struct Line;\npub trait Holds { type Queue; }\nimpl Holds for Line { type Queue = Queue; }\n"}, want: "app/src/types.rs::Queue"},

		"an associated type in the own file": {
			files: map[string]string{"app/src/ops.rs": "use crate::types::Queue;\npub struct Line;\npub trait Holds { type Queue; }\nimpl Holds for Line { type Queue = Queue; }\nimpl Queue" + push}, want: "app/src/types.rs::Queue"},
		"a library type with the name of an associated type in the own file": {
			files: map[string]string{"app/src/ops.rs": "use std::io::Queue;\npub struct Line;\npub trait Holds { type Queue; }\nimpl Holds for Line { type Queue = Queue; }\npub trait P { fn push(&self); }\nimpl P for Queue { fn push(&self) {} }\n"}, want: "open"},
		"two impl blocks on a line": {
			files: map[string]string{"app/src/ops.rs": "use crate::{types::Queue, other::Other}; impl Queue { pub fn push(&self) {} } impl Other { pub fn pop(&self) {} }\n"}, want: "app/src/types.rs::Queue"},

		"a library with the name of a module": {
			files: map[string]string{"app/src/http.rs": "pub struct Queue;\n", "app/src/ops.rs": "use http::Queue;\npub trait P { fn push(&self); }\nimpl P for Queue { fn push(&self) {} }\n"}, want: "open"},
		"the module re-exports a type of a library": {
			files: map[string]string{"app/src/types.rs": "pub use heapless::Queue;\n", "app/src/other.rs": "pub struct Queue;\n"}, want: "open"},
		"the root re-exports a type of a library, a private module has another": {
			files: map[string]string{"app/src/ops.rs": "use crate::Queue;\npub trait P { fn push(&self); }\nimpl P for Queue { fn push(&self) {} }\n", "app/src/lib.rs": "pub mod ops;\nmod imp;\npub use heapless::Queue;\n", "app/src/imp.rs": "struct Queue;\n", "app/src/types.rs": ""}, want: "open"},
		"the module does not re-export it": {
			files: map[string]string{"app/src/types.rs": "mod queue;\n", "app/src/types/queue.rs": "pub struct Queue;\n"}, want: "open"},
		"re-exports in a circle": {
			files: map[string]string{"app/src/types.rs": "pub use crate::other::Queue;\n", "app/src/other.rs": "pub use crate::types::Queue;\n", "app/src/aside.rs": "pub struct Queue;\n"}, want: "open"},
		"the re-export decides between two": {
			files: map[string]string{"app/src/types.rs": "mod a;\nmod b;\npub use a::Queue;\n", "app/src/types/a.rs": "pub struct Queue;\n", "app/src/types/b.rs": "pub struct Queue;\n"}, want: "app/src/types/a.rs::Queue"},
		"two for the same path":           {files: map[string]string{"app/src/types/mod.rs": "pub struct Queue;\n"}, want: "open"},
		"a type of the standard library":  {files: map[string]string{"app/src/ops.rs": "use std::collections::Queue;\npub trait P { fn push(&self); }\nimpl P for Queue { fn push(&self) {} }\n"}, want: "open"},
		"a type of a library":             {files: map[string]string{"app/src/ops.rs": "use serde_json::Queue;\npub trait P { fn push(&self); }\nimpl P for Queue { fn push(&self) {} }\n"}, want: "open"},
		"a path into a library":           {files: map[string]string{"app/src/ops.rs": "pub trait P { fn push(&self); }\nimpl P for std::vec::Queue { fn push(&self) {} }\n"}, member: "app/src/ops.rs::std::vec::Queue.push", want: "open"},
		"no use, so one of the prelude":   {files: map[string]string{"app/src/ops.rs": "pub trait P { fn push(&self); }\nimpl P for Queue { fn push(&self) {} }\n"}, want: "open"},
		"a glob of another module":        {files: map[string]string{"app/src/ops.rs": "use crate::other::*;\npub trait P { fn push(&self); }\nimpl P for Queue { fn push(&self) {} }\n"}, want: "open"},
		"a type parameter with that name": {files: map[string]string{"app/src/ops.rs": "use crate::types::*;\npub trait P { fn push(&self); }\nimpl<Queue> P for Queue { fn push(&self) {} }\n"}, want: "open"},
		"a function of that name":         {files: map[string]string{"app/src/types.rs": "pub fn Queue() {}\n"}, want: "open"},
	} {
		t.Run(name, func(t *testing.T) {
			files := rustOwnerFiles(tc.files)
			maps.DeleteFunc(files, func(_, content string) bool { return content == "" })
			member := tc.member
			if member == "" {
				member = "app/src/ops.rs::Queue.push"
			}
			require.Equal(t, tc.want, newLinkRepo(t, files).ownerOf(member))
		})
	}
}

func swiftOwnerFiles(changed map[string]string) map[string]string {
	files := map[string]string{
		"Package.swift":               "// swift-tools-version: 6.0\n",
		"Sources/App/Queue.swift":     "public struct Queue {\n    var n: Int\n}\n",
		"Sources/App/Queue+Ops.swift": "extension Queue {\n    init(from other: Int) { n = other }\n    func push() -> Int { return n }\n    var twice: Int { return n * 2 }\n}\n",
		"Sources/App/Other.swift":     "public struct Other {}\n",
		"Sources/App/Aside.swift":     "func aside() -> Int { return 1 }\n",
	}
	maps.Copy(files, changed)
	return files
}

func TestSwiftMembersBelongToTheTypeInAnotherFile(t *testing.T) {
	const ops = "Sources/App/Queue+Ops.swift"
	for name, tc := range map[string]struct {
		files        map[string]string
		member, want string
	}{
		"method":      {member: "Queue.push", want: "Sources/App/Queue.swift::Queue"},
		"property":    {member: "Queue.twice", want: "Sources/App/Queue.swift::Queue"},
		"initializer": {member: "Queue.<init>", want: "Sources/App/Queue.swift::Queue"},
		"protocol":    {files: map[string]string{"Sources/App/Queue.swift": "protocol Queue {\n    func pop()\n}\n"}, member: "Queue.push", want: "Sources/App/Queue.swift::Queue"},
		"nested type": {
			files:  map[string]string{"Sources/App/Queue.swift": "struct Box {\n    struct Queue {\n        var n: Int\n    }\n}\n", ops: "extension Box.Queue {\n    func push() {}\n}\n"},
			member: "Queue.push", want: "Sources/App/Queue.swift::Queue"},
		"the outer type decides between two": {
			files:  map[string]string{"Sources/App/Other.swift": "struct Box {\n    struct Queue {}\n}\n"},
			member: "Queue.push", want: "Sources/App/Queue.swift::Queue"},

		"nested in an extension": {
			files:  map[string]string{"Sources/App/Queue.swift": "extension Box {\n    struct Queue {}\n}\n", ops: "extension Box.Queue {\n    func push() {}\n}\n"},
			member: "Queue.push", want: "Sources/App/Queue.swift::Queue"},
		"the own module decides between two": {
			files:  map[string]string{"Sources/Model/Queue.swift": "public struct Queue {}\n", ops: "import Model\nextension Queue {\n    func push() {}\n}\n"},
			member: "Queue.push", want: "Sources/App/Queue.swift::Queue"},
		"an imported module": {
			files:  map[string]string{"Sources/App/Queue.swift": "", "Sources/Model/Queue.swift": "struct Queue {}\n", ops: "@testable import Model\nextension Queue {\n    func push() {}\n}\n"},
			member: "Queue.push", want: "Sources/Model/Queue.swift::Queue"},
		"folders of one app": {
			files:  map[string]string{"Package.swift": "", "Sources/App/Queue.swift": "", "Sources/Model/Queue.swift": "struct Queue {}\n"},
			member: "Queue.push", want: "Sources/Model/Queue.swift::Queue"},

		"not public in an imported module": {
			files:  map[string]string{"Sources/App/Queue.swift": "", "Sources/Model/Queue.swift": "struct Queue {}\n", ops: "import Model\nextension Queue {\n    func push() {}\n}\n"},
			member: "Queue.push", want: "open"},
		"a package next to the app": {
			files:  map[string]string{"Package.swift": "", "Sources/App/Queue.swift": "", "Packages/Model/Package.swift": "// swift-tools-version: 6.0\n", "Packages/Model/Sources/Model/Queue.swift": "public struct Queue {}\n"},
			member: "Queue.push", want: "open"},
		"a module that is not imported": {
			files:  map[string]string{"Sources/App/Queue.swift": "", "Sources/Model/Queue.swift": "public struct Queue {}\n", ops: "import Foundation\nextension Queue {\n    func push() {}\n}\n"},
			member: "Queue.push", want: "open"},
		"private in another file":      {files: map[string]string{"Sources/App/Queue.swift": "private struct Queue {}\n"}, member: "Queue.push", want: "open"},
		"two types":                    {files: map[string]string{"Sources/App/Other.swift": "struct Queue {}\n"}, member: "Queue.push", want: "open"},
		"no such type":                 {files: map[string]string{"Sources/App/Queue.swift": "struct Line {}\n"}, member: "Queue.push", want: "open"},
		"only a nested one, not named": {files: map[string]string{"Sources/App/Queue.swift": "struct Box {\n    struct Queue {}\n}\n"}, member: "Queue.push", want: "open"},
		"a function of that name":      {files: map[string]string{"Sources/App/Queue.swift": "func Queue() {}\n"}, member: "Queue.push", want: "open"},
	} {
		t.Run(name, func(t *testing.T) {
			files := swiftOwnerFiles(tc.files)
			maps.DeleteFunc(files, func(_, content string) bool { return content == "" })
			require.Equal(t, tc.want, newLinkRepo(t, files).ownerOf(ops+"::"+tc.member))
		})
	}
}

// Whatever is saved, and in which order, the members end where a new index of
// the same files puts them.
func TestSavesKeepMembersWithTheTypeInAnotherFile(t *testing.T) {
	type files = map[string]string
	const (
		rType, rOps, rOther, rAside = "app/src/types.rs", "app/src/ops.rs", "app/src/other.rs", "app/src/aside.rs"
		sType, sOps, sOther, sAside = "Sources/App/Queue.swift", "Sources/App/Queue+Ops.swift", "Sources/App/Other.swift", "Sources/App/Aside.swift"
	)
	rust, swift := rustOwnerFiles(nil), swiftOwnerFiles(nil)
	reexport := "mod queue;\npub use queue::Queue;\n"
	for _, tc := range []struct {
		name  string
		start files
		steps []files
	}{
		{"rust/type saved", rust, []files{{rType: "// note\n" + rust[rType]}}},
		{"rust/methods saved", rust, []files{{rOps: "// note\n" + rust[rOps]}}},
		{"rust/another file saved", rust, []files{{rAside: "// note\n" + rust[rAside]}}},
		{"rust/type goes and comes back", rust, []files{{rType: "// gone\n"}, {rAside: "// note\n" + rust[rAside]}, {rType: rust[rType]}}},
		{"rust/type file deleted and restored", rust, []files{{rType: ""}, {rType: rust[rType]}}},
		{"rust/type renamed", rust, []files{{rType: "pub struct Line { pub n: u8 }\n"}, {rOps: strings.ReplaceAll(rust[rOps], "Queue", "Line")}}},
		{"rust/methods renamed first", rust, []files{{rOps: strings.ReplaceAll(rust[rOps], "Queue", "Line")}, {rType: "pub struct Line { pub n: u8 }\n"}}},
		{"rust/a second type of the path comes and goes", rust, []files{{"app/src/types/mod.rs": "pub struct Queue;\n"}, {rOps: "// note\n" + rust[rOps]}, {"app/src/types/mod.rs": ""}}},
		{"rust/the first of two goes", rust, []files{{"app/src/types/mod.rs": "pub struct Queue;\n"}, {rType: "// gone\n"}}},
		{"rust/a type elsewhere", rust, []files{{rOther: "pub struct Queue;\n"}, {rType: "// gone\n"}, {rOther: "pub struct Other;\n"}, {rType: rust[rType]}}},
		{"rust/moved behind a re-export at once", rust, []files{{rType: reexport, "app/src/types/queue.rs": rust[rType]}}},
		{"rust/moved, new file first", rust, []files{{"app/src/types/queue.rs": rust[rType]}, {rType: reexport}}},
		{"rust/moved, old file first", rust, []files{{rType: reexport}, {"app/src/types/queue.rs": rust[rType]}}},
		{"rust/only the re-export goes and comes back", rustOwnerFiles(files{rType: reexport, "app/src/types/queue.rs": rust[rType]}), []files{
			{rType: "mod queue;\n"}, {rAside: "// note\n" + rust[rAside]}, {rType: reexport}}},
		{"rust/only the glob re-export goes and comes back", rustOwnerFiles(files{rType: "mod queue;\npub use queue::*;\n", "app/src/types/queue.rs": rust[rType]}), []files{
			{rType: "mod queue;\n"}, {rAside: "// note\n" + rust[rAside]}, {rType: "mod queue;\npub use queue::*;\n"}}},
		{"rust/the glob re-export names another module", rustOwnerFiles(files{rType: "mod a;\nmod b;\npub use a::*;\n", "app/src/types/a.rs": rust[rType], "app/src/types/b.rs": rust[rType]}), []files{
			{rType: "mod a;\nmod b;\npub use b::*;\n"}, {rType: "mod a;\nmod b;\npub use a::*;\n"}}},
		{"rust/the inner transitive glob is removed and restored", rustOwnerFiles(files{
			"app/src/lib.rs": "pub mod types;\npub use types::*;\npub mod ops;\npub mod other;\n",
			rType:            "mod queue;\npub use queue::*;\n", "app/src/types/queue.rs": rust[rType],
			rOps: strings.Replace(rust[rOps], "crate::types::Queue", "crate::Queue", 1),
		}), []files{{rType: "mod queue;\n"}, {rType: "mod queue;\npub use queue::*;\n"}}},
		{"rust/the file with a glob re-export is deleted and restored", rustOwnerFiles(files{rType: "mod queue;\npub use queue::*;\n", "app/src/types/queue.rs": rust[rType]}), []files{
			{rType: ""}, {rType: "mod queue;\npub use queue::*;\n"}}},
		{"rust/a first grouped glob re-export appears", rustOwnerFiles(files{rType: "mod queue;\n", "app/src/types/queue.rs": rust[rType] + "pub struct Line;\n"}), []files{
			{rType: "mod queue;\npub use queue::{*, Line};\n"}, {rType: "mod queue;\npub use queue::{Line, *};\n"}}},
		{"rust/the re-export names another module", rustOwnerFiles(files{rType: "mod a;\nmod b;\npub use a::Queue;\n", "app/src/types/a.rs": rust[rType], "app/src/types/b.rs": rust[rType]}), []files{
			{rType: "mod a;\nmod b;\npub use b::Queue;\n"}, {rType: "mod a;\nmod b;\npub use heapless::Queue;\n"}}},
		{"rust/use names a library, then the type", rust, []files{
			{rOps: strings.Replace(rust[rOps], "crate::types", "serde_json", 1)}, {rOps: rust[rOps]}}},
		{"rust/use names the standard library", rust, []files{
			{rOps: strings.Replace(rust[rOps], "crate::types", "std::io", 1)}, {rOps: rust[rOps]}}},
		{"rust/use names another type", rustOwnerFiles(files{rOther: "pub struct Queue;\n"}), []files{
			{rOps: strings.Replace(rust[rOps], "types", "other", 1)}, {rOps: rust[rOps]}}},
		{"rust/type declared next to the methods", rust, []files{{rOps: "pub struct Queue { n: u8 }\n" + rust[rOps], rType: "// gone\n"}, {rOps: rust[rOps], rType: rust[rType]}}},
		{"rust/a second type leaves its inner module", rustOwnerFiles(files{"app/src/types/mod.rs": "pub mod inner {\n    pub struct Queue;\n}\n"}), []files{
			{"app/src/types/mod.rs": "pub struct Queue;\n"}, {"app/src/types/mod.rs": "pub mod inner {\n    pub struct Queue;\n}\n"}}},
		{"rust/type moves and an associated type takes its ID", rustOwnerFiles(files{rType: "mod queue;\npub use queue::*;\npub struct Queue;\npub struct Line;\npub trait Holds { type Queue; }\nimpl Holds for Line { type Queue = Queue; }\n", "app/src/types/queue.rs": "// empty\n"}), []files{
			{rType: "mod queue;\npub use queue::*;\npub struct Line;\npub trait Holds { type Queue; }\nimpl Holds for Line { type Queue = Queue; }\n", "app/src/types/queue.rs": "pub struct Queue;\n"}}},
		{"rust/two inner modules swap places", rustOwnerFiles(files{rType: "pub mod a {\n    pub struct Queue;\n}\npub mod b {\n    pub struct Queue;\n}\n", rOps: strings.Replace(rust[rOps], "types", "types::a", 1)}), []files{
			{rType: "pub mod b {\n    pub struct Queue;\n}\npub mod a {\n    pub struct Queue;\n}\n", rOps: "// note\n" + strings.Replace(rust[rOps], "types", "types::a", 1)}}},

		{"swift/type saved", swift, []files{{sType: "// note\n" + swift[sType]}}},
		{"swift/methods saved", swift, []files{{sOps: "// note\n" + swift[sOps]}}},
		{"swift/another file saved", swift, []files{{sAside: "// note\n" + swift[sAside]}}},
		{"swift/type goes and comes back", swift, []files{{sType: "// gone\n"}, {sAside: "// note\n" + swift[sAside]}, {sType: swift[sType]}}},
		{"swift/type file deleted and restored", swift, []files{{sType: ""}, {sType: swift[sType]}}},
		{"swift/type renamed", swift, []files{{sType: strings.ReplaceAll(swift[sType], "Queue", "Line")}, {sOps: strings.ReplaceAll(swift[sOps], "Queue", "Line")}}},
		{"swift/a second type comes and goes", swift, []files{{sOther: "struct Queue {}\n"}, {sOps: "// note\n" + swift[sOps]}, {sOther: swift[sOther]}}},
		{"swift/the first of two goes", swift, []files{{sOther: "struct Queue {}\n"}, {sType: "// gone\n"}}},
		{"swift/moved at once", swift, []files{{sType: "// gone\n", sOther: swift[sType]}}},
		{"swift/moved, new file first", swift, []files{{sOther: swift[sType]}, {sType: "// gone\n"}}},
		{"swift/moved, old file first", swift, []files{{sType: "// gone\n"}, {sOther: swift[sType]}}},
		{"swift/extension names a nested type", swiftOwnerFiles(files{sOther: "struct Box {\n    struct Queue {}\n}\n"}), []files{
			{sOps: strings.Replace(swift[sOps], "Queue", "Box.Queue", 1)}, {sOps: swift[sOps]}}},
		{"swift/a nested one becomes a second type", swiftOwnerFiles(files{sOther: "struct Box {\n    struct Queue {}\n}\n"}), []files{
			{sOther: "struct Queue {}\n"}, {sOther: "struct Box {\n    struct Queue {}\n}\n"}}},
		{"swift/a nested one becomes a second type, all at once", swiftOwnerFiles(files{sOther: "struct Box {\n    struct Queue {}\n}\n"}), []files{
			{sOther: "struct Queue {}\n", sOps: "// note\n" + swift[sOps]}}},
		{"swift/type becomes private", swift, []files{{sType: strings.Replace(swift[sType], "public", "private", 1)}, {sType: swift[sType]}}},
		{"swift/a second type stops being private", swiftOwnerFiles(files{sOther: "private struct Queue {}\n"}), []files{{sOther: "struct Queue {}\n"}, {sOther: "private struct Queue {}\n"}}},
		{"swift/a type of another module stops being public", files{"Package.swift": swift["Package.swift"], "Sources/Model/Queue.swift": swift[sType], sOps: "import Model\n" + swift[sOps]}, []files{
			{"Sources/Model/Queue.swift": strings.Replace(swift[sType], "public ", "", 1)}, {"Sources/Model/Queue.swift": swift[sType]}}},
		{"swift/the import comes and goes", files{"Package.swift": swift["Package.swift"], "Sources/Model/Queue.swift": swift[sType], sOps: swift[sOps]}, []files{{sOps: "import Model\n" + swift[sOps]}, {sOps: swift[sOps]}}},
		{"swift/type becomes a nested one", swift, []files{{sType: "struct Box {\n    struct Queue {\n        var n: Int\n    }\n}\n"}, {sType: swift[sType]}}},
	} {
		save := func(t *testing.T, save func(*linkRepo, map[string]string)) {
			t.Parallel()
			r := newLinkRepo(t, tc.start)
			for i, step := range tc.steps {
				save(r, step)
				require.Equal(t, newLinkRepo(t, r.files).ownerLinks(), r.ownerLinks(), "after save %d", i+1)
			}
		}
		t.Run(tc.name, func(t *testing.T) { save(t, (*linkRepo).save) })
		if !slices.ContainsFunc(tc.steps, func(step files) bool { return len(step) > 1 || slices.Contains(slices.Collect(maps.Values(step)), "") }) {
			t.Run(tc.name+", file by file", func(t *testing.T) { save(t, (*linkRepo).saveFile) })
		}
	}
}

// A save that leaves the types alone does not look for them: the file with the
// members takes over the links it had, and the one with the type opens none.
func TestSaveThatKeepsTheTypeDoesNotLookForIt(t *testing.T) {
	for name, tc := range map[string]struct {
		files                  map[string]string
		typ, ops, bare, second string
	}{
		"rust": {rustOwnerFiles(map[string]string{
			// Two declarations of one name: the ID of the second has its line.
			"app/src/types.rs": "pub struct Queue;\n#[cfg(unix)]\npub struct Pair;\n#[cfg(windows)]\npub struct Pair;\n",
			"app/src/other.rs": "pub struct Pair;\n",
			"app/src/bare.rs":  "impl crate::types::Queue {}\n",
			"app/src/aside.rs": "impl crate::other::Pair {\n    pub fn swap(&self) {}\n}\n",
			"app/src/ops.rs":   "impl crate::types::Queue {\n    pub const MAX: u8 = 3;\n    pub fn push(&self) {}\n}\n"}), "app/src/types.rs", "app/src/ops.rs", "app/src/bare.rs", "pub struct Queue;\n"},
		"swift": {swiftOwnerFiles(map[string]string{"Sources/App/Bare.swift": "extension Queue {}\n"}), "Sources/App/Queue.swift", "Sources/App/Queue+Ops.swift", "Sources/App/Bare.swift", "struct Queue {}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zapcore.InfoLevel)
			r := newLinkRepo(t, tc.files)
			r.mi.logger = zap.New(core)
			r.mi.GetIndexer("repo").SetResolverLogger(r.mi.logger)
			looked := func(file, content string) (pending int64) {
				r.save(map[string]string{file: content})
				for _, entry := range logs.TakeAll() {
					if entry.Message == "resolver: incremental files phases" {
						pending += entry.ContextMap()["pending"].(int64)
					}
				}
				return pending
			}
			require.Zero(t, looked(tc.typ, "// note\n"+tc.files[tc.typ]))
			// The type itself may be named in the file. That is not about the members.
			require.Equal(t, looked(tc.bare, "// note\n"+tc.files[tc.bare]), looked(tc.ops, "// note\n"+tc.files[tc.ops]))
			// Without a store, any read would panic.
			kept := r.store.GetFileNodes("repo/" + tc.typ)
			evicted := make(map[string]struct{})
			for _, n := range kept {
				evicted[n.ID] = struct{}{}
			}
			require.Empty(t, newGoTypeOwners(nil, evicted, kept, kept).membersOfNamesakes())

			second := path.Join(path.Dir(tc.typ), "second"+path.Ext(tc.typ))
			require.NotZero(t, looked(second, tc.second), "a second type of the name")
		})
	}
}
