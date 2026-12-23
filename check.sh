#!/usr/bin/env bash
# 1. Holds single moments of an edit open and asks who calls the edited code
#    then, on three versions: the release, main, and main with the change.
# 2. Runs the loaded read test on main without (old) and with the change (new)
#    and compares the reads of the same step with each other.
set -euo pipefail

released=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2 # v0.64.14
current=dc45c8ae67ec59677d1049ab4bc21b33d91df150  # main
change=(9b8b27afc4602fe2a20bb286c2736a2bd1a9ada3 07b824b81f6aa5458342bc07562d34f0970487fe 2529cd8042bc2fe837d4be10f52403571676ecac)
changed_tree=08bcd585e54bc8e44c126fe8b6f375396ff6c057

main() {
  local out version block=0 end
  out=$(mktemp -d)
  nproc; free -m | sed -n 1,2p
  moments_test "$out/moments.go"
  build "$out/released" "$released"
  build "$out/old" "$current"
  build "$out/new" "$current" "${change[@]}"
  git checkout -q --detach "$current"
  cd internal/mcp
  for version in released old new; do
    run "$out" "$version" 1 "$out/moments-$version.log" '^TestFreshCallersDuringAnUnfinishedEdit$' 600
    echo; echo "== moments of an unfinished edit, $version"
    cat "$out/moments-$version.log"
  done
  for block in $(seq 10); do
    run "$out" new 1 "$out/superseded-$block.log" '^TestSharedReceiptSupersededReadStillAnswers$' 150
    [ "$block" != 1 ] && tail -1 "$out/superseded-$block.log" | grep -q '^exit code 0 ' || cat "$out/superseded-$block.log"
  done
  echo "test of superseded reads: $(grep -h -c '^exit code 0 ' "$out"/superseded-*.log | awk '{ n += $1 } END { print n }') of 10 runs pass"
  echo; echo "== summary of the moments"
  for version in released old new; do
    grep -h 'MOMENT\|AT REST\|^    --- \|^        --- ' "$out/moments-$version.log" | cut -c1-420 | sed "s/^/$version /"
  done

  block=0; end=$((SECONDS + 30 * 60))
  while [ $SECONDS -lt $end ]; do
    for version in old new new old; do
      block=$((block + 1))
      for copy in 1 2 3 4; do
        run "$out" "$version" "$copy" "$out/loaded-$version-$block-$copy.log" '^TestSharedFileOwnReceiptsReachExactRelationsAtFourEditsPerSecond$' 150 &
      done
      wait
    done
  done
  python3 "$out/pairs.py" "$out" 4
}

build() {
  local target=$1 commit=$2
  shift 2
  git checkout -q --detach "$commit"
  if [ $# -gt 0 ]; then
    git cherry-pick --no-commit "$@"
    [ "$(git write-tree)" = "$changed_tree" ]
  fi
  cp "${target%/*}/moments.go" internal/mcp/fresh_callers_unfinished_edit_test.go
  echo "== build ${target##*/}: $commit ${*:+with $*}"
  go test -c -o "$target.test" -tags=gortex_mcp_sharded,gortex_mcp_shard1 \
    -race -gcflags=modernc.org/sqlite/lib=-race=false '-gcflags=modernc.org/libc/...=-race=false' \
    -cover -covermode=atomic ./internal/mcp
  rm internal/mcp/fresh_callers_unfinished_edit_test.go
  git reset -q --hard
  date -u +%T
}

# run <dir> <version> <copy> <log> <test> <seconds>
run() {
  local dir=$1/w$3 code=0
  mkdir -p "$dir/h" "$dir/t"
  HOME=$dir/h TMPDIR=$dir/t XDG_CONFIG_HOME=$dir/h/.config XDG_CACHE_HOME=$dir/h/.cache \
    XDG_DATA_HOME=$dir/h/.local/share XDG_STATE_HOME=$dir/h/.local/state \
    timeout -k 10 $(($6 + 30)) "$1/$2.test" -test.run "$5" -test.v -test.paniconexit0 -test.timeout="$6s" \
    -test.coverprofile="$dir/cover.out" > "$4" 2>&1 || code=$?
  echo "exit code $code load $(cut -d' ' -f1 /proc/loadavg)" >> "$4"
}

moments_test() {
  cat > "$1" <<'GO'
//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

// logStop stops the goroutine that writes one chosen log message.
type logStop struct {
	zapcore.LevelEnabler
	message string
	armed   atomic.Bool
	reached chan struct{}
	resumed chan struct{}
	resume  func()
}

func newLogStop(message string) *logStop {
	stop := &logStop{LevelEnabler: zapcore.DebugLevel, message: message, reached: make(chan struct{}), resumed: make(chan struct{})}
	stop.resume = sync.OnceFunc(func() { close(stop.resumed) })
	return stop
}

func (c *logStop) With([]zapcore.Field) zapcore.Core { return c }

func (c *logStop) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if entry.Message == c.message && c.armed.CompareAndSwap(true, false) {
		return checked.AddCore(entry, c)
	}
	return checked
}

func (c *logStop) Write(zapcore.Entry, []zapcore.Field) error {
	close(c.reached)
	<-c.resumed
	return nil
}

func (c *logStop) Sync() error { return nil }

// slowProofStore lets chosen reads of one file run into their time limit, as
// they do on a busy store.
type slowProofStore struct {
	*store_sqlite.Store
	file string
	// finished holds a finished edit's own check, which has no time limit.
	finished atomic.Pointer[chan struct{}]
	// proofs and links count the limited reads that still run out of time,
	// held those that did.
	proofs, links, held atomic.Int32
}

// runsOut waits until a short time limit has ended while reads are left that
// must meet a busy store. A read without a short limit is not held.
func (s *slowProofStore) runsOut(ctx context.Context, left *atomic.Int32) bool {
	limit, ok := ctx.Deadline()
	if !ok || time.Until(limit) > time.Second || left.Add(-1) < 0 {
		return false
	}
	s.held.Add(1)
	<-ctx.Done()
	return true
}

func (s *slowProofStore) FileMetasByPaths(prefix string, files []string) (map[string]graph.FileMetaRow, error) {
	if hold := s.finished.Load(); hold != nil && slices.Contains(files, s.file) {
		<-*hold
	}
	return s.Store.FileMetasByPaths(prefix, files)
}

func (s *slowProofStore) FileMetasByPathsContext(ctx context.Context, prefix string, files []string) (map[string]graph.FileMetaRow, error) {
	if slices.Contains(files, s.file) && s.runsOut(ctx, &s.proofs) {
		return nil, ctx.Err()
	}
	return s.Store.FileMetasByPathsContext(ctx, prefix, files)
}

func (s *slowProofStore) GetOutEdgesByNodeIDsWithMetadataContext(ctx context.Context, ids []string, limit int) (map[string][]*graph.Edge, bool, error) {
	inFile := func(id string) bool { return strings.HasPrefix(id, s.file+"::") }
	if slices.ContainsFunc(ids, inFile) && s.runsOut(ctx, &s.links) {
		return nil, false, ctx.Err()
	}
	return s.Store.GetOutEdgesByNodeIDsWithMetadataContext(ctx, ids, limit)
}

type unfinishedEditLanguage struct {
	name, ext, target, caller, anchor, calls, later string
}

var unfinishedEditLanguages = []unfinishedEditLanguage{
	{
		name: "TypeScript import alias", ext: "ts",
		target: "export function target(): number {\n  return 1;\n}\n",
		caller: "import { target } from './target';\nimport { target as renamed } from './target';\n\n// more\n",
		anchor: "// more\n",
		calls:  "export function plain(): number {\n  return target();\n}\n\nexport function other(): number {\n  return renamed();\n}\n\n",
		later:  "export function later(): number {\n  return target();\n}\n\n",
	},
	{
		name: "Python import alias", ext: "py",
		target: "def target():\n    return 1\n",
		caller: "from target import target\nfrom target import target as renamed\n\n\n# more\n",
		anchor: "# more\n",
		calls:  "def plain():\n    return target()\n\n\ndef other():\n    return renamed()\n\n\n",
		later:  "def later():\n    return target()\n\n\n",
	},
	{
		name: "Go function value", ext: "go",
		target: "package repo\n\nfunc target() int { return 1 }\n\nfunc run(f func() int) int { return f() }\n",
		caller: "package repo\n\n// more\n",
		anchor: "// more\n",
		calls:  "func plain() int { return target() }\n\nfunc other() int { return run(target) }\n\n",
		later:  "func later() int { return target() }\n\n",
	},
}

// unfinishedEditFixture is a server over a real store with a started watcher,
// wired as the daemon wires it.
type unfinishedEditFixture struct {
	server   *Server
	store    *slowProofStore
	indexers *indexer.MultiIndexer
	watcher  *indexer.MultiWatcher
	linked   *logStop
	ctx      context.Context
	prefix   string
	path     string // the edited file
	target   string // the symbol whose callers are read
	calls    atomic.Int64
}

func newUnfinishedEditFixture(t *testing.T, lang unfinishedEditLanguage) *unfinishedEditFixture {
	t.Helper()
	selectedProjectionRegistry(t)
	refIsolateGit(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	root := filepath.Join(base, "repo")
	require.NoError(t, os.Mkdir(root, 0o755))
	refWriteFiles(t, root, map[string]string{"target." + lang.ext: lang.target, "caller." + lang.ext: lang.caller})
	refGit(t, root, "init", "--initial-branch=main")
	refGit(t, root, "add", "-A")
	refGit(t, root, "commit", "-m", "start")

	global := &config.GlobalConfig{}
	global.SetConfigPath(filepath.Join(base, "config.yaml"))
	require.NoError(t, global.Save())
	configs, err := config.NewConfigManager(filepath.Join(base, "config.yaml"))
	require.NoError(t, err)
	store, err := store_sqlite.Open(filepath.Join(base, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// The watcher logs this line once an edit's calls are linked and its other
	// work has run, and before it reports the edit finished.
	linked := newLogStop("graph patch complete")
	logger := zap.New(linked)
	indexers := indexer.NewMultiIndexer(store, testRegistry(), search.NewNull(), configs, logger)
	leases := graphview.NewLeaseManager()
	lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		MultiIndexer: indexers, ConfigManager: configs, Graph: store, Logger: zap.NewNop(), ViewLeases: leases,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = lifecycle.Close() })
	watcher, err := indexer.NewMultiWatcher(indexers, map[string]config.WatchConfig{}, logger)
	require.NoError(t, err)
	require.NoError(t, watcher.Start())
	lifecycle.SetWatcherSource(func() indexer.RepoWatcher { return watcher })
	t.Cleanup(func() {
		lifecycle.SetWatcherSource(nil)
		require.NoError(t, watcher.Stop())
	})
	registered, err := lifecycle.Register(context.Background(), config.RepoEntry{Path: root, Name: "repo"}, store_sqlite.IntentSourceCLITrack)
	require.NoError(t, err)
	indexers.CompleteStartupRelations()

	srv := NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer: indexers, ConfigManager: configs, CheckoutLifecycle: lifecycle, EditAckMode: config.EditAckLocal,
	})
	t.Cleanup(srv.DrainBackground)
	slow := &slowProofStore{Store: store, file: registered.Prefix + "/caller." + lang.ext}
	srv.graph = slow
	srv.SetMaterializer(&graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases})
	srv.PublishReadiness("ready", true, nil)
	srv.SetWatcher(watcher)
	// The test decides whether the edit's own file event has been seen.
	watcher.OnSourceEvent(func(string) {})

	const session = "unfinished-edit"
	require.NoError(t, srv.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { srv.DisconnectSession(session) })
	ctx := srv.WithClientSession(WithClientConnection(WithSessionCWD(WithSessionID(t.Context(), session), root)), session)
	srv.NoteSessionToolPolicy(session, "all", "defer")
	initializeOn(t, srv, ctx, session)
	srv.MCPServer().HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	t.Cleanup(linked.resume)
	return &unfinishedEditFixture{
		server: srv, store: slow, indexers: indexers, watcher: watcher, linked: linked, ctx: ctx, prefix: registered.Prefix,
		path: filepath.Join(root, "caller."+lang.ext), target: registered.Prefix + "/target." + lang.ext + "::target",
	}
}

func (f *unfinishedEditFixture) call(tool string, args map[string]any) (*mcplib.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(f.ctx, 20*time.Second)
	defer cancel()
	args["format"] = "json"
	return externalVersionRegisteredCall(f.server, ctx, int(100+f.calls.Add(1)), tool, args)
}

func (f *unfinishedEditFixture) edit(before, after string) error {
	res, err := f.call("edit_file", map[string]any{"path": f.path, "old_string": before, "new_string": after})
	if err != nil {
		return err
	}
	if res.IsError {
		return errors.New(resultText(res))
	}
	return nil
}

// callersAnswer is a caller read as the client sees it.
type callersAnswer struct {
	names   []string
	says    string // what the answer says about its own state
	refusal string
	text    string
}

func (f *unfinishedEditFixture) callers(t *testing.T) callersAnswer {
	t.Helper()
	res, err := f.call("get_callers", map[string]any{
		"id": f.target, "depth": 1, "limit": 100, "max_bytes": 0, "require_fresh": true, "freshness_scope": "relations",
	})
	require.NoError(t, err)
	answer := callersAnswer{text: resultText(res)}
	if res.IsError {
		answer.refusal = answer.text
		return answer
	}
	payload := resultJSON(t, res)
	edges, _ := payload["edges"].([]any)
	for _, edge := range edges {
		from, _ := edge.(map[string]any)["from"].(string)
		if file, name, ok := strings.Cut(from, "::"); ok && file == f.store.file {
			answer.names = append(answer.names, name)
		}
	}
	slices.Sort(answer.names)
	answer.names = slices.Compact(answer.names)
	freshness, _ := payload["freshness"].(map[string]any)
	answer.says = fmt.Sprintf("%v, pending files %v", freshness["graph_freshness"], freshness["pending_files"])
	return answer
}

func (f *unfinishedEditFixture) awaitLinked(t *testing.T) {
	t.Helper()
	select {
	case <-f.linked.reached:
	case <-time.After(20 * time.Second):
		t.Fatal("the edit's calls were not linked")
	}
	require.False(t, f.watcher.TierState(f.path).RelationsAt.IsZero(), "the calls must be published")
}

func (f *unfinishedEditFixture) awaitFinished(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return f.watcher.TierState(f.path).Generation == 0 }, 20*time.Second, 5*time.Millisecond, "the edit must finish")
}

// atRest reads the callers once all work is done and no pending copy is left.
// A copy that a read built is only dropped by a later read.
func (f *unfinishedEditFixture) atRest(t *testing.T) callersAnswer {
	t.Helper()
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		answer := f.callers(t)
		if answer.refusal == "" && liveEntry(pendingFileProjections, f.path) == nil && f.watcher.TierState(f.path).Generation == 0 {
			return answer
		}
		if time.Now().After(until) {
			t.Fatalf("work is still open after 20 s; the last answer: %s", answer.text)
		}
	}
}

// A caller read that asks for a fresh answer gets every caller or a refusal,
// whatever moment of an edit it meets.
func TestFreshCallersDuringAnUnfinishedEdit(t *testing.T) {
	moments := []struct {
		name string
		want []string
		read func(t *testing.T, f *unfinishedEditFixture, lang unfinishedEditLanguage, edit func()) callersAnswer
	}{
		{"calls linked, edit not finished", []string{"other", "plain"}, func(t *testing.T, f *unfinishedEditFixture, _ unfinishedEditLanguage, edit func()) callersAnswer {
			f.linked.armed.Store(true)
			edit()
			f.awaitLinked(t)
			return f.callers(t)
		}},
		{"calls linked, edit not finished, file event seen", []string{"other", "plain"}, func(t *testing.T, f *unfinishedEditFixture, _ unfinishedEditLanguage, edit func()) callersAnswer {
			f.linked.armed.Store(true)
			edit()
			f.awaitLinked(t)
			pendingFileProjections.markSuspect(f.path)
			time.AfterFunc(300*time.Millisecond, f.linked.resume)
			return f.callers(t)
		}},
		{"calls linked, edit not finished, store busy", []string{"other", "plain"}, func(t *testing.T, f *unfinishedEditFixture, _ unfinishedEditLanguage, edit func()) callersAnswer {
			f.linked.armed.Store(true)
			edit()
			f.awaitLinked(t)
			f.store.links.Store(1)
			return f.callers(t)
		}},
		{"edit finished, store busy", []string{"other", "plain"}, func(t *testing.T, f *unfinishedEditFixture, _ unfinishedEditLanguage, edit func()) callersAnswer {
			hold := make(chan struct{})
			f.store.finished.Store(&hold)
			defer func() {
				f.store.finished.Store(nil)
				close(hold)
			}()
			edit()
			f.awaitFinished(t)
			require.NotNil(t, liveEntry(pendingFileProjections, f.path), "the pending copy must still be there")
			f.store.proofs.Store(1)
			return f.callers(t)
		}},
		{"newer edit during the read", []string{"later", "other", "plain"}, func(t *testing.T, f *unfinishedEditFixture, lang unfinishedEditLanguage, edit func()) callersAnswer {
			edit()
			f.atRest(t)
			var once sync.Once
			freshReadReplaceProbe = func() {
				once.Do(func() {
					var release func()
					for held, until := false, time.Now().Add(5*time.Second); !held; time.Sleep(time.Millisecond) {
						if release, held = f.indexers.TryRepositoryMutationLanesFor(indexer.OutputEntryContractRepair, []string{f.prefix}); !held && time.Now().After(until) {
							t.Error("the repository stayed busy")
							return
						}
					}
					time.AfterFunc(500*time.Millisecond, release)
					if err := f.edit(lang.anchor, lang.later+lang.anchor); err != nil {
						t.Errorf("the newer edit: %v", err)
					}
				})
			}
			t.Cleanup(func() { freshReadReplaceProbe = nil })
			return f.callers(t)
		}},
	}
	for _, lang := range unfinishedEditLanguages {
		for _, moment := range moments {
			t.Run(lang.name+"/"+moment.name, func(t *testing.T) {
				f := newUnfinishedEditFixture(t, lang)
				started := time.Now()
				got := moment.read(t, f, lang, func() {
					require.NoError(t, f.edit(lang.anchor, lang.calls+lang.anchor))
				})
				t.Logf("MOMENT %s | %s | callers %v of %v | says: %s | refused: %.300s | %d ms, %d store reads ran out of time\n%.2500s", lang.name, moment.name,
					got.names, moment.want, got.says, got.refusal, time.Since(started).Milliseconds(), f.store.held.Load(), got.text)
				f.linked.resume()
				rest := f.atRest(t)
				t.Logf("AT REST %s | %s | callers %v | says: %s", lang.name, moment.name, rest.names, rest.says)
				require.Equal(t, moment.want, rest.names, "the callers once all work is done")
				if got.refusal == "" {
					require.Equal(t, moment.want, got.names, "the callers during the edit; the answer says %s", got.says)
				}
			})
		}
	}
}
GO
  cat > "${1%/*}/pairs.py" <<'PY'
import collections, datetime, glob, json, os, re, statistics, sys

out, copies = sys.argv[1], sys.argv[2]
reference = 'reference own receipt first replies: '


def pct(values, p):
    values = sorted(values)
    return values[min(len(values) - 1, int(p * len(values)))] if values else float('nan')


def line(values):
    return f'median {pct(values, .5):.0f}, p90 {pct(values, .9):.0f}, p99 {pct(values, .99):.0f}, longest {max(values, default=0):.0f}'


def seconds(stamp):
    stamp = re.sub(r'\.(\d+)', lambda m: '.' + (m.group(1) + '000000')[:6], stamp.replace('Z', '+00:00'))
    return datetime.datetime.fromisoformat(stamp).timestamp()


def restarted(row):
    reply = (row.get('first_responses') or {}).get('get_callers') or {}
    trace = (reply.get('_meta') or {}).get('gortex_projection_predicate') or {}
    return isinstance(trace.get('first_refusal'), dict)


runs, failed, loads = {}, collections.Counter(), collections.defaultdict(list)
for path in glob.glob(f'{out}/loaded-*-*-*.log'):
    _, version, block, copy = os.path.basename(path)[:-4].split('-')
    text = open(path, encoding='utf-8', errors='replace').read()
    code, load = re.findall(r'^exit code (\d+) load ([0-9.]+)$', text, re.M)[-1]
    failed[version] += code != '0'
    loads[version].append(float(load))
    steps = runs[version, int(block), int(copy)] = {}
    for text_line in text.splitlines():
        if reference in text_line:
            row = json.loads(text_line.split(reference, 1)[1])
            if row['population'] == 'loaded':
                steps[row['stream'], row['edit']] = row

for version in ('old', 'new'):
    rows = [row for key, steps in runs.items() if key[0] == version for row in steps.values()]
    refused = collections.Counter(re.sub(r'\d+', 'N', re.sub(r'"(wait_deadline|requested_view)":"[^"]*",?', '', row['error']))[:230] for row in rows if row['error'] != '<nil>')
    print(f'RESULT {version}: {len(loads[version])} runs, {failed[version]} failed; {len(rows)} loaded reads, {sum(refused.values())} refused, '
          f'{sum(restarted(row) and row["error"] == "<nil>" for row in rows)} answered after a restart; {copies} copies side by side, load '
          f'{min(loads[version]):.1f}/{statistics.median(loads[version]):.1f}/{max(loads[version]):.1f} (lowest/median/highest)')
    for reason, count in refused.most_common():
        print(f'  {count} refused: {reason}')

# A block is old new new old. Each old run is compared with the new run next to it, step by step.
outcome, pairs = collections.Counter(), []
for (version, block, copy), steps in runs.items():
    if version != 'old':
        continue
    partner = runs.get(('new', block + 1 if block % 4 == 1 else block - 1, copy), {})
    for step in steps.keys() & partner.keys():
        old, new = steps[step], partner[step]
        outcome['old ' + ('answered' if old['error'] == '<nil>' else 'refused') + ', new ' + ('answered' if new['error'] == '<nil>' else 'refused')] += 1
        if old['error'] == new['error'] == '<nil>':
            pairs.append((old, new))
print('\nPAIRS of the same step:', dict(outcome))
groups = {
    'all steps answered in both versions': pairs,
    'neither version started over': [p for p in pairs if not restarted(p[0]) and not restarted(p[1])],
    'only the new version started over': [p for p in pairs if not restarted(p[0]) and restarted(p[1])],
    'only the old version started over': [p for p in pairs if restarted(p[0]) and not restarted(p[1])],
    'both started over': [p for p in pairs if restarted(p[0]) and restarted(p[1])],
}
for name, start in (('from the published links to both answers', 'relations_at'), ('from the start of the edit to both answers', 'offered_at')):
    print(f'\nms {name}')
    for group, members in groups.items():
        if not members:
            continue
        took = [[1000 * (seconds(row['readbacks_finished_at']) - seconds(row[start])) for row in pair] for pair in members]
        difference = [new - old for old, new in took]
        print(f'  {group}: {len(members)}')
        print(f'    old: {line([old for old, _ in took])}')
        print(f'    new: {line([new for _, new in took])}')
        print(f'    new minus old, step by step: {line(difference)}; the new version is slower in {sum(d > 0 for d in difference)}, by more than 100 ms in {sum(d > 100 for d in difference)}, faster by more than 100 ms in {sum(d < -100 for d in difference)}')
PY
}

main
exit
