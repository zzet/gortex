//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"

	"github.com/zzet/gortex/internal/graph"
)

func TestRubyRequireRelativeFreshAndSave(t *testing.T) {
	for _, prefix := range []string{"", "repo"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			g, idx, dir := indexMarkdownFiles(t, prefix, map[string]string{
				"lib/app.rb":       "require_relative 'helper'\nrequire_relative '../shared.rb'\nrequire_relative 'missing'\nrequire 'other'\n",
				"lib/helper.rb":    "def helper; end\n",
				"shared.rb":        "def shared; end\n",
				"decoy/helper.rb":  "def helper; end\n",
				"decoy/missing.rb": "def missing; end\n",
				"lib/other.rb":     "def other; end\n",
			})
			caller := idx.prefixPath("lib/app.rb")
			helper := idx.prefixPath("lib/helper.rb")
			check := func() {
				links := map[int]string{}
				for _, edge := range g.GetOutEdges(caller) {
					if edge.Kind == graph.EdgeImports && graph.RelativeFileLinkTarget(edge.Meta) != "" {
						links[edge.Line] = edge.To
					}
				}
				assert.Equal(t, map[int]string{
					1: helper, 2: idx.prefixPath("shared.rb"), 3: "external::missing.rb",
				}, links)
			}
			check()
			callerPath := filepath.Join(dir, "lib", "app.rb")
			helperPath := filepath.Join(dir, "lib", "helper.rb")
			for _, file := range []string{callerPath, helperPath} {
				body, err := os.ReadFile(file)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(file, append(body, "\n# edited\n"...), 0o644))
				require.NoError(t, idx.IndexFile(file))
				check()
			}
			require.NoError(t, os.Remove(helperPath))
			_, err := idx.IncrementalReindexPaths(dir, []string{helperPath})
			require.NoError(t, err)
			targets := markdownImportTargets(g, caller)
			assert.True(t, targets["external::helper.rb"])
			assert.False(t, targets[helper])
			require.NoError(t, os.WriteFile(helperPath, []byte("def helper; end\n"), 0o644))
			_, err = idx.IncrementalReindexPaths(dir, []string{helperPath})
			require.NoError(t, err)
			check()
			sharedPath := filepath.Join(dir, "shared.rb")
			require.NoError(t, os.Remove(sharedPath))
			_, err = idx.IncrementalReindexPaths(dir, []string{sharedPath})
			require.NoError(t, err)
			assert.True(t, markdownImportTargets(g, caller)["external::../shared.rb"])
			require.NoError(t, os.WriteFile(sharedPath, []byte("def shared; end\n"), 0o644))
			_, err = idx.IncrementalReindexPaths(dir, []string{sharedPath})
			require.NoError(t, err)
			check()
		})
	}
}

func TestRubyRelativeRestoreDoesNotUseGuessCap(t *testing.T) {
	files := map[string]string{"other/decoy.rb": "require_relative 'helper'\n"}
	for i := range 8 {
		files[fmt.Sprintf("lib/caller%d.rb", i)] = "require_relative 'helper'\n"
	}
	g, idx, dir := indexMarkdownFiles(t, "repo", files)
	helper := filepath.Join(dir, "lib", "helper.rb")
	require.NoError(t, os.WriteFile(helper, []byte("# helper\n"), 0o644))
	_, err := idx.IncrementalReindexPaths(dir, []string{helper})
	require.NoError(t, err)
	for i := range 8 {
		caller := idx.prefixPath(fmt.Sprintf("lib/caller%d.rb", i))
		assert.True(t, markdownImportTargets(g, caller)[idx.prefixPath("lib/helper.rb")])
	}
	assert.True(t, markdownImportTargets(g, idx.prefixPath("other/decoy.rb"))["external::helper.rb"])
}

func TestClosureRestoresRubyRequireRelativeTargets(t *testing.T) {
	treeA := map[string]string{
		"lib/app.rb":   "require_relative 'helper'\nrequire_relative '../shared.rb'\n",
		"other/app.rb": "require_relative 'helper'\n",
	}
	treeB := map[string]string{}
	for name, body := range treeA {
		treeB[name] = body
	}
	treeB["lib/helper.rb"] = "# helper\n"
	treeB["shared.rb"] = "# shared\n"
	c := buildClosureCase(t, treeA, treeB)
	assertClosureCarries(t, c.report, "lib/app.rb")
	builderAssertReadersAgree(t, c.composed, c.flat)
}

func TestClosureCarriesRubyRequireRelativeTargets(t *testing.T) {
	treeA := map[string]string{
		"lib/app.rb":      "def run; end\n",
		"lib/helper.rb":   "def helper; end\n",
		"shared.rb":       "def shared; end\n",
		"other/helper.rb": "def other_helper; end\n",
	}
	treeB := map[string]string{}
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["lib/app.rb"] = "require_relative 'helper'\nrequire_relative '../shared'\n\ndef run; end\n"
	c := buildClosureCase(t, treeA, treeB)
	assertClosureCarries(t, c.report, "lib/helper.rb", "shared.rb")
	builderAssertReadersAgree(t, c.composed, c.flat)
}

// Removing the new metadata recreates the old extractor's import edges.
type rubyWithoutRelativeMarker struct{ parser.Extractor }

func (e rubyWithoutRelativeMarker) Extract(file string, src []byte) (*parser.ExtractionResult, error) {
	result, err := e.Extractor.Extract(file, src)
	if result != nil {
		for _, edge := range result.Edges {
			delete(edge.Meta, graph.RelativeFileLinkMeta)
		}
	}
	return result, err
}

func TestRubyRelativeImportWarmUpgrade(t *testing.T) {
	root := t.TempDir()
	callers := []string{"lib/app.rb", "lib/task.rake", "lib/project.gemspec"}
	for _, caller := range callers {
		writeFileMk(t, filepath.Join(root, caller), "require_relative 'helper'\n")
	}
	writeFileMk(t, filepath.Join(root, "lib", "helper.rb"), "def helper; end\n")
	entry := config.RepoEntry{Path: root, Name: "repo"}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "index.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	reg := parser.NewRegistry()
	ruby := languages.NewRubyExtractor()
	reg.Register(rubyWithoutRelativeMarker{ruby})
	seed := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = seed.ReconcileRepoCtx(t.Context(), entry, nil)
	require.NoError(t, err)
	const target = "repo/lib/helper.rb"
	for _, caller := range callers {
		links := markdownImportTargets(store, "repo/"+caller)
		require.True(t, links["external::helper"], caller)
		require.False(t, links[target], caller)
	}
	previous := seed.GetIndexer(entry.Name).FileMtimes()
	state, found, err := store.GetRepoIndexState(entry.Name)
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"ruby": 4})
	require.NoError(t, store.SetRepoIndexState(state))

	reg.Register(ruby)
	restarted := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	result, err := restarted.ReconcileRepoCtx(t.Context(), entry, previous)
	require.NoError(t, err)
	require.Equal(t, len(callers)+1, result.StaleFileCount)
	for _, caller := range callers {
		links := markdownImportTargets(store, "repo/"+caller)
		require.True(t, links[target], caller)
		require.False(t, links["external::helper"], caller)
	}
}

func TestRubyRelativeImportDoesNotInventReceiver(t *testing.T) {
	g, idx, _ := indexMarkdownFiles(t, "repo", map[string]string{
		"lib/main.rb":       "require_relative 'dep/helper'\nmodule Guard\n  def osx? platform = RUBY_PLATFORM\n    platform.include? 'darwin'\n  end\nend\n",
		"lib/dep/helper.rb": "def helper; end\n",
		"lib/dep/decoy.rb":  "def include?(value); end\n",
	})
	caller := idx.prefixPath("lib/main.rb")
	assert.True(t, markdownImportTargets(g, caller)[idx.prefixPath("lib/dep/helper.rb")])
	found := false
	for e := range g.EdgesByKind(graph.EdgeCalls) {
		if e.FilePath == caller && strings.HasSuffix(e.To, "include?") {
			found = true
			assert.Equal(t, "unresolved::*.include?", e.To,
				"requiring a different file is not proof that an unknown receiver uses this method")
		}
	}
	require.True(t, found, "fixture must extract the receiver call")
}

// Persisted ancestry has a shared dictionary; finding external targets must
// not read every import edge through the composed reader.
type rubyLinkNoScanReader struct{ graph.Reader }

func (r rubyLinkNoScanReader) EdgesByKind(kind graph.EdgeKind) iter.Seq[*graph.Edge] {
	panic("unexpected full edge scan")
}

func TestRubyRelativeClosureUsesPersistedExternalTargetDictionary(t *testing.T) {
	store := builderOpenStore(t, "ruby-targets")
	store.AddEdge(&graph.Edge{From: "repo/app.rb", FilePath: "repo/app.rb", Kind: graph.EdgeImports, To: "external::helper.rb"})
	base := commitLayerBase{Reader: rubyLinkNoScanReader{store}, facts: ancestryRefFacts{handles: []*store_sqlite.Store{store}}}
	assert.Contains(t, graph.ExternalImportTargets(base), "external::helper.rb")
}

func TestRubyRequirePreservesCallerBindings(t *testing.T) {
	for _, spec := range []string{"require_relative '../models/post'", "require 'models/post'"} {
		t.Run(spec, func(t *testing.T) {
			testRubyRequirePreservesCallerBindings(t, spec)
		})
	}
}

func testRubyRequirePreservesCallerBindings(t *testing.T, spec string) {
	const caller = "test/cases/relation_test.rb"
	const model = "test/models/post.rb"
	const decoy = "test/cases/decoy_test.rb"
	g, idx, dir := indexMarkdownFiles(t, "repo", map[string]string{
		caller: spec + "\n\ndef test_query\n  FirstPost.all\n  Post.all\n  FirstPost.inherited\nend\n",
		model:  "class FirstPost < ActiveRecord::Base\nend\nclass Post < ActiveRecord::Base\n  def self.all; end\nend\n",
		decoy:  "module Namespaced\n  class Post\n    def self.all; end\n  end\nend\n",
	})
	check := func(label string) {
		t.Helper()
		got := map[int]string{}
		for e := range g.EdgesByKind(graph.EdgeCalls) {
			if e.FilePath == idx.prefixPath(caller) {
				got[e.Line] = e.To
			}
		}
		assert.Equal(t, idx.prefixPath(model)+"::FirstPost", got[4], label)
		assert.Equal(t, idx.prefixPath(model)+"::Post.all", got[5], label)
		assert.Equal(t, idx.prefixPath(model)+"::FirstPost", got[6], label)
		tested := map[string]bool{}
		for e := range g.EdgesByKind(graph.EdgeTests) {
			if e.From == idx.prefixPath(caller)+"::test_query" {
				tested[e.To] = true
			}
		}
		// Ruby classes outside the caller file have test coverage links; methods
		// inside the test tree are indexed as test symbols.
		assert.Equal(t, map[string]bool{
			idx.prefixPath(model) + "::FirstPost": true,
		}, tested, label+" test coverage links")
	}
	check("fresh")
	callerPath := filepath.Join(dir, caller)
	body, err := os.ReadFile(callerPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(callerPath, append(body, "\n# saved\n"...), 0o644))
	require.NoError(t, idx.IndexFile(callerPath))
	check("save")
	modelPath := filepath.Join(dir, model)
	body, err = os.ReadFile(modelPath)
	require.NoError(t, err)
	require.NoError(t, os.Remove(modelPath))
	_, err = idx.IncrementalReindexPaths(dir, []string{modelPath})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(modelPath, body, 0o644))
	_, err = idx.IncrementalReindexPaths(dir, []string{modelPath})
	require.NoError(t, err)
	check("restore")
	store := g.(*store_sqlite.Store)
	path, err := store.MainDatabasePath(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.Close())
	reopened, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	g = reopened
	check("restart")
}

func TestRubyBuiltinFileReceiverStaysUnresolved(t *testing.T) {
	files := map[string]string{
		"lib/rubocop/server/cache.rb":  "require_relative '../config_finder'\n\nmodule RuboCop\n  module Server\n    class Cache\n      class << self\n        def project_dir\n          File.expand_path('..')\n        end\n      end\n    end\n  end\nend\n",
		"lib/rubocop/config_finder.rb": "module RuboCop\n  class ConfigFinder\n    class << self\n      def expand_path(path)\n        File.expand_path(path)\n      end\n    end\n  end\nend\n",
		"lib/rubocop/todo_audit.rb":    "module RuboCop\n  class TodoAudit\n    private\n\n    def expand_path(path)\n      File.expand_path(path)\n    end\n  end\nend\n",
	}
	g, idx, _ := indexMarkdownFiles(t, "repo", files)
	path := idx.prefixPath("lib/rubocop/server/cache.rb")
	for e := range g.EdgesByKind(graph.EdgeCalls) {
		if e.FilePath == path && e.Line == 8 {
			assert.Equal(t, "unresolved::*.expand_path", e.To, "built-in File.expand_path must stay open")
			return
		}
	}
	t.Fatalf("no call at %s:8", path)
}

func TestRubyRequireRestoreAfterTargetingProjectFixture(t *testing.T) {
	const (
		relation = "activerecord/test/cases/relation_test.rb"
		model    = "activerecord/test/models/post.rb"
		fixture  = "actionpack/test/fixtures/post_test/post/index.html.erb"
	)
	files := map[string]string{
		relation: "require \"models/post\"\n\nmodule ActiveRecord\n  class RelationTest\n    def test_query\n      FirstPost.all\n    end\n  end\nend\n",
		model:    "class Post < ActiveRecord::Base\nend\n\nclass FirstPost < ActiveRecord::Base\nend\n",
		fixture:  "<html></html>\n",
	}
	g, idx, dir := indexMarkdownFiles(t, "repo", files)
	callTarget := func() string {
		t.Helper()
		path := idx.prefixPath(relation)
		for e := range g.EdgesByKind(graph.EdgeCalls) {
			if e.FilePath == path && e.Line == 6 {
				return e.To
			}
		}
		t.Fatalf("no call in %s", relation)
		return ""
	}
	assert.Equal(t, idx.prefixPath(model)+"::FirstPost", callTarget(), "fresh")
	modelPath := filepath.Join(dir, filepath.FromSlash(model))
	modelBody, err := os.ReadFile(modelPath)
	require.NoError(t, err)
	require.NoError(t, os.Remove(modelPath))
	_, err = idx.IncrementalReindexPaths(dir, []string{modelPath})
	require.NoError(t, err)
	assert.Equal(t, "unresolved::*.all", callTarget(), "removed model opens caller")
	relationPath := idx.prefixPath(relation)
	for e := range g.EdgesByKind(graph.EdgeImports) {
		if e.FilePath == relationPath && e.Line == 1 {
			assert.Equal(t, idx.prefixPath(fixture), e.To, "require targets a project fixture after the model is removed")
		}
	}
	require.NoError(t, os.WriteFile(modelPath, modelBody, 0o644))
	_, err = idx.IncrementalReindexPaths(dir, []string{modelPath})
	require.NoError(t, err)
	assert.Equal(t, idx.prefixPath(model)+"::FirstPost", callTarget(), "restore")
}

// A reopened top-level model stays bound across saves, removal and restore,
// and restoring it refreshes every literal importer even when more than the
// basename-guess cap require it. A nested Namespaced::Post never wins.
func TestRubyRequireReopenedModelAndRestore(t *testing.T) {
	const (
		caller   = "activerecord/test/cases/associations/has_many_associations_test.rb"
		relation = "activerecord/test/cases/relation_test.rb"
		model    = "activerecord/test/models/post.rb"
		reopen   = "activerecord/test/models/comment.rb"
		nested   = "activerecord/test/cases/associations/eager_load_includes_full_sti_class_test.rb"
	)
	files := map[string]string{
		caller:   "require \"models/post\"\nrequire \"models/comment\"\n\nmodule ActiveRecord\n  class HasManyAssociationsTest\n    def test_query\n      Post.all\n    end\n  end\nend\n",
		relation: "require \"models/post\"\nrequire \"models/comment\"\n\nmodule ActiveRecord\n  class RelationTest\n    def test_query\n      FirstPost.all\n    end\n  end\nend\n",
		model:    "require \"models/comment\"\nclass Post < ActiveRecord::Base\nend\nclass FirstPost < ActiveRecord::Base\nend\n",
		reopen:   "class Post < ActiveRecord::Base; end\n",
		nested:   "module Namespaced\n  class Post < ActiveRecord::Base\n  end\nend\n",
	}
	var extra []string
	for i := range 8 {
		file := fmt.Sprintf("activerecord/test/cases/extra_%d_test.rb", i)
		extra = append(extra, file)
		files[file] = "require \"models/post\"\nclass ExtraTest\n  def test_query\n    FirstPost.all\n  end\nend\n"
	}
	g, idx, dir := indexMarkdownFiles(t, "repo", files)
	callTarget := func(file string, line int) string {
		t.Helper()
		path := idx.prefixPath(file)
		for e := range g.EdgesByKind(graph.EdgeCalls) {
			if e.FilePath == path && e.Line == line {
				return e.To
			}
		}
		t.Fatalf("no call at %s:%d", file, line)
		return ""
	}
	check := func(label string) {
		t.Helper()
		postTarget := callTarget(caller, 7)
		assert.Equal(t, idx.prefixPath(model)+"::Post", postTarget, label)
		assert.NotEqual(t, idx.prefixPath(nested)+"::Post", postTarget, label)
		assert.Equal(t, idx.prefixPath(model)+"::FirstPost", callTarget(relation, 7), label)
		for _, file := range extra {
			assert.Equal(t, idx.prefixPath(model)+"::FirstPost", callTarget(file, 4), label+" "+file)
		}
	}
	check("fresh")
	callerPath := filepath.Join(dir, filepath.FromSlash(caller))
	body, err := os.ReadFile(callerPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(callerPath, append(body, "\n# saved\n"...), 0o644))
	require.NoError(t, idx.IndexFile(callerPath))
	check("save")
	modelPath := filepath.Join(dir, filepath.FromSlash(model))
	modelBody, err := os.ReadFile(modelPath)
	require.NoError(t, err)
	require.NoError(t, os.Remove(modelPath))
	_, err = idx.IncrementalReindexPaths(dir, []string{modelPath})
	require.NoError(t, err)
	assert.Equal(t, "unresolved::*.all", callTarget(relation, 7), "removed model opens the caller")
	for _, file := range extra {
		assert.Equal(t, "unresolved::*.all", callTarget(file, 4), "removed model opens "+file)
	}
	assert.Equal(t, idx.prefixPath(reopen)+"::Post", callTarget(caller, 7), "reopened class keeps its link")
	require.NoError(t, os.WriteFile(modelPath, modelBody, 0o644))
	_, err = idx.IncrementalReindexPaths(dir, []string{modelPath})
	require.NoError(t, err)
	check("restore")
}

func rubyClassAttributeFiles() map[string]string {
	return map[string]string{
		"actionpack/lib/action_controller/metal.rb": `require "action_dispatch/middleware/stack"

module ActionController
  class MiddlewareStack < ActionDispatch::MiddlewareStack
    def build(action, app = nil, &block)
      action
    end
  end

  class Metal
    class_attribute :middleware_stack, default: ActionController::MiddlewareStack.new

    def self.action(name)
      app = lambda { |env| env }
      if middleware_stack.any?
        middleware_stack.build(name, app)
      else
        app
      end
    end
  end
end
`,
		"actionpack/lib/action_dispatch/middleware/stack.rb": `module ActionDispatch
  class MiddlewareStack
    class Middleware
      def build(app)
        app
      end
    end

    def build(app = nil, &block)
      app
    end
  end
end
`,
	}
}

func rubyClassAttributeCallLine(files map[string]string) int {
	for i, line := range strings.Split(files["actionpack/lib/action_controller/metal.rb"], "\n") {
		if strings.Contains(line, "middleware_stack.build") {
			return i + 1
		}
	}
	return 0
}

func TestRubyClassAttributeDefaultReceiver(t *testing.T) {
	const metal = "actionpack/lib/action_controller/metal.rb"
	files := rubyClassAttributeFiles()
	line := rubyClassAttributeCallLine(files)
	g, idx, dir := indexMarkdownFiles(t, "repo", files)
	target := idx.prefixPath(metal) + "::MiddlewareStack.build"
	callTarget := func() string {
		t.Helper()
		path := idx.prefixPath(metal)
		for e := range g.EdgesByKind(graph.EdgeCalls) {
			if e.FilePath == path && e.Line == line {
				return e.To
			}
		}
		t.Fatalf("no call at %s:%d", metal, line)
		return ""
	}
	assert.Equal(t, target, callTarget(), "fresh")
	metalPath := filepath.Join(dir, filepath.FromSlash(metal))
	body, err := os.ReadFile(metalPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(metalPath, append(body, "\n# saved\n"...), 0o644))
	require.NoError(t, idx.IndexFile(metalPath))
	assert.Equal(t, target, callTarget(), "save")
}

// Removing the new receiver metadata recreates an older extractor's calls.
type rubyWithoutReceiverType struct{ parser.Extractor }

func (e rubyWithoutReceiverType) Extract(file string, src []byte) (*parser.ExtractionResult, error) {
	result, err := e.Extractor.Extract(file, src)
	if result != nil {
		for _, edge := range result.Edges {
			delete(edge.Meta, "receiver_type")
		}
	}
	return result, err
}

func TestRubyClassAttributeDefaultReceiverWarmUpgrade(t *testing.T) {
	const metal = "actionpack/lib/action_controller/metal.rb"
	files := rubyClassAttributeFiles()
	line := rubyClassAttributeCallLine(files)
	root := t.TempDir()
	for name, body := range files {
		writeFileMk(t, filepath.Join(root, filepath.FromSlash(name)), body)
	}
	entry := config.RepoEntry{Path: root, Name: "repo"}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "index.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	reg := parser.NewRegistry()
	ruby := languages.NewRubyExtractor()
	reg.Register(rubyWithoutReceiverType{ruby})
	seed := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	_, err = seed.ReconcileRepoCtx(t.Context(), entry, nil)
	require.NoError(t, err)
	path := "repo/" + metal
	callTarget := func() string {
		t.Helper()
		for e := range store.EdgesByKind(graph.EdgeCalls) {
			if e.FilePath == path && e.Line == line {
				return e.To
			}
		}
		t.Fatalf("no call at %s:%d", path, line)
		return ""
	}
	target := path + "::MiddlewareStack.build"
	assert.NotEqual(t, target, callTarget(), "old extractor leaves the class attribute receiver unresolved")
	previous := seed.GetIndexer(entry.Name).FileMtimes()
	state, found, err := store.GetRepoIndexState(entry.Name)
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, map[string]int{"ruby": 6})
	require.NoError(t, store.SetRepoIndexState(state))

	reg.Register(ruby)
	restarted := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
	result, err := restarted.ReconcileRepoCtx(t.Context(), entry, previous)
	require.NoError(t, err)
	require.Equal(t, len(files), result.StaleFileCount)
	assert.Equal(t, target, callTarget(), "upgrade")
}

func rubyClassAttributeShadowFiles() map[string]string {
	return map[string]string{
		"app/models/attribute_owner.rb": `class DefaultTarget
  def self.render
    :default
  end
end

class LocalTarget
  def self.render
    :local
  end
end

class AttributeOwner
  class_attribute :resource, default: DefaultTarget.new

  def self.use_local
    resource = LocalTarget.new
    resource.render
  end

  def self.use_parameter(resource)
    resource.render
  end

  def self.use_case_pattern(payload)
    case payload
    in { resource: }
      resource.render
    end
  end

  def self.use_rightward_pattern(payload)
    payload => { resource: }
    resource.render
  end

  def self.use_reader
    resource.render
  end
end
`,
	}
}

func rubyClassAttributeRenderLines(files map[string]string) []int {
	var lines []int
	for i, line := range strings.Split(files["app/models/attribute_owner.rb"], "\n") {
		if strings.Contains(line, "resource.render") {
			lines = append(lines, i+1)
		}
	}
	return lines
}

func TestRubyClassAttributeDefaultReceiverSkipsLocalShadowing(t *testing.T) {
	const file = "app/models/attribute_owner.rb"
	files := rubyClassAttributeShadowFiles()
	lines := rubyClassAttributeRenderLines(files)
	require.Len(t, lines, 5)
	localLine, parameterLine, caseLine, rightwardLine, readerLine := lines[0], lines[1], lines[2], lines[3], lines[4]
	g, idx, dir := indexMarkdownFiles(t, "repo", files)
	prefix := idx.prefixPath(file)
	callTarget := func(line int) string {
		t.Helper()
		for e := range g.EdgesByKind(graph.EdgeCalls) {
			if e.FilePath == prefix && e.Line == line {
				return e.To
			}
		}
		t.Fatalf("no call at %s:%d", file, line)
		return ""
	}
	expected := prefix + "::DefaultTarget.render"
	check := func(label string) {
		t.Helper()
		assert.Equal(t, expected, callTarget(readerLine), label+" reader")
		for name, line := range map[string]int{
			"local": localLine, "parameter": parameterLine,
			"case pattern": caseLine, "rightward pattern": rightwardLine,
		} {
			assert.Equal(t, "unresolved::*.render", callTarget(line), label+" "+name)
		}
	}
	check("fresh")
	path := filepath.Join(dir, filepath.FromSlash(file))
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(body, "\n# saved\n"...), 0o644))
	require.NoError(t, idx.IndexFile(path))
	check("save")
}
