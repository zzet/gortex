#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS='-O2 -g -fno-strict-aliasing' CGO_CXXFLAGS='-O2 -g -fno-strict-aliasing'
base=7a1e40ab4bf3f04af101ccd1bb9a619f59b8018f
head=732affbdfdd31b875792b5baceb7e94a5dd506a4
test "$PART" = 1
git fetch -q origin +refs/pull/3638/head:refs/remotes/pr/3638
test "$(git rev-parse refs/remotes/pr/3638)" = "$head"
ruby --version
ruby - <<'RUBYCONTROL'
class DefaultTarget
  def render
    :default
  end
end
class LocalTarget
  def render
    :local
  end
end
class Object
  def self.class_attribute(name, default:)
    define_singleton_method(name) { default }
  end
end

class Controller
  class_attribute :resource, default: DefaultTarget.new

  def self.use_default
    resource.render
  end

  def self.use_local
    resource = LocalTarget.new
    resource.render
  end

  def self.use_keyword(resource:)
    resource.render
  end

  def self.use_block(input)
    input.each do |resource|
      resource.render
    end
  end

  def self.use_pattern(input)
    case input
    in {resource:}
      resource.render
    end
  end

  def self.use_rightward(input)
    input => {resource:}
    resource.render
  end

  def self.use_unrelated_pin(input, expected)
    case input
    in {resource: ^expected}
      resource.render
    end
  end
end

raise "default control failed" unless Controller.use_default == :default
raise "ordinary local failed" unless Controller.use_local == :local
raise "keyword parameter failed" unless Controller.use_keyword(resource: LocalTarget.new) == :local
seed = {resource: LocalTarget.new}
raise "case pattern failed" unless Controller.use_pattern(seed) == :local
raise "rightward pattern failed" unless Controller.use_rightward(seed) == :local
raise "pinned value shadowed the reader" unless Controller.use_unrelated_pin(seed, seed[:resource]) == :default
puts "RUBY RUNTIME default reader and both pattern bindings verified"
RUBYCONTROL
cat > "$RUNNER_TEMP/ruby_scope_probe.go" <<'GOCONTROL'
//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestProbeRubyClassAttributePatternShadow(t *testing.T) {
	const caller = "controller.rb"
	const src = `require_relative 'default_target'
require_relative 'local_target'

class Controller
  class_attribute :resource, default: DefaultTarget.new

  def self.use_default
    resource.render
  end

  def self.use_local
    resource = LocalTarget.new
    resource.render
  end

  def self.use_keyword(resource:)
    resource.render
  end

  def self.use_block(input)
    input.each do |resource|
      resource.render
    end
  end

  def self.use_pattern(input)
    case input
    in {resource:}
      resource.render
    end
  end

  def self.use_rightward(input)
    input => {resource:}
    resource.render
  end

  def self.use_unrelated_pin(input, expected)
    case input
    in {resource: ^expected}
      resource.render
    end
  end
end
`
	g, idx, dir := indexMarkdownFiles(t, "repo", map[string]string{
		caller:              src,
		"default_target.rb": "class DefaultTarget\n  def render\n    :default\n  end\nend\n",
		"local_target.rb":   "class LocalTarget\n  def render\n    :local\n  end\nend\n",
	})
	inspect := func(stage string) {
		t.Helper()
		labels := []string{"class_attribute", "lexical_local", "keyword_parameter", "block_parameter", "match_pattern", "rightward_match", "pinned_value"}
		var lines []int
		for i, line := range strings.Split(src, "\n") {
			if strings.TrimSpace(line) == "resource.render" {
				lines = append(lines, i+1)
			}
		}
		if len(lines) != len(labels) {
			t.Fatalf("wanted %d call-site markers, have %v", len(labels), lines)
		}
		for j, line := range lines {
			witness := struct {
				name string
				line int
			}{labels[j], line}
			found := false
			for e := range g.EdgesByKind(graph.EdgeCalls) {
				if e.FilePath != idx.prefixPath(caller) || e.Line != witness.line || !strings.HasSuffix(e.To, "render") {
					continue
				}
				found = true
				t.Logf("RUBY CLASS ATTRIBUTE LOCAL stage=%s witness=%s to=%s origin=%s receiver=%v", stage, witness.name, e.To, e.Origin, e.Meta["receiver_type"])
			}
			if !found {
				t.Fatalf("no call row at %s line %d", witness.name, witness.line)
			}
		}
	}
	inspect("fresh")
	path := filepath.Join(dir, caller)
	if err := os.WriteFile(path, []byte(src+"\n# ordinary save\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := idx.IndexFile(path); err != nil {
		t.Fatal(err)
	}
	inspect("save")
}
GOCONTROL

for side in base trial; do
  revision="$base"
  if [ "$side" = trial ]; then revision="$head"; fi
  work="$RUNNER_TEMP/ruby-scope-$side"
  git worktree add -q --detach "$work" "$revision"
  cp "$RUNNER_TEMP/ruby_scope_probe.go" "$work/internal/indexer/validation_ruby_pattern_scope_test.go"
  (
    cd "$work"
    go test -trimpath -tags gortex_indexer_sharded,gortex_indexer_shard2 \
      ./internal/indexer -run '^TestProbeRubyClassAttributePatternShadow$' -count=1 -v
  ) | tee "$RUNNER_TEMP/ruby-scope-$side.log"
done
test "$(grep -c 'witness=match_pattern .*DefaultTarget.render origin=ast_resolved' "$RUNNER_TEMP/ruby-scope-base.log")" = 2
test "$(grep -c 'witness=rightward_match .*DefaultTarget.render origin=ast_resolved' "$RUNNER_TEMP/ruby-scope-base.log")" = 2
if grep -E 'witness=(match_pattern|rightward_match) .*DefaultTarget.render origin=ast_resolved' "$RUNNER_TEMP/ruby-scope-trial.log"; then exit 1; fi
test "$(grep -c 'witness=class_attribute .*DefaultTarget.render origin=ast_resolved' "$RUNNER_TEMP/ruby-scope-trial.log")" = 2
test "$(grep -c 'witness=pinned_value .*DefaultTarget.render origin=ast_resolved' "$RUNNER_TEMP/ruby-scope-trial.log")" = 2
printf 'RESULT pattern captures stay local and a hash pin preserves the generated reader\n'
