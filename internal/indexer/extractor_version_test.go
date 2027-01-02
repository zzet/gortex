//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/parser/languages"
)

// TestStaleLangsDetection proves both extractor-version precision and the
// global post-extraction policy epoch: new or behind language versions restage
// only their language, while a missing or behind global epoch restages every
// real current language. An empty baseline remains fail-inert.
func TestStaleLangsDetection(t *testing.T) {
	t.Run("go_bare_parent_upgrade", func(t *testing.T) {
		old := snapshotJSON(t, map[string]int{"go": 24})
		if got, want := ExtractorVersionStaleLangs(old), []string{"go"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("previous Go hierarchy extraction must restage only Go: got %v, want %v", got, want)
		}
	})
	t.Run("zero_initialized_go_declaration_upgrade", func(t *testing.T) {
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, map[string]int{"go": 3})); !reflect.DeepEqual(got, []string{"go"}) {
			t.Fatalf("previous Go extraction must restage only Go: %v", got)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil)); len(got) != 0 {
			t.Fatalf("current extraction must remain stable: %v", got)
		}
	})

	t.Run("contract_detection_upgrade", func(t *testing.T) {
		old := snapshotJSON(t, map[string]int{"go": 4, "typescript": 2})
		if got, want := ExtractorVersionStaleLangs(old), []string{"go", "typescript"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("previous contract extraction must restage only Go and TypeScript: got %v, want %v", got, want)
		}
	})

	t.Run("thrift_namespace_upgrade", func(t *testing.T) {
		old := snapshotJSON(t, nil, "thrift")
		if got, want := ExtractorVersionStaleLangs(old), []string{"thrift"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("previous Thrift extraction must restage only Thrift: got %v, want %v", got, want)
		}
		if got, want := merkleSaltFor("x.thrift"), "_post_extraction_policy@2|thrift@2"; got != want {
			t.Errorf("Thrift extractor salt = %q, want %q", got, want)
		}
	})

	t.Run("missing_annotation_sites", func(t *testing.T) {
		old := snapshotJSON(t, map[string]int{"csharp": 31, "kotlin": 7, "rust": 17, "swift": 6})
		want := []string{"csharp", "kotlin", "rust", "swift"}
		if got := ExtractorVersionStaleLangs(old); !reflect.DeepEqual(got, want) {
			t.Errorf("stale languages before annotation fixes = %v, want %v", got, want)
		}
	})

	t.Run("rust_asserted_fields_upgrade", func(t *testing.T) {
		old := snapshotJSON(t, map[string]int{"rust": 3, "toml": 2})
		if got, want := ExtractorVersionStaleLangs(old), []string{"rust", "toml"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("previous assertion field extraction must restage Rust and TOML: got %v, want %v", got, want)
		}
	})

	t.Run("rust_standard_arc_upgrade", func(t *testing.T) {
		old := snapshotJSON(t, map[string]int{"rust": 4})
		if got, want := ExtractorVersionStaleLangs(old), []string{"rust"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("previous standard Arc extraction must restage Rust: got %v, want %v", got, want)
		}
	})

	t.Run("rust_parameter_receiver_upgrade", func(t *testing.T) {
		old := snapshotJSON(t, map[string]int{"rust": 16})
		if got, want := ExtractorVersionStaleLangs(old), []string{"rust"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("previous Rust parameter extraction must restage Rust: got %v, want %v", got, want)
		}
	})

	t.Run("only_behind_langs", func(t *testing.T) {
		stored := map[string]int{"go": 1, "python": 2, "ruby": 1}
		current := map[string]int{"go": 2, "python": 2, "ruby": 1, "rust": 3, "lua": 1}
		got := staleLangsBetween(stored, current)
		// go is behind (1<2); python/ruby are current. rust is absent from
		// stored, which means the snapshot's binary tracked no version for
		// it — the implicit baseline 1 — so a current version of 3 IS a
		// bump and must be flagged. lua is absent too but sits at the
		// baseline itself, so there is nothing to re-extract.
		if want := []string{"go", "rust"}; !reflect.DeepEqual(got, want) {
			t.Errorf("staleLangsBetween = %v, want %v", got, want)
		}
	})

	t.Run("no_baseline_reports_nothing", func(t *testing.T) {
		// Absent provenance means "unknown", not "everything is behind".
		if got := staleLangsBetween(nil, extractorVersionsSnapshot()); got != nil {
			t.Errorf("nil baseline = %v, want nil", got)
		}
		if got := staleLangsBetween(map[string]int{}, extractorVersionsSnapshot()); got != nil {
			t.Errorf("empty baseline = %v, want nil", got)
		}
	})

	t.Run("retired_language_is_not_compared", func(t *testing.T) {
		// A language the salt map no longer tracks has no current
		// version to compare against, so it is dropped rather than
		// flagged forever.
		stored := map[string]int{"go": 3, "retired": 9}
		if got := staleLangsBetween(stored, map[string]int{"go": 3}); got != nil {
			t.Errorf("retired language = %v, want nil", got)
		}
	})

	t.Run("markdown_relative_link_upgrade", func(t *testing.T) {
		for _, rel := range []string{"docs/a.md", "docs/b.mdx"} {
			if got := ExtractorLangForFile(rel); got != "markdown" {
				t.Fatalf("ExtractorLangForFile(%q) = %q, want markdown", rel, got)
			}
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, map[string]int{"markdown": 1})); !reflect.DeepEqual(got, []string{"markdown"}) {
			t.Fatalf("Markdown extracted before path-link marking must restage only Markdown: %v", got)
		}
	})

	t.Run("dotenv_template_files_follow_dotenv_version", func(t *testing.T) {
		// .env.example and other .env.* files take their extension from the
		// suffix, yet they are dotenv files: a dotenv bump must re-extract
		// them like .env and prod.env.
		want := merkleSaltFor("svc/.env")
		for _, path := range []string{"svc/.env", "svc/.env.example", "svc/.env.local", "deploy/prod.env"} {
			if got := ExtractorLangForFile(path); got != "dotenv" {
				t.Errorf("ExtractorLangForFile(%s) = %q, want dotenv", path, got)
			}
			if got := merkleSaltFor(path); got != want {
				t.Errorf("merkleSaltFor(%s) = %q, want %q", path, got, want)
			}
		}
		for _, path := range []string{"config.yaml.example", "docs/env.example"} {
			if got := ExtractorLangForFile(path); got == "dotenv" {
				t.Errorf("ExtractorLangForFile(%s) = dotenv, want no dotenv tracking", path)
			}
		}
	})

	t.Run("orgmode_relative_file_link_upgrade", func(t *testing.T) {
		if got := ExtractorLangForFile("notes/plan.org"); got != "orgmode" {
			t.Fatalf("ExtractorLangForFile(notes/plan.org) = %q, want orgmode", got)
		}
		// Stores indexed before Org was versioned carry no orgmode key, so
		// their Org files re-extract once and pick up resolved file links.
		previous := extractorVersionsSnapshot()
		delete(previous, "orgmode")
		if got := staleLangsBetween(previous, extractorVersionsSnapshot()); !reflect.DeepEqual(got, []string{"orgmode"}) {
			t.Fatalf("staleLangsBetween = %v, want only orgmode", got)
		}
	})

	t.Run("godot_scene_header_upgrade", func(t *testing.T) {
		for _, path := range []string{"scenes/Level.tscn", "themes/Main.tres"} {
			if got := ExtractorLangForFile(path); got != "godot_resource" {
				t.Errorf("ExtractorLangForFile(%s) = %q, want godot_resource", path, got)
			}
		}
		// Scenes indexed before the extractor was versioned carry no key.
		old := snapshotJSON(t, nil, "godot_resource")
		if got, want := ExtractorVersionStaleLangs(old), []string{"godot_resource"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("an index without a Godot version must restage Godot resources only: got %v, want %v", got, want)
		}
	})

	t.Run("newly_tracked_language_is_stale", func(t *testing.T) {
		// A language whose extension mapping ships in the SAME change that
		// raises its version cannot appear in the previous release's
		// snapshot. Comparing only the keys the snapshot happens to carry
		// would leave every already-indexed repository on the old
		// extraction forever, because no content change re-triggers it.
		previous := extractorVersionsSnapshot()
		delete(previous, "julia")

		stale := staleLangsBetween(previous, extractorVersionsSnapshot())
		var found bool
		for _, lang := range stale {
			if lang == "julia" {
				found = true
			}
		}
		if !found {
			t.Errorf("staleLangsBetween = %v, want it to contain julia", stale)
		}
	})

	t.Run("sorted_multiple", func(t *testing.T) {
		stored := map[string]int{"typescript": 1, "go": 1, "python": 1}
		current := map[string]int{"typescript": 2, "go": 2, "python": 1}
		got := staleLangsBetween(stored, current)
		if want := []string{"go", "typescript"}; !reflect.DeepEqual(got, want) {
			t.Errorf("staleLangsBetween = %v, want %v (sorted)", got, want)
		}
	})

	t.Run("post_extraction_policy_epoch", func(t *testing.T) {
		current := map[string]int{
			postExtractionPolicySnapshotKey: postExtractionPolicyVersion,
			"go":                            3,
			"java":                          1,
			"ruby":                          1,
		}
		cases := []struct {
			name   string
			stored map[string]int
			want   []string
		}{
			{
				name:   "legacy_snapshot_missing_epoch",
				stored: map[string]int{"go": 3, "java": 1, "ruby": 1},
				want:   []string{"go", "java", "ruby"},
			},
			{
				name: "epoch_behind",
				stored: map[string]int{
					postExtractionPolicySnapshotKey: postExtractionPolicyVersion - 1,
					"go":                            3,
					"java":                          1,
					"ruby":                          1,
				},
				want: []string{"go", "java", "ruby"},
			},
			{
				name: "epoch_current_keeps_per_language_precision",
				stored: map[string]int{
					postExtractionPolicySnapshotKey: postExtractionPolicyVersion,
					"go":                            2,
					"java":                          1,
					"ruby":                          1,
				},
				want: []string{"go"},
			},
			{
				name: "all_current",
				stored: map[string]int{
					postExtractionPolicySnapshotKey: postExtractionPolicyVersion,
					"go":                            3,
					"java":                          1,
					"ruby":                          1,
				},
				want: nil,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := staleLangsBetween(tc.stored, current)
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("staleLangsBetween = %v, want %v", got, tc.want)
				}
				for _, lang := range got {
					if lang == postExtractionPolicySnapshotKey {
						t.Fatalf("reserved policy key leaked as a language: %v", got)
					}
				}
			})
		}
	})

	t.Run("json_and_empty", func(t *testing.T) {
		// An empty / unparseable baseline reports nothing.
		if got := ExtractorVersionStaleLangs(""); got != nil {
			t.Errorf("empty baseline = %v, want nil", got)
		}
		if got := ExtractorVersionStaleLangs("not json"); got != nil {
			t.Errorf("bad json = %v, want nil", got)
		}
		// A snapshot written by THIS binary is current in every language.
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil)); len(got) != 0 {
			t.Errorf("stored at current = %v, want empty", got)
		}
		// A language MISSING from the snapshot but sitting at the
		// baseline is not stale: only a version raised above the
		// baseline is a bump. Bash is the exemplar because its extractor
		// has never been bumped, which keeps the check from being
		// tautological.
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "bash")); len(got) != 0 {
			t.Errorf("absent baseline language = %v, want empty", got)
		}
		if got := ExtractorVersionStaleLangs(
			snapshotJSON(t, map[string]int{"php": 1})); !reflect.DeepEqual(got, []string{"php"}) {
			t.Errorf("stored PHP structural-edge version = %v, want [php]", got)
		}
		// PHP full names and CSS import paths changed what an index holds.
		if got := ExtractorVersionStaleLangs(
			snapshotJSON(t, map[string]int{"php": 7}, "css")); !reflect.DeepEqual(got, []string{"css", "php"}) {
			t.Errorf("stored pre-nullable PHP and CSS versions = %v, want [css php]", got)
		}
		// A store extracted before the generic-call fix must re-extract:
		// until then, every call spelling explicit type arguments is missing
		// from its graph entirely, and no content change will trigger it.
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, map[string]int{
			"go": 1, "scala": 1, "cpp": 1, "swift": 1,
		})); !reflect.DeepEqual(got, []string{"cpp", "go", "scala", "swift"}) {
			t.Errorf("stored pre-generic-call version = %v, want all four", got)
		}
		// A store extracted before the C# params-shape fix must re-extract
		// unchanged .cs, .razor, and .cshtml files. Without the bump, their
		// persisted graph keeps the old arity and parameter evidence.
		if got := ExtractorVersionStaleLangs(
			snapshotJSON(t, map[string]int{"csharp": 10})); !reflect.DeepEqual(got, []string{"csharp"}) {
			t.Errorf("stored pre-params C# version = %v, want [csharp]", got)
		}
		// A store resolved while the method-set guess still ran for C#, PHP,
		// Rust and VB.NET holds guessed implements edges that no content
		// change removes; its files in those languages must re-extract. A
		// previous release's snapshot has no vbnet key at all, because .vb
		// had no salt then.
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, map[string]int{
			"csharp": 24, "php": 2, "rust": 1,
		}, "vbnet")); !reflect.DeepEqual(got, []string{"csharp", "php", "rust", "vbnet"}) {
			t.Errorf("stored pre-declared-implements versions = %v, want csharp, php, rust, vbnet", got)
		}
		if got := ExtractorLangForFile("Module1.vb"); got != "vbnet" {
			t.Errorf("ExtractorLangForFile(.vb) = %q, want vbnet", got)
		}
		// The Julia tree-sitter extractor shipped `.jl` into the salt map
		// for the first time, so a previous release's snapshot has no julia
		// key at all — the shape that must still restage.
		if got := ExtractorVersionStaleLangs(
			snapshotJSON(t, nil, "julia")); !reflect.DeepEqual(got, []string{"julia"}) {
			t.Errorf("previous-release snapshot without julia = %v, want [julia]", got)
		}
		// A store extracted by the previous Julia extractor version must
		// re-extract unchanged .jl files too: the callee decoder, macro
		// and export handling, containment edges, and docstring metadata
		// all changed what the graph records without any content change.
		if got := ExtractorVersionStaleLangs(
			snapshotJSON(t, map[string]int{"julia": 2})); !reflect.DeepEqual(got, []string{"julia"}) {
			t.Errorf("snapshot stored at the previous julia version = %v, want [julia]", got)
		}
		// The OCaml calls-edge fix (#2764) shipped `.ml`/`.mli` into the
		// salt map in the same change, so a previous release's snapshot
		// has no ocaml key at all — a store whose OCaml functions never
		// got calls edges must restage without a content change.
		if got := ExtractorVersionStaleLangs(
			snapshotJSON(t, nil, "ocaml")); !reflect.DeepEqual(got, []string{"ocaml"}) {
			t.Errorf("previous-release snapshot without ocaml = %v, want [ocaml]", got)
		}
		if got := ExtractorVersionStaleLangs(
			snapshotJSON(t, map[string]int{"ocaml": 1})); !reflect.DeepEqual(got, []string{"ocaml"}) {
			t.Errorf("snapshot stored at the unversioned ocaml baseline = %v, want [ocaml]", got)
		}
		// Version 2 was one of two changes, and either store misses the other.
		if got := ExtractorVersionStaleLangs(
			snapshotJSON(t, map[string]int{"ocaml": 2})); !reflect.DeepEqual(got, []string{"ocaml"}) {
			t.Errorf("snapshot stored at the previous ocaml version = %v, want [ocaml]", got)
		}
		if got := extractorVersionsSnapshot()[postExtractionPolicySnapshotKey]; got != postExtractionPolicyVersion {
			t.Errorf("persisted policy epoch = %d, want %d", got, postExtractionPolicyVersion)
		}

		policySalt := "_post_extraction_policy@2"
		for _, path := range []string{"script.sh", "tool.bash"} {
			if got := merkleSaltFor(path); got != policySalt {
				t.Errorf("global policy salt for %s = %q, want %q", path, got, policySalt)
			}
		}
		if got, want := merkleSaltFor("script.lua"), policySalt+"|lua@3"; got != want {
			t.Errorf("Lua extractor salt = %q, want %q", got, want)
		}
		if got, want := merkleSaltFor("script.luau"), policySalt+"|luau@3"; got != want {
			t.Errorf("Luau extractor salt = %q, want %q", got, want)
		}
		// Stores from before the two had a version of their own.
		if got, want := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "lua", "luau")), []string{"lua", "luau"}; !reflect.DeepEqual(got, want) {
			t.Errorf("stale languages of a store without Lua versions = %v, want %v", got, want)
		}
		if got, want := merkleSaltFor("schema.ex"), policySalt+"|elixir@5"; got != want {
			t.Errorf("Elixir extractor salt = %q, want %q", got, want)
		}
		for _, path := range []string{"model.rb", "task.rake", "project.gemspec"} {
			if got, want := merkleSaltFor(path), policySalt+"|ruby@5"; got != want {
				t.Errorf("Ruby extractor salt for %s = %q, want %q", path, got, want)
			}
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, map[string]int{"ruby": 4})); !reflect.DeepEqual(got, []string{"ruby"}) {
			t.Errorf("snapshot without literal relative-link evidence = %v, want [ruby]", got)
		}
		// Unchanged files also need the import binding on their parent edges.
		previous := snapshotJSON(t, map[string]int{
			"javascript": 14, "typescript": 23, "python": 16, "go": 23,
			"vue": 10, "svelte": 9, "astro": 9,
		})
		wantStale := []string{"astro", "go", "javascript", "python", "svelte", "typescript", "vue"}
		if got := ExtractorVersionStaleLangs(previous); !reflect.DeepEqual(got, wantStale) {
			t.Errorf("snapshot without parent import bindings = %v, want %v", got, wantStale)
		}
		// Previous JS/TS rows lack evidence of directly named exports.
		if got := ExtractorVersionStaleLangs(
			snapshotJSON(t, map[string]int{"javascript": 2, "typescript": 3})); !reflect.DeepEqual(got, []string{"javascript", "typescript"}) {
			t.Errorf("snapshot stored before named export evidence = %v, want [javascript typescript]", got)
		}
		for path, want := range map[string]string{
			"model.js":     policySalt + "|javascript@16",
			"model.ts":     policySalt + "|typescript@26",
			"model.tsx":    policySalt + "|typescript@26",
			"model.mts":    policySalt + "|typescript@26",
			"model.cts":    policySalt + "|typescript@26",
			"App.vue":      policySalt + "|vue@13",
			"App.svelte":   policySalt + "|svelte@12",
			"App.astro":    policySalt + "|astro@12",
			"model.py":     policySalt + "|python@21",
			"model.pyi":    policySalt + "|python@21",
			"Model.java":   policySalt + "|java@10",
			"Client.kt":    policySalt + "|kotlin@8",
			"app.dart":     policySalt + "|dart@3",
			"Client.swift": policySalt + "|swift@7",
			"Client.scala": policySalt + "|scala@5",
			"index.htm":    policySalt + "|html@5",
			"_helpers.tpl": policySalt + "|helm@2",
			"model.ml":     policySalt + "|ocaml@3",
			"model.mli":    policySalt + "|ocaml@3",
			"app.json5":    policySalt + "|json@3",
			"app.d":        policySalt + "|d@3",
			"app.di":       policySalt + "|d@3",
			"app.gleam":    policySalt + "|gleam@2",
			"app.res":      policySalt + "|rescript@2",
			"app.resi":     policySalt + "|rescript@2",
			"app.erl":      policySalt + "|erlang@2",
			"app.hrl":      policySalt + "|erlang@2",
			"app.fs":       policySalt + "|fsharp@3",
			"app.fsi":      policySalt + "|fsharp@3",
			"app.fsx":      policySalt + "|fsharp@3",
		} {
			if got := merkleSaltFor(path); got != want {
				t.Errorf("extractor salt for %s = %q, want %q", path, got, want)
			}
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, map[string]int{"go": 13})); !reflect.DeepEqual(got, []string{"go"}) {
			t.Errorf("stored doubled method receivers must restage only Go: %v", got)
		}
		if got, want := merkleSaltFor("model.go"), policySalt+"|go@"+strconv.Itoa(extractorVersions["go"]); got != want {
			t.Errorf("Go extractor salt = %q, want %q", got, want)
		}

		for _, path := range []string{"src/Handler.cs", "Views/Page.razor", "Views/Page.cshtml"} {
			want := policySalt + "|csharp@32"
			if got := merkleSaltFor(path); got != want {
				t.Errorf("C# extractor salt for %s = %q, want %q", path, got, want)
			}
		}
		if got, want := merkleSaltFor("src/Handler.php"), policySalt+"|php@10"; got != want {
			t.Errorf("PHP extractor salt = %q, want %q", got, want)
		}
		if got, want := merkleSaltFor("src/lib.rs"), policySalt+"|rust@"+strconv.Itoa(extractorVersions["rust"]); got != want {
			t.Errorf("Rust extractor salt = %q, want %q", got, want)
		}
		if got, want := merkleSaltFor("Module1.vb"), policySalt+"|vbnet@3"; got != want {
			t.Errorf("VB.NET extractor salt = %q, want %q", got, want)
		}
		if got, want := merkleSaltFor("include/widget.hxx"), policySalt+"|cpp@12"; got != want {
			t.Errorf("C++ extractor salt for .hxx = %q, want %q", got, want)
		}
		for _, path := range []string{"include/widget.H", "src/widget.C"} {
			if got, want := merkleSaltFor(path), policySalt+"|cpp@12"; got != want {
				t.Errorf("uppercase C++ extractor salt for %s = %q, want %q", path, got, want)
			}
		}
		for _, path := range []string{"Experts/Trend.mq4", "Experts/Trend.mq5", "Include/Trade.mqh"} {
			if got, want := merkleSaltFor(path), policySalt+"|mql@2"; got != want {
				t.Errorf("MQL extractor salt for %s = %q, want %q", path, got, want)
			}
		}
		if got, want := merkleSaltFor("Cargo.toml"), policySalt+"|toml@"+strconv.Itoa(extractorVersions["toml"]); got != want {
			t.Errorf("TOML extractor salt = %q, want %q", got, want)
		}
		// A lowercase .h file's extractor is chosen from its content, so its
		// salt carries every header language's bumped version: a C++ or
		// Objective-C extractor bump must reach an unchanged header too.
		if got, want := merkleSaltFor("include/widget.h"), merkleSaltFor("plain.c")+"|cpp@12|objc@4"; got != want {
			t.Errorf("ambiguous lowercase header extractor salt = %q, want %q", got, want)
		}
		if got := merkleSaltFor("README.zzz"); got != "" {
			t.Errorf("unmapped extension salt = %q, want empty", got)
		}
		// The Merkle half of the Julia bump: without the .jl → julia
		// mapping the leaf salt stays empty and Merkle mode misses the
		// bump the same way the mtime path did.
		if got, want := merkleSaltFor("src/model.jl"), policySalt+"|julia@3"; got != want {
			t.Errorf("Julia extractor salt = %q, want %q", got, want)
		}
		// The Merkle half of the OCaml bump: without `.ml`/`.mli` → ocaml
		// the leaf salt stays empty and Merkle mode misses the calls-edge
		// fix the same way the mtime path would.
		for _, path := range []string{"src/lib.ml", "src/lib.mli"} {
			if got, want := merkleSaltFor(path), policySalt+"|ocaml@3"; got != want {
				t.Errorf("OCaml extractor salt for %s = %q, want %q", path, got, want)
			}
		}
	})

	t.Run("lang_for_file", func(t *testing.T) {
		if got := ExtractorLangForFile("internal/auth/token.go"); got != "go" {
			t.Errorf("ExtractorLangForFile(.go) = %q, want go", got)
		}
		if got := ExtractorLangForFile("include/widget.hxx"); got != "cpp" {
			t.Errorf("ExtractorLangForFile(.hxx) = %q, want cpp", got)
		}
		for path, want := range map[string]string{"src/widget.C": "cpp", "include/widget.H": "cpp", "src/widget.c": "c", "include/widget.h": "c"} {
			if got := ExtractorLangForFile(path); got != want {
				t.Errorf("ExtractorLangForFile(%s) = %q, want %q", path, got, want)
			}
		}
		for path, want := range map[string]string{"src/lib.ml": "ocaml", "src/lib.mli": "ocaml"} {
			if got := ExtractorLangForFile(path); got != want {
				t.Errorf("ExtractorLangForFile(%s) = %q, want %q", path, got, want)
			}
		}
		if got := ExtractorLangForFile("README.zzz"); got != "" {
			t.Errorf("ExtractorLangForFile(unknown) = %q, want \"\"", got)
		}
	})
}

func TestShaderExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, ext := range languages.NewShaderExtractor().Extensions() {
		path := "dir/file" + ext
		if got := ExtractorLangForFile(path); got != "shader" {
			t.Errorf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|shader@2") {
			t.Errorf("salt of %s: got %q", path, got)
		}
	}
	if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "shader")); !reflect.DeepEqual(got, []string{"shader"}) {
		t.Fatalf("an index without a shader version must restage shader only: got %v", got)
	}
}

func TestNixExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, ext := range languages.NewNixExtractor().Extensions() {
		path := "dir/file" + ext
		if got := ExtractorLangForFile(path); got != "nix" {
			t.Errorf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|nix@2") {
			t.Errorf("salt of %s: got %q", path, got)
		}
	}
	if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "nix")); !reflect.DeepEqual(got, []string{"nix"}) {
		t.Fatalf("an index without a nix version must restage nix only: got %v", got)
	}
}

func TestAssemblyExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, ext := range languages.NewAssemblyExtractor().Extensions() {
		if ext == ".inc" {
			continue // counted as PHP
		}
		path := "dir/file" + ext
		if got := ExtractorLangForFile(path); got != "assembly" {
			t.Errorf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|assembly@2") {
			t.Errorf("salt of %s: got %q", path, got)
		}
	}
	if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "assembly")); !reflect.DeepEqual(got, []string{"assembly"}) {
		t.Fatalf("an index without an assembly version must restage assembly only: got %v", got)
	}
}

func TestDelphiFormExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for path, lang := range map[string]string{
		"dir/file.dfm": "dfm",
		"dir/file.fmx": "dfm",
	} {
		if got := ExtractorLangForFile(path); got != lang {
			t.Fatalf("language of %s: got %q, want %q", path, got, lang)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|"+lang+"@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, lang)); !reflect.DeepEqual(got, []string{lang}) {
			t.Fatalf("an index without a %s version must restage %s only: got %v", lang, lang, got)
		}
	}
}

func TestMathematicaExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for path, lang := range map[string]string{
		"dir/file.wl":  "mathematica",
		"dir/file.wls": "mathematica",
		"dir/file.nb":  "mathematica",
	} {
		if got := ExtractorLangForFile(path); got != lang {
			t.Fatalf("language of %s: got %q, want %q", path, got, lang)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|"+lang+"@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, lang)); !reflect.DeepEqual(got, []string{lang}) {
			t.Fatalf("an index without a %s version must restage %s only: got %v", lang, lang, got)
		}
	}
}

func TestExtractorVersionStaleLangsWhenSwitchingFromNewerExtractor(t *testing.T) {
	stored := extractorVersionsSnapshot()
	stored["rust"] += 7 // e.g. switch from a fork to a lower upstream epoch
	data, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if got := ExtractorVersionStaleLangs(string(data)); !reflect.DeepEqual(got, []string{"rust"}) {
		t.Fatalf("higher Rust epoch must invalidate Rust files only: got %v", got)
	}
}

func TestRExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for path, lang := range map[string]string{
		"dir/file.r":   "r",
		"dir/file.rmd": "r",
	} {
		if got := ExtractorLangForFile(path); got != lang {
			t.Fatalf("language of %s: got %q, want %q", path, got, lang)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|"+lang+"@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, lang)); !reflect.DeepEqual(got, []string{lang}) {
			t.Fatalf("an index without a %s version must restage %s only: got %v", lang, lang, got)
		}
	}
}

func TestCMakeExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"dir/file.cmake", "dir/CMakeLists.txt"} {
		if got := ExtractorLangForFile(path); got != "cmake" {
			t.Fatalf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|cmake@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "cmake"))
	if !reflect.DeepEqual(got, []string{"cmake"}) {
		t.Fatalf("an index without a cmake version must restage cmake only: got %v", got)
	}
}

func TestQuartoExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for path, lang := range map[string]string{
		"dir/file.qmd": "quarto",
	} {
		if got := ExtractorLangForFile(path); got != lang {
			t.Fatalf("language of %s: got %q, want %q", path, got, lang)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|"+lang+"@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, lang)); !reflect.DeepEqual(got, []string{lang}) {
			t.Fatalf("an index without a %s version must restage %s only: got %v", lang, lang, got)
		}
	}
}

func TestCoffeeScriptExtractorVersionReachesUnchangedFiles(t *testing.T) {
	if got := ExtractorLangForFile("src/app.coffee"); got != "coffeescript" {
		t.Fatalf("language of a .coffee file: got %q", got)
	}
	if got := merkleSaltFor("src/app.coffee"); !strings.Contains(got, "|coffeescript@2") {
		t.Fatalf("salt of a .coffee file: got %q", got)
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "coffeescript"))
	if !reflect.DeepEqual(got, []string{"coffeescript"}) {
		t.Fatalf("an index without a CoffeeScript version must restage CoffeeScript only: got %v", got)
	}
}

// TestStataExtractorVersionReachesUnchangedFiles pins that both Stata file names
// carry the version, so an existing index reads them again once.
func TestStataExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"clean.do", "ado/estout.ado"} {
		if got := merkleSaltFor(path); !strings.Contains(got, "|stata@2") {
			t.Errorf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "stata"))
	if !reflect.DeepEqual(got, []string{"stata"}) {
		t.Fatalf("an index without a Stata version must restage Stata only: got %v", got)
	}
}

func TestBatchExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"dir/file.bat", "dir/file.cmd"} {
		if got := ExtractorLangForFile(path); got != "batch" {
			t.Fatalf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|batch@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "batch"))
	if !reflect.DeepEqual(got, []string{"batch"}) {
		t.Fatalf("an index without a batch version must restage batch only: got %v", got)
	}
}

func TestPascalExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"dir/u.pas", "dir/u.pp", "dir/app.dpr", "dir/lib.dpk", "dir/app.lpr", "dir/form.lfm"} {
		if got := ExtractorLangForFile(path); got != "pascal" {
			t.Fatalf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|pascal@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "pascal"))
	if !reflect.DeepEqual(got, []string{"pascal"}) {
		t.Fatalf("an index without a Pascal version must restage Pascal only: got %v", got)
	}
}

func TestSolidityExtractorVersionReachesUnchangedFiles(t *testing.T) {
	if got := ExtractorLangForFile("src/Vault.sol"); got != "solidity" {
		t.Fatalf("language of a .sol file: got %q", got)
	}
	if got := merkleSaltFor("src/Vault.sol"); !strings.Contains(got, "|solidity@5") {
		t.Fatalf("salt of a .sol file: got %q", got)
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "solidity"))
	if !reflect.DeepEqual(got, []string{"solidity"}) {
		t.Fatalf("an index without a Solidity version must restage Solidity only: got %v", got)
	}
}

func TestPerlExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"dir/file.pl", "dir/file.pm", "dir/file.t", "dir/file.pod"} {
		if got := ExtractorLangForFile(path); got != "perl" {
			t.Fatalf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|perl@3") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "perl"))
	if !reflect.DeepEqual(got, []string{"perl"}) {
		t.Fatalf("an index without a perl version must restage perl only: got %v", got)
	}
}

func TestClojureExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"src/core.clj", "src/core.cljs", "src/core.cljc", "deps.edn"} {
		if got := ExtractorLangForFile(path); got != "clojure" {
			t.Errorf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|clojure@2") {
			t.Errorf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "clojure"))
	if !reflect.DeepEqual(got, []string{"clojure"}) {
		t.Fatalf("an index without a Clojure version must restage Clojure only: got %v", got)
	}
}

func TestRacketExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"dir/file.rkt", "dir/file.rktl", "dir/file.rktd", "dir/file.scrbl"} {
		if got := ExtractorLangForFile(path); got != "racket" {
			t.Fatalf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|racket@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "racket"))
	if !reflect.DeepEqual(got, []string{"racket"}) {
		t.Fatalf("an index without a racket version must restage racket only: got %v", got)
	}
}

func TestJupyterExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"nb/analysis.ipynb", "export.dbc"} {
		if got := ExtractorLangForFile(path); got != "jupyter" {
			t.Fatalf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|jupyter@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "jupyter"))
	if !reflect.DeepEqual(got, []string{"jupyter"}) {
		t.Fatalf("an index without a Jupyter version must restage Jupyter only: got %v", got)
	}
}

func TestEmacsLispExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"dir/file.el", "dir/file.elc"} {
		if got := ExtractorLangForFile(path); got != "elisp" {
			t.Fatalf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|elisp@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "elisp"))
	if !reflect.DeepEqual(got, []string{"elisp"}) {
		t.Fatalf("an index without an elisp version must restage elisp only: got %v", got)
	}
}

func TestTwigExtractorVersionReachesUnchangedFiles(t *testing.T) {
	if got := ExtractorLangForFile("templates/base.html.twig"); got != "twig" {
		t.Fatalf("language of a .twig file: got %q", got)
	}
	if got := merkleSaltFor("templates/base.html.twig"); !strings.Contains(got, "|twig@2") {
		t.Fatalf("salt of a .twig file: got %q", got)
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "twig"))
	if !reflect.DeepEqual(got, []string{"twig"}) {
		t.Fatalf("an index without a Twig version must restage Twig only: got %v", got)
	}
}

func TestRakuExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"dir/file.raku", "dir/file.rakumod", "dir/file.rakutest", "dir/file.p6", "dir/file.pm6"} {
		if got := ExtractorLangForFile(path); got != "raku" {
			t.Fatalf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|raku@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "raku"))
	if !reflect.DeepEqual(got, []string{"raku"}) {
		t.Fatalf("an index without a raku version must restage raku only: got %v", got)
	}
}

func TestCobolExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for path, lang := range map[string]string{
		"dir/file.cob": "cobol",
		"dir/file.cbl": "cobol",
		"dir/file.cpy": "cobol",
	} {
		if got := ExtractorLangForFile(path); got != lang {
			t.Fatalf("language of %s: got %q, want %q", path, got, lang)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|"+lang+"@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, lang)); !reflect.DeepEqual(got, []string{lang}) {
			t.Fatalf("an index without a %s version must restage %s only: got %v", lang, lang, got)
		}
	}
}

func TestTclAndTactExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for path, lang := range map[string]string{
		"dir/file.tcl":  "tcl",
		"dir/file.tk":   "tcl",
		"dir/file.itcl": "tcl",
		"dir/file.tact": "tact",
	} {
		if got := ExtractorLangForFile(path); got != lang {
			t.Fatalf("language of %s: got %q, want %q", path, got, lang)
		}
		want := "|" + lang + "@2"
		if lang == "tcl" {
			want = "|tcl@4"
		}
		if got := merkleSaltFor(path); !strings.Contains(got, want) {
			t.Fatalf("salt of %s: got %q", path, got)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, lang)); !reflect.DeepEqual(got, []string{lang}) {
			t.Fatalf("an index without a %s version must restage %s only: got %v", lang, lang, got)
		}
	}
}

func TestAdaExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, ext := range languages.NewAdaExtractor().Extensions() {
		path := "dir/file" + ext
		if got := ExtractorLangForFile(path); got != "ada" {
			t.Errorf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|ada@3") {
			t.Errorf("salt of %s: got %q", path, got)
		}
	}
	if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "ada")); !reflect.DeepEqual(got, []string{"ada"}) {
		t.Fatalf("an index without an ada version must restage ada only: got %v", got)
	}
}

// TestFortranExtractorVersionReachesUnchangedFiles pins that every Fortran file
// name carries the version, so an existing index reads them again once.
func TestFortranExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, ext := range languages.NewFortranExtractor().Extensions() {
		if got := merkleSaltFor("src/solver" + ext); !strings.Contains(got, "|fortran@2") {
			t.Errorf("salt of a %s file: got %q", ext, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "fortran"))
	if !reflect.DeepEqual(got, []string{"fortran"}) {
		t.Fatalf("an index without a Fortran version must restage Fortran only: got %v", got)
	}
}

func TestVimExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"dir/file.vim", "dir/file.vimrc", "dir/file.gvimrc", "dir/file.nvim"} {
		if got := ExtractorLangForFile(path); got != "vim" {
			t.Fatalf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|vim@2") {
			t.Fatalf("salt of %s: got %q", path, got)
		}
	}
	got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "vim"))
	if !reflect.DeepEqual(got, []string{"vim"}) {
		t.Fatalf("an index without a vim version must restage vim only: got %v", got)
	}
}

func TestContractLanguageVersionsReachUnchangedFiles(t *testing.T) {
	for path, want := range map[string]string{
		"dir/file.sol":   "solidity@5",
		"dir/file.move":  "move@3",
		"dir/file.cairo": "cairo@3",
		"dir/file.nr":    "noir@3",
	} {
		lang, _, _ := strings.Cut(want, "@")
		if got := ExtractorLangForFile(path); got != lang {
			t.Fatalf("language of %s: got %q, want %q", path, got, lang)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|"+want) {
			t.Fatalf("salt of %s: got %q, want %q", path, got, want)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, lang)); !reflect.DeepEqual(got, []string{lang}) {
			t.Fatalf("an index without a %s version must restage %s only: got %v", lang, lang, got)
		}
	}
}

func TestCMakeApexVVersionsReachUnchangedFiles(t *testing.T) {
	for path, want := range map[string]string{
		"CMakeLists.txt":         "cmake@2",
		"cmake/utils.cmake":      "cmake@2",
		"classes/Vault.cls":      "apex@2",
		"triggers/Vault.trigger": "apex@2",
		"vault.v":                "v@2",
	} {
		lang, _, _ := strings.Cut(want, "@")
		if got := ExtractorLangForFile(path); got != lang {
			t.Fatalf("language of %s: got %q, want %q", path, got, lang)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|"+want) {
			t.Fatalf("salt of %s: got %q, want %q", path, got, want)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, lang)); !reflect.DeepEqual(got, []string{lang}) {
			t.Fatalf("an index without a %s version must restage %s only: got %v", lang, lang, got)
		}
	}
}

func TestObjCBallerinaRakuVersionsReachUnchangedFiles(t *testing.T) {
	for path, want := range map[string]string{
		"Vault.m":           "objc@4",
		"Vault.mm":          "objcpp@4",
		"vault.bal":         "ballerina@2",
		"lib/Vault.rakumod": "raku@2",
		"bin/vault.raku":    "raku@2",
		"t/vault.rakutest":  "raku@2",
		"lib/Old.pm6":       "raku@2",
	} {
		lang, _, _ := strings.Cut(want, "@")
		if got := ExtractorLangForFile(path); got != lang {
			t.Fatalf("language of %s: got %q, want %q", path, got, lang)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|"+want) {
			t.Fatalf("salt of %s: got %q, want %q", path, got, want)
		}
		if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, lang)); !reflect.DeepEqual(got, []string{lang}) {
			t.Fatalf("an index without a %s version must restage %s only: got %v", lang, lang, got)
		}
	}
}

func TestAutoHotkeyExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, ext := range languages.NewAutoHotkeyExtractor().Extensions() {
		path := "dir/file" + ext
		if got := ExtractorLangForFile(path); got != "autohotkey" {
			t.Errorf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|autohotkey@2") {
			t.Errorf("salt of %s: got %q", path, got)
		}
	}
	if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "autohotkey")); !reflect.DeepEqual(got, []string{"autohotkey"}) {
		t.Fatalf("an index without an autohotkey version must restage autohotkey only: got %v", got)
	}
}

// v0.64.15 could mix up files of these languages that it read at the same time,
// so a store it wrote reads them again once, and no others.
func TestFilesReadTogetherAreReadAgainAfterV06415(t *testing.T) {
	got := ExtractorVersionStaleLangs(snapshotJSON(t, map[string]int{"properties": 2}, "d", "vhdl"))
	if want := []string{"d", "properties", "vhdl"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("languages to read again: got %v, want %v", got, want)
	}
	for path, want := range map[string]string{
		"conf/messages.properties": "|properties@3",
		"source/app.d":             "|d@3",
		"rtl/counter.vhd":          "|vhdl@2",
		"rtl/PACKAGE.VHDL":         "|vhdl@2",
	} {
		if salt := merkleSaltFor(path); !strings.HasSuffix(salt, want) {
			t.Errorf("salt of %s: got %q, want the suffix %q", path, salt, want)
		}
	}
}

func TestNimExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"src/app.nim", "config.nims", "app.nimble"} {
		if got := ExtractorLangForFile(path); got != "nim" {
			t.Errorf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|nim@2") {
			t.Errorf("salt of %s: got %q", path, got)
		}
	}
	if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "nim")); !reflect.DeepEqual(got, []string{"nim"}) {
		t.Fatalf("an index without a Nim version must restage Nim only: got %v", got)
	}
}

func TestGroovyExtractorVersionReachesUnchangedFiles(t *testing.T) {
	for _, path := range []string{"src/Repo.groovy", "build.gradle", "script.gvy", "script.gy"} {
		if got := ExtractorLangForFile(path); got != "groovy" {
			t.Errorf("language of %s: got %q", path, got)
		}
		if got := merkleSaltFor(path); !strings.Contains(got, "|groovy@2") {
			t.Errorf("salt of %s: got %q", path, got)
		}
	}
	if got := ExtractorVersionStaleLangs(snapshotJSON(t, nil, "groovy")); !reflect.DeepEqual(got, []string{"groovy"}) {
		t.Fatalf("an index without a Groovy version must restage Groovy only: got %v", got)
	}
}
