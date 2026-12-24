#!/bin/bash
# After a large project has joined a store with a small one, the statistics of the edges are refreshed right after those of the nodes.
# The tests, and how long a save takes before and after the next commit. Both parts run both versions on one machine, in opposite order.
# The rule, fixed before the start, for each part: with the change and before any commit, the median until the links of a save are there is at most 8 s
# for store.go and 1.5 s for file_replace_evict.go; no median is more than 10 % and 0.2 s above the one without the change; and no statement of a save
# starts to walk a table or a generation with the fresh statistics (lines with LOOK are judged by hand).
set -uo pipefail
cd "$(git rev-parse --show-toplevel)" || exit 2
bad=0
PY=python3 race=(-race -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
release=9c9e5c224a63a3d6104ede376fc38ddbf76a17e2
base=23c7e0ade304c4ccd070d52d0b3dc96ca43d3e26
project=137d7a34c55fbf0129f9d00a1cfa6cd587e1294d
changed=$(git rev-parse HEAD)
work=${RUNNER_TEMP:-/tmp}/stats
mkdir -p "$work"
for c in $release $base $project; do git cat-file -e "$c" 2>/dev/null || git fetch -q origin "$c" || { echo "no commit $c"; exit 1; }; done
go mod download
say() { echo "== $(date -u +%T) $*"; }
step() { local n=$1; shift; say "$n"; if "$@"; then echo "OK   $n"; else echo "FAIL $n"; bad=1; fi; }
names() { echo "^($(grep -hoE '^func (Test[A-Za-z0-9_]+)' "$@" | awk '{print $2}' | sort -u | grep -v '^TestMain$' | paste -sd'|' -))\$"; }
# tests <label> <package> <timeout> <run pattern> [flags...]
tests() {
  local n=$1 p=$2 t=$3 r=$4; shift 4
  say "$n"
  go test ${race[@]+"${race[@]}"} -count=1 "$@" -timeout "$t" -run "$r" -json "$p" > out.json 2> err.txt
  local rc=$?
  $PY - "$n" "$rc" <<'PY'
import json, sys
label, rc = sys.argv[1], sys.argv[2]
status, out, took, other = {}, {}, {}, []
for line in open('out.json', encoding='utf-8', errors='replace'):
    try:
        e = json.loads(line)
    except ValueError:
        other.append(line.rstrip()); continue
    t = e.get('Test')
    if e.get('Action') == 'output':
        out.setdefault(t, []).append(e.get('Output', ''))
    elif t and e.get('Action') in ('pass', 'fail', 'skip'):
        if status.get(t) != 'fail':
            status[t] = e['Action']
        took[t] = max(took.get(t, 0), e.get('Elapsed', 0))
top = {t: s for t, s in status.items() if '/' not in t}
count = lambda s: sum(1 for v in top.values() if v == s)
print(f"{label}: exit {rc}, passed {count('pass')}, failed {count('fail')}, skipped {count('skip')}")
print('  longest: ' + ', '.join(f'{t} {took[t]:.1f} s' for t in sorted(top, key=took.get, reverse=True)[:6]))
show = lambda t, n: print(''.join(out.get(t, []))[-n:].encode('ascii', 'replace').decode())
for t, s in sorted(status.items()):
    if s == 'fail':
        print(f"--- FAILED {t}"); show(t, 6000)
for t in sorted((set(out) - {None}) - set(status)):
    print(f"--- NO RESULT {t}"); show(t, 3000)
if rc != '0':
    show(None, 6000)
    print('\n'.join(other)[-3000:].encode('ascii', 'replace').decode())
    print(open('err.txt', encoding='utf-8', errors='replace').read()[-6000:].encode('ascii', 'replace').decode())
PY
  if [ $rc = 0 ]; then echo "OK   $n"; else echo "FAIL $n"; bad=1; fi
}
finish() { say "result: $bad"; exit $bad; }
fmt() { local d; d=$(git diff --name-only --diff-filter=AM "$base" HEAD -- '*.go' | xargs gofmt -s -d); echo "$d"; [ -z "$d" ]; }
# The linter, in the version the CI uses.
lint() (
  dir=$(mktemp -d)
  version=$(sed -n '/golangci-lint-action/,/args:/s/^ *version: *v//p' .github/workflows/ci.yml)
  name="golangci-lint-$version-linux-amd64"
  cd "$dir" || exit 1
  for a in "$name.tar.gz" "golangci-lint-$version-checksums.txt"; do
    curl -sSfLO "https://github.com/golangci/golangci-lint/releases/download/v$version/$a" || exit 1
  done
  grep " $name.tar.gz\$" "golangci-lint-$version-checksums.txt" | sha256sum -c - && tar xzf "$name.tar.gz" || exit 1
  cd "$OLDPWD" || exit 1
  GOMEMLIMIT=9GiB "$dir/$name/golangci-lint" run --timeout=20m ./internal/graph/... ./internal/indexer/... ./internal/resolver/...
)

if [ "$PART" = 1 ]; then
	step "gofmt" fmt
	step "vet" go vet ./internal/graph ./internal/graph/store_sqlite ./internal/indexer ./internal/resolver
	[ $bad = 0 ] || finish
	tests "the new test, five times" ./internal/graph 10m '^TestMaybeEnsurePlannerStatsFresh' -count=5
	tests "the statistics at a resolve, five times" ./internal/resolver 20m '^TestResolveAll_RefreshesStalePlannerStats' -count=5
	say "with one look only, both have to fail"
	git checkout -q $base -- internal/graph/planner_stats.go
	for p in ./internal/graph ./internal/resolver; do
		if go test -count=1 -timeout 15m -run '^(TestMaybeEnsurePlannerStatsFresh|TestResolveAll_RefreshesStalePlannerStats)' $p > out.txt 2>&1; then echo "FAIL $p passes with one look"; bad=1; else grep -E '^ *--- FAIL|Error:|expected|actual|Messages' out.txt | head -8; grep -q '^ *--- FAIL' out.txt && echo "OK   $p fails with one look" || { tail -5 out.txt; echo "FAIL $p does not run"; bad=1; }; fi
	done
	git checkout -q HEAD -- internal/graph/planner_stats.go
	tests "the statistics in the store" ./internal/graph/store_sqlite 40m 'PlannerStats|PlanLock|Statistics'
	tests "the places that ask, in the indexer" ./internal/indexer 40m 'PlannerStats|StreamingFlush|HeadMove|IndexState'
	tests "the resolver" ./internal/resolver 40m '.'
	tests "the health answer" ./internal/mcp 30m 'PlannerStats|IndexHealth'
else
	step "golangci-lint" lint
fi
[ $bad = 0 ] || finish

cat > "$work/statements.json" <<'JSON'
{
"statements": {
"add_batch_json.go:130": "INSERT OR IGNORE INTO edges (view_gen, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source) SELECT json_extract(row.value, '$[0]'), json_extract(row.value, '$[1]'), json_extract(row.value, '$[2]'), json_extract(row.value, '$[3]'), json_extract(row.value, '$[4]'), json_extract(row.value, '$[5]'), json_extract(row.value, '$[6]'), json_extract(row.value, '$[7]'), json_extract(row.value, '$[8]'), json_extract(row.value, '$[9]'), json_extract(row.value, '$[10]'), CASE WHEN json_type(row.value, '$[11]') = 'null' THEN NULL ELSE substr(?2, json_extract(row.value, '$[11]') + 1, json_extract(row.value, '$[12]')) END, json_extract(row.value, '$[13]'), json_extract(row.value, '$[14]'), json_extract(row.value, '$[15]') FROM jsonb_each(jsonb(?1)) AS row",
"analysis_projection.go:143": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo FROM edges INDEXED BY edges_by_kind_generation WHERE kind IN (?) AND view_gen = ?",
"analysis_projection.go:183": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo FROM edges WHERE kind IN (?) AND view_gen = ?",
"bounded_adjacency.go:130": "SELECT from_id, to_id, kind, file_path, line FROM edges INDEXED BY edges_by_from WHERE from_id = ? AND kind IN (?) AND view_gen = ? LIMIT ?",
"bounded_adjacency.go:137": "SELECT from_id, to_id, kind, file_path, line FROM edges INDEXED BY edges_by_to WHERE to_id = ? AND kind IN (?) AND view_gen = ? LIMIT ?",
"bounded_adjacency.go:144": "SELECT from_id, to_id, kind, file_path, line FROM edges INDEXED BY edges_by_from_line_kind WHERE from_id = ? AND line = ? AND kind IN (?) AND view_gen = ? LIMIT ?",
"bounded_incoming_sources.go:14": "SELECT DISTINCT from_id FROM edges INDEXED BY edges_by_to WHERE to_id = ? AND kind = ? AND from_id <> '' AND view_gen = ? LIMIT ?",
"bulk_load.go:931": "SELECT NOT EXISTS(SELECT 1 FROM nodes WHERE view_gen > 0 AND view_gen = ?) AND NOT EXISTS(SELECT 1 FROM edges WHERE view_gen > 0 AND view_gen = ?)",
"capability_projection.go:20": "SELECT COALESCE(MAX(id), 0) FROM edges INDEXED BY edges_by_generation WHERE view_gen = ?",
"capability_projection.go:22": "SELECT COALESCE(MAX(id), 0) FROM edges WHERE view_gen = ?",
"capability_projection.go:65": "WITH requested_repos(repo_prefix) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.id, n.repo_prefix, e.from_id, e.to_id, e.kind, e.file_path, e.line FROM edges AS e NOT INDEXED JOIN nodes AS n ON n.id = e.from_id AND n.view_gen = e.view_gen JOIN requested_repos AS r ON r.repo_prefix = n.repo_prefix LEFT JOIN nodes AS target ON target.id = e.to_id AND target.view_gen = e.view_gen WHERE e.id > ? AND e.id <= ? AND e.view_gen = ? AND e.kind IN (?, ?, ?, ?) AND (e.kind NOT IN (?, ?) OR target.kind = ?) ORDER BY e.id LIMIT ?",
"capability_projection.go:80": "SELECT e.id, n.repo_prefix, e.from_id, e.to_id, e.kind, e.file_path, e.line FROM edges AS e NOT INDEXED JOIN nodes AS n ON n.id = e.from_id AND n.view_gen = e.view_gen LEFT JOIN nodes AS target ON target.id = e.to_id AND target.view_gen = e.view_gen WHERE e.id > ? AND e.id <= ? AND e.view_gen = ? AND e.kind IN (?, ?, ?, ?) AND (e.kind NOT IN (?, ?) OR target.kind = ?) ORDER BY e.id LIMIT ?",
"catalog_generation_costs.go:343": "SELECT nodes, edges FROM generation_row_counts WHERE view_gen = ?",
"const allQuery": "SELECT e.id, n.repo_prefix, e.from_id, e.to_id, e.kind, e.file_path, e.line FROM edges AS e NOT INDEXED JOIN nodes AS n ON n.id = e.from_id AND n.view_gen = e.view_gen LEFT JOIN nodes AS target ON target.id = e.to_id AND target.view_gen = e.view_gen WHERE e.id > ? AND e.id <= ? AND e.view_gen = ? AND e.kind IN (?, ?, ?, ?) AND (e.kind NOT IN (?, ?) OR target.kind = ?) ORDER BY e.id LIMIT ?",
"const baseAllEdgesSQL": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_generation WHERE view_gen = ? ORDER BY id",
"const baseEdgesByKindSQL": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE kind = ? AND +view_gen = ?",
"const baseRepoStatsEdgesSQL": "SELECT n.repo_prefix, COUNT(*) FROM nodes n INDEXED BY nodes_by_repo_kind CROSS JOIN edges e ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE n.repo_prefix > '' AND n.view_gen = ? GROUP BY n.repo_prefix",
"const contractFileEvictionClosureSQL": "SELECT e.to_id FROM json_each(?) AS doomed CROSS JOIN edges AS e ON e.from_id = CAST(doomed.value AS TEXT) WHERE e.view_gen = ? AND e.kind IN (?, ?, ?)",
"const deleteGenerationEdgesSQL": "DELETE FROM edges WHERE view_gen = ? AND id IN ( SELECT id FROM edges WHERE view_gen > 0 AND view_gen = ? LIMIT ?)",
"const edgeEndpointsFromPrefix": "SELECT from_id, to_id, kind, file_path FROM edges WHERE view_gen = ? AND from_id IN (?)",
"const edgeEndpointsRecordedAtPinnedPrefix": "SELECT from_id, to_id, kind, file_path FROM edges INDEXED BY edges_by_file_generation WHERE file_path IN (?)",
"const edgeEndpointsRecordedAtPrefix": "SELECT from_id, to_id, kind, file_path FROM edges WHERE file_path IN (?)",
"const edgeRowIDGapSQL": "SELECT MIN(id) FROM edges INDEXED BY edges_by_generation WHERE view_gen = ? AND id > ? AND id <= ?",
"const edgeSQL": "SELECT COUNT(*) FROM edges WHERE view_gen = ?",
"const edgesByKindsDeleteQuery": "DELETE FROM edges WHERE kind IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?",
"const edgesBySparseKindsDeleteQuery": "DELETE FROM edges WHERE kind IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND +view_gen = ?",
"const fileEnteringEdgesSQL": "WITH own AS MATERIALIZED ( SELECT from_id, to_id, kind, file_path, line FROM edges INDEXED BY edges_by_to WHERE view_gen = ?2 AND to_id IN (SELECT id FROM nodes WHERE file_path = ?1 AND view_gen = ?2) LIMIT ?3) SELECT count(*) FROM own CROSS JOIN edges AS hit",
"const fileOwnEdgesSQL": "WITH own AS MATERIALIZED ( SELECT id, from_id, to_id, kind, file_path, line FROM edges INDEXED BY edges_by_file WHERE file_path = ?1 AND view_gen = ?2 LIMIT ?3) SELECT count(*) FROM own CROSS JOIN edges AS hit",
"const findIncomingSourcesBoundedSQL": "SELECT DISTINCT from_id FROM edges INDEXED BY edges_by_to WHERE to_id = ? AND kind = ? AND from_id <> '' AND view_gen = ? LIMIT ?",
"const generationAllEdgesSQL": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_generation WHERE view_gen > 0 AND view_gen = ? ORDER BY id",
"const generationEdgeCountSQL": "SELECT COUNT(*) FROM edges INDEXED BY edges_by_generation WHERE view_gen > 0 AND view_gen = ?",
"const generationEdgesByKindSQL": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_generation WHERE view_gen > 0 AND view_gen = ? AND kind = ?",
"const generationMemberMethodsByTypeSQL": "SELECT e.to_id, n.id, n.name, n.file_path, n.start_line, n.repo_prefix FROM edges AS e INDEXED BY edges_by_generation JOIN nodes n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE e.view_gen > 0 AND e.view_gen = ? AND e.kind = ? AND n.kind = ? ORDER BY e.id",
"const generationPayloadPresenceSQL": "SELECT EXISTS(SELECT 1 FROM nodes WHERE view_gen = ?), EXISTS(SELECT 1 FROM edges WHERE view_gen = ?)",
"const generationRepoStatsEdgesSQL": "SELECT n.repo_prefix, COUNT(*) FROM edges e JOIN nodes n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE n.repo_prefix <> '' AND e.view_gen = ? GROUP BY n.repo_prefix",
"const goMethodReceiverBatchConflictDeleteSQL": "DELETE FROM edges WHERE id IN ( SELECT old.id FROM temp.go_receiver_rebind_candidates AS r CROSS JOIN edges AS old ON old.id = r.edge_id WHERE EXISTS ( SELECT 1 FROM edges AS existing WHERE existing.id <> old.id AND existing.from_id = old.from_id AND existing.to_id = r.new_to AND existing.kind = old.kind AND existing.file_path = old.file_path AND existing.line = old.line AND existing.view_gen = old.view_gen ) )",
"const goMethodReceiverBatchDuplicateDeleteSQL": "DELETE FROM edges WHERE id IN ( SELECT edge_id FROM ( SELECT old.id AS edge_id, ROW_NUMBER() OVER ( PARTITION BY old.from_id, r.new_to, old.kind, old.file_path, old.line ORDER BY old.id ) AS duplicate_rank FROM temp.go_receiver_rebind_candidates AS r CROSS JOIN edges AS old ON old.id = r.edge_id ) WHERE duplicate_rank > 1 )",
"const graphExportEdgesSQL": "WITH requested(prefix) AS ( SELECT CAST(value AS TEXT) FROM json_each(?1) ), scoped(id) AS MATERIALIZED ( SELECT n.id FROM requested AS r CROSS JOIN nodes AS n ON n.repo_prefix = r.prefix WHERE n.view_gen = ?2 ) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, (e.cross_repo != 0) FROM scoped AS s CROSS JOIN edges AS e ON e.view_gen = ?2 AND e.from_id = s.id WHERE +e.to_id IN (SELECT id FROM scoped)",
"const importAdjacencyProjectionSQL": "WITH requested(file_path) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.file_path, e.to_id, 0 AS malformed FROM requested AS r CROSS JOIN edges AS e INDEXED BY edges_by_file ON e.file_path = r.file_path AND e.kind = ? AND e.view_gen = ? CROSS JOIN nodes AS source ON source.id = e.from_id AND source.view_gen = e.view_gen AND source.file_path = e.file_path UNION ALL SELECT r.file_path, '', 1 AS malformed FROM requested AS r WHERE EXISTS ( SELECT 1 FROM edges AS e INDEXED BY edges_by_from CROSS JOIN nodes AS source ON source.id = e.from_id AND source.view_gen = e.view_gen AND source.file_path = r.file_path WHERE e.from_id = r.file_path AND e.kind = ? AND e.view_gen = ? AND e.file_path <> r.file_path ) UNION ALL SELECT source.file_path, '', 1 AS malformed FROM edges AS e INDEXED BY edges_by_file CROSS JOIN nodes AS source ON source.id = e.from_id AND source.view_gen = e.view_gen WHERE e.file_path = '' AND e.kind = ? AND e.view_gen = ? AND source.file_path IN (SELECT file_path FROM requested)",
"const jsonbEdgeIngestSQL": "INSERT OR IGNORE INTO edges (view_gen, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source) SELECT json_extract(row.value, '$[0]'), json_extract(row.value, '$[1]'), json_extract(row.value, '$[2]'), json_extract(row.value, '$[3]'), json_extract(row.value, '$[4]'), json_extract(row.value, '$[5]'), json_extract(row.value, '$[6]'), json_extract(row.value, '$[7]'), json_extract(row.value, '$[8]'), json_extract(row.value, '$[9]'), json_extract(row.value, '$[10]'), CASE WHEN json_type(row.value, '$[11]') = 'null' THEN NULL ELSE substr(?2, json_extract(row.value, '$[11]') + 1, json_extract(row.value, '$[12]')) END, json_extract(row.value, '$[13]'), json_extract(row.value, '$[14]'), json_extract(row.value, '$[15]') FROM jsonb_each(jsonb(?1)) AS row",
"const kindGenerationEdgesByKindSQL": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_kind_generation WHERE kind = ? AND view_gen = ?",
"const lspInEdgesByNodeIDsAndKindsSQL": "WITH requested_nodes(id) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), requested_kinds(kind) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM requested_nodes AS r CROSS JOIN requested_kinds AS k CROSS JOIN edges AS e WHERE e.view_gen = ? AND e.to_id = r.id AND e.kind = k.kind ORDER BY e.from_id, e.to_id, e.kind, e.file_path, e.line",
"const memberMethodsByTypeSQL": "SELECT e.to_id, n.id, n.name, n.file_path, n.start_line, n.repo_prefix FROM edges e JOIN nodes n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE e.kind = ? AND n.kind = ? AND e.view_gen = ? ORDER BY e.id",
"const moveEdgeLineSQL": "UPDATE edges SET line = ? WHERE id = ?",
"const mq": "SELECT n.name, n.meta FROM edges e JOIN nodes n ON n.id = e.to_id AND n.view_gen = e.view_gen WHERE e.from_id = ? AND e.kind = ? AND n.kind = ? AND n.meta IS NOT NULL AND e.view_gen = ? ORDER BY e.id",
"const orphanContractIDs": "WITH touched(id) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), orphan(id) AS ( SELECT node.id FROM touched JOIN nodes AS node ON node.id = touched.id AND node.view_gen = ? WHERE node.kind = ? AND NOT EXISTS ( SELECT 1 FROM edges AS owner WHERE owner.to_id = node.id AND owner.kind IN (?, ?, ?) AND owner.view_gen = ? ) ) SELECT id FROM orphan",
"const orphanTopicIDs": "WITH touched(id) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), orphan(id) AS ( SELECT node.id FROM touched JOIN nodes AS node ON node.id = touched.id AND node.view_gen = ? WHERE node.kind = ? AND NOT EXISTS ( SELECT 1 FROM edges AS owner WHERE owner.to_id = node.id AND owner.kind IN (?, ?) AND owner.view_gen = ? ) ) SELECT id FROM orphan",
"const readIncomingSourceCandidatesSQL": "SELECT from_id, file_path FROM edges INDEXED BY edges_by_to WHERE to_id = ? AND kind = ? AND from_id <> '' AND view_gen = ? LIMIT ?",
"const receiverMutationCallRowsSQL": "WITH requested(id) AS ( SELECT CAST(value AS INTEGER) FROM json_each(?) ) SELECT e.id, e.from_id, e.to_id, e.file_path, e.line, target.kind, target.name, target.meta FROM requested AS r CROSS JOIN edges AS e ON e.id = r.id AND e.view_gen = ? LEFT JOIN nodes AS target ON target.id = e.to_id AND target.view_gen = e.view_gen ORDER BY e.id",
"const recordedEdgesAtPinnedPrefix": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_file_generation WHERE file_path IN (?)",
"const recordedEdgesAtPrefix": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE file_path IN (?)",
"const refFactDeleteObsolete": "WITH selected AS ( SELECT n.repo_prefix, e.from_id, e.to_id, e.kind, COALESCE(t.name, '') AS ref_name, e.line, CASE WHEN e.origin <> '' THEN e.origin WHEN COALESCE(e.semantic_source, '') <> '' THEN CASE WHEN e.kind = 'implements' THEN 'lsp_dispatch' ELSE 'lsp_resolved' END WHEN e.kind IN ('implements', 'extends', 'composes') THEN 'ast_resolved' WHEN e.confidence >= 0.9 THEN 'ast_resolved' WHEN e.confidence >= 0.5 THEN 'ast_inferred' ELSE 'text_matched' END AS effective_origin, n.file_path, n.language, e.id AS edge_id FROM json_each(?) AS requested CROSS JOIN nodes AS n ON n.repo_prefix = ? AND n.file_path = CAST(requested.value AS TEXT) CROSS JOIN edges AS e INDEXED BY edges_by_from ON e.from_id = n.id AND e.view_gen = n.view_gen LEFT JOIN nodes AS t ON t.id = e.to_id AND t.view_gen = e.view_gen WHERE e.kind IN ('calls', 'references', 'reads', 'writes', 'typed_as', 'returns', 'instantiates', 'implements', 'extends', 'composes') AND e.to_id <> '' AND substr(e.to_id, 1, 12) <> 'unresolved::' AND instr(e.to_id, '::unresolved::') = 0 AND substr(e.to_id, 1, 8) <> 'stdlib::' AND substr(e.to_id, 1, 15) <> 'external_call::' AND substr(e.to_id, 1, 9) <> 'builtin::' AND substr(e.to_id, 1, 8) <> 'module::' AND NOT ( instr(e.to_id, '::') > 0 AND ( substr(e.to_id, instr(e.to_id, '::') + 2, 8) = 'stdlib::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 15) = 'external_call::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 9) = 'builtin::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 8) = 'module::' ) ) AND n.view_gen = ? ), ranked AS ( SELECT ? AS view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, effective_origin AS origin, CASE effective_origin WHEN 'lsp_resolved' THEN 'lsp' WHEN 'lsp_dispatch' THEN 'lsp' WHEN 'ast_resolved' THEN 'ast' ELSE 'heuristic' END AS tier, '' AS candidates, file_path, language AS lang, ROW_NUMBER() OVER ( PARTITION BY repo_prefix, from_id, to_id, kind, line ORDER BY edge_id DESC ) AS fact_rank FROM selected ), desired AS MATERIALIZED ( SELECT view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, origin, tier, candidates, file_path, lang FROM ranked WHERE fact_rank = 1 ) DELETE FROM ref_facts WHERE view_gen = ? AND repo_prefix = ? AND file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND NOT EXISTS ( SELECT 1 FROM desired AS d WHERE d.view_gen = ref_facts.view_gen AND d.repo_prefix = ref_facts.repo_prefix AND d.from_id = ref_facts.from_id AND d.to_id = ref_facts.to_id AND d.kind = ref_facts.kind AND d.line = ref_facts.line )",
"const refFactFileProjection": "WITH selected AS ( SELECT n.repo_prefix, e.from_id, e.to_id, e.kind, COALESCE(t.name, '') AS ref_name, e.line, CASE WHEN e.origin <> '' THEN e.origin WHEN COALESCE(e.semantic_source, '') <> '' THEN CASE WHEN e.kind = 'implements' THEN 'lsp_dispatch' ELSE 'lsp_resolved' END WHEN e.kind IN ('implements', 'extends', 'composes') THEN 'ast_resolved' WHEN e.confidence >= 0.9 THEN 'ast_resolved' WHEN e.confidence >= 0.5 THEN 'ast_inferred' ELSE 'text_matched' END AS effective_origin, n.file_path, n.language, e.id AS edge_id FROM json_each(?) AS requested CROSS JOIN nodes AS n ON n.repo_prefix = ? AND n.file_path = CAST(requested.value AS TEXT) CROSS JOIN edges AS e INDEXED BY edges_by_from ON e.from_id = n.id AND e.view_gen = n.view_gen LEFT JOIN nodes AS t ON t.id = e.to_id AND t.view_gen = e.view_gen WHERE e.kind IN ('calls', 'references', 'reads', 'writes', 'typed_as', 'returns', 'instantiates', 'implements', 'extends', 'composes') AND e.to_id <> '' AND substr(e.to_id, 1, 12) <> 'unresolved::' AND instr(e.to_id, '::unresolved::') = 0 AND substr(e.to_id, 1, 8) <> 'stdlib::' AND substr(e.to_id, 1, 15) <> 'external_call::' AND substr(e.to_id, 1, 9) <> 'builtin::' AND substr(e.to_id, 1, 8) <> 'module::' AND NOT ( instr(e.to_id, '::') > 0 AND ( substr(e.to_id, instr(e.to_id, '::') + 2, 8) = 'stdlib::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 15) = 'external_call::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 9) = 'builtin::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 8) = 'module::' ) ) AND n.view_gen = ? ), ranked AS ( SELECT ? AS view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, effective_origin AS origin, CASE effective_origin WHEN 'lsp_resolved' THEN 'lsp' WHEN 'lsp_dispatch' THEN 'lsp' WHEN 'ast_resolved' THEN 'ast' ELSE 'heuristic' END AS tier, '' AS candidates, file_path, language AS lang, ROW_NUMBER() OVER ( PARTITION BY repo_prefix, from_id, to_id, kind, line ORDER BY edge_id DESC ) AS fact_rank FROM selected ), desired AS MATERIALIZED ( SELECT view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, origin, tier, candidates, file_path, lang FROM ranked WHERE fact_rank = 1 ) SELECT * FROM selected",
"const refFactUpsertChanged": "WITH selected AS ( SELECT n.repo_prefix, e.from_id, e.to_id, e.kind, COALESCE(t.name, '') AS ref_name, e.line, CASE WHEN e.origin <> '' THEN e.origin WHEN COALESCE(e.semantic_source, '') <> '' THEN CASE WHEN e.kind = 'implements' THEN 'lsp_dispatch' ELSE 'lsp_resolved' END WHEN e.kind IN ('implements', 'extends', 'composes') THEN 'ast_resolved' WHEN e.confidence >= 0.9 THEN 'ast_resolved' WHEN e.confidence >= 0.5 THEN 'ast_inferred' ELSE 'text_matched' END AS effective_origin, n.file_path, n.language, e.id AS edge_id FROM json_each(?) AS requested CROSS JOIN nodes AS n ON n.repo_prefix = ? AND n.file_path = CAST(requested.value AS TEXT) CROSS JOIN edges AS e INDEXED BY edges_by_from ON e.from_id = n.id AND e.view_gen = n.view_gen LEFT JOIN nodes AS t ON t.id = e.to_id AND t.view_gen = e.view_gen WHERE e.kind IN ('calls', 'references', 'reads', 'writes', 'typed_as', 'returns', 'instantiates', 'implements', 'extends', 'composes') AND e.to_id <> '' AND substr(e.to_id, 1, 12) <> 'unresolved::' AND instr(e.to_id, '::unresolved::') = 0 AND substr(e.to_id, 1, 8) <> 'stdlib::' AND substr(e.to_id, 1, 15) <> 'external_call::' AND substr(e.to_id, 1, 9) <> 'builtin::' AND substr(e.to_id, 1, 8) <> 'module::' AND NOT ( instr(e.to_id, '::') > 0 AND ( substr(e.to_id, instr(e.to_id, '::') + 2, 8) = 'stdlib::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 15) = 'external_call::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 9) = 'builtin::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 8) = 'module::' ) ) AND n.view_gen = ? ), ranked AS ( SELECT ? AS view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, effective_origin AS origin, CASE effective_origin WHEN 'lsp_resolved' THEN 'lsp' WHEN 'lsp_dispatch' THEN 'lsp' WHEN 'ast_resolved' THEN 'ast' ELSE 'heuristic' END AS tier, '' AS candidates, file_path, language AS lang, ROW_NUMBER() OVER ( PARTITION BY repo_prefix, from_id, to_id, kind, line ORDER BY edge_id DESC ) AS fact_rank FROM selected ), desired AS MATERIALIZED ( SELECT view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, origin, tier, candidates, file_path, lang FROM ranked WHERE fact_rank = 1 ) INSERT INTO ref_facts (view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, origin, tier, candidates, file_path, lang) SELECT view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, origin, tier, candidates, file_path, lang FROM desired WHERE true ON CONFLICT (view_gen, repo_prefix, from_id, to_id, kind, line) DO UPDATE SET ref_name = excluded.ref_name, origin = excluded.origin, tier = excluded.tier, candidates = excluded.candidates, file_path = excluded.file_path, lang = excluded.lang WHERE ref_facts.ref_name IS NOT excluded.ref_name OR ref_facts.origin IS NOT excluded.origin OR ref_facts.tier IS NOT excluded.tier OR ref_facts.candidates IS NOT excluded.candidates OR ref_facts.file_path IS NOT excluded.file_path OR ref_facts.lang IS NOT excluded.lang",
"const repoCouplingPageEndSQL": "SELECT id FROM edges INDEXED BY edges_by_generation WHERE view_gen = ? AND id > ? ORDER BY id LIMIT 1 OFFSET ?",
"const repoCouplingPairsForFilesSQL": "WITH frontier(id) AS ( SELECT e.id FROM edges e WHERE e.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) UNION SELECT e.id FROM nodes n CROSS JOIN edges e ON e.from_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) UNION SELECT e.id FROM nodes n CROSS JOIN edges e ON e.to_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) ), joined(from_id, to_id, from_repo, to_repo) AS MATERIALIZED ( SELECT e.from_id, e.to_id, nf.repo_prefix, nt.repo_prefix FROM frontier f CROSS JOIN edges e ON e.id = f.id CROSS JOIN nodes nf INDEXED BY sqlite_autoindex_nodes_1 ON nf.id = e.from_id AND nf.view_gen = e.view_gen CROSS JOIN nodes nt INDEXED BY sqlite_autoindex_nodes_1 ON nt.id = e.to_id AND nt.view_gen = e.view_gen WHERE e.view_gen = ? AND NOT (instr(e.from_id, '/') > 1 AND instr(substr(e.from_id, 1, instr(e.from_id, '/')), ':') = 0 AND substr(e.to_id, 1, instr(e.from_id, '/')) = substr(e.from_id, 1, instr(e.from_id, '/')) AND NOT EXISTS (WITH RECURSIVE next_prefix(p) AS ( SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > '' UNION ALL SELECT (SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > next_prefix.p) FROM next_prefix WHERE next_prefix.p IS NOT NULL ) SELECT 1 FROM next_prefix WHERE instr(p, '/') > 0)) AND nf.repo_prefix <> nt.repo_prefix ) SELECT from_repo, to_repo FROM joined j WHERE j.to_repo <> '' OR EXISTS (SELECT 1 FROM edges o WHERE o.view_gen = ? AND o.from_id = j.to_id) UNION SELECT ni.repo_prefix, '' FROM joined j CROSS JOIN edges i ON i.to_id = j.from_id AND i.view_gen = ? CROSS JOIN nodes ni INDEXED BY sqlite_autoindex_nodes_1 ON ni.id = i.from_id AND ni.view_gen = i.view_gen WHERE j.from_repo = '' AND ni.repo_prefix <> ''",
"const repoCouplingPairsSQL": "SELECT DISTINCT nf.repo_prefix, nt.repo_prefix FROM edges e INDEXED BY edges_by_generation CROSS JOIN nodes nf INDEXED BY sqlite_autoindex_nodes_1 ON nf.id = e.from_id AND nf.view_gen = e.view_gen CROSS JOIN nodes nt INDEXED BY sqlite_autoindex_nodes_1 ON nt.id = e.to_id AND nt.view_gen = e.view_gen WHERE e.view_gen = ? AND e.id > ? AND e.id <= ? AND NOT (instr(e.from_id, '/') > 1 AND instr(substr(e.from_id, 1, instr(e.from_id, '/')), ':') = 0 AND substr(e.to_id, 1, instr(e.from_id, '/')) = substr(e.from_id, 1, instr(e.from_id, '/')) AND NOT EXISTS (WITH RECURSIVE next_prefix(p) AS ( SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > '' UNION ALL SELECT (SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > next_prefix.p) FROM next_prefix WHERE next_prefix.p IS NOT NULL ) SELECT 1 FROM next_prefix WHERE instr(p, '/') > 0)) AND nf.repo_prefix <> nt.repo_prefix AND (nt.repo_prefix <> '' OR EXISTS ( SELECT 1 FROM edges o WHERE o.view_gen = e.view_gen AND o.from_id = e.to_id))",
"const scopedEdgeGenerationStepSQL": "SELECT id FROM edges INDEXED BY edges_by_generation WHERE view_gen = ? AND id > ? AND id <= ? ORDER BY id LIMIT 1 OFFSET ?",
"const scopedEdgeKindStepSQL": "SELECT id FROM edges INDEXED BY edges_by_kind WHERE kind = ? AND id > ? AND id <= ? ORDER BY id LIMIT 1 OFFSET ?",
"const scopedEdgeNextGenerationSQL": "SELECT view_gen, id FROM edges INDEXED BY edges_by_generation WHERE view_gen > ? ORDER BY view_gen, id LIMIT 1",
"const scopedIncomingSourceGroupedPageSQL": "SELECT MAX(id), from_id, file_path, COUNT(*) FROM ( SELECT id, from_id, file_path FROM edges INDEXED BY edges_by_to WHERE to_id = ? AND kind = ? AND id > ? AND from_id <> '' AND view_gen = ? ORDER BY id LIMIT ? ) AS selected_page GROUP BY from_id, file_path ORDER BY MIN(id)",
"const scopedIncomingSourcePageSQL": "SELECT id, from_id, file_path FROM edges INDEXED BY edges_by_to WHERE to_id = ? AND kind = ? AND id > ? AND from_id <> '' AND view_gen = ? ORDER BY id LIMIT ?",
"const scopedQuery": "WITH requested_repos(repo_prefix) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.id, n.repo_prefix, e.from_id, e.to_id, e.kind, e.file_path, e.line FROM edges AS e NOT INDEXED JOIN nodes AS n ON n.id = e.from_id AND n.view_gen = e.view_gen JOIN requested_repos AS r ON r.repo_prefix = n.repo_prefix LEFT JOIN nodes AS target ON target.id = e.to_id AND target.view_gen = e.view_gen WHERE e.id > ? AND e.id <= ? AND e.view_gen = ? AND e.kind IN (?, ?, ?, ?) AND (e.kind NOT IN (?, ?) OR target.kind = ?) ORDER BY e.id LIMIT ?",
"const testCallProjectionSQL": "WITH requested(from_id) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.from_id, e.to_id, e.file_path, e.line FROM requested AS r CROSS JOIN edges AS e INDEXED BY edges_by_from WHERE e.from_id = r.from_id AND e.kind = ? AND e.view_gen = ? AND e.id <= ? ORDER BY e.from_id, e.id",
"const tq": "SELECT from_id, to_id, file_path, line FROM edges WHERE kind = ? AND view_gen = ?",
"contract_file_projection.go:113": "SELECT COALESCE(n.repo_prefix,''), ? FROM edges AS e INDEXED BY edges_by_to LEFT JOIN nodes AS n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE e.to_id IN (?) AND e.view_gen = ? AND e.kind IN ('provides','consumes','handles_route') LIMIT ?",
"contract_file_projection.go:120": "SELECT COALESCE(n.repo_prefix,''), ? FROM edges AS e INDEXED BY edges_by_from LEFT JOIN nodes AS n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE e.from_id IN (?) AND e.view_gen = ? AND e.kind IN ('provides','consumes','handles_route') LIMIT ?",
"contract_file_projection.go:87": "SELECT COALESCE(n.repo_prefix,''), ? FROM edges AS e INDEXED BY edges_by_file LEFT JOIN nodes AS n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE e.file_path IN (?) AND e.view_gen = ? AND e.kind IN ('provides','consumes','handles_route') LIMIT ?",
"contract_owner_replace.go:108": "WITH touched(id) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), orphan(id) AS ( SELECT node.id FROM touched JOIN nodes AS node ON node.id = touched.id AND node.view_gen = ? WHERE node.kind = ? AND NOT EXISTS ( SELECT 1 FROM edges AS owner WHERE owner.to_id = node.id AND owner.kind IN (?, ?, ?) AND owner.view_gen = ? ) ) SELECT id FROM orphan",
"contract_owner_replace.go:60": "WITH owner_files(file_path) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) DELETE FROM edges WHERE kind IN (?, ?, ?) AND file_path IN (SELECT file_path FROM owner_files) AND view_gen = ? AND EXISTS ( SELECT 1 FROM nodes AS source WHERE source.id = edges.from_id AND source.repo_prefix = ? AND source.view_gen = ? ) AND EXISTS ( SELECT 1 FROM nodes AS target WHERE target.id = edges.to_id AND target.kind = ? AND target.view_gen = ? )",
"contract_repo_projection.go:101": "SELECT COALESCE(n.repo_prefix,''), ? FROM edges AS e INDEXED BY edges_contract_owner_generation LEFT JOIN nodes AS n ON n.id=e.from_id AND n.view_gen=e.view_gen WHERE e.kind IN ('provides','consumes','handles_route') AND e.view_gen=? AND (n.repo_prefix=? OR n.id IS NULL) LIMIT ?",
"coverage_spelling_purge.go:151": "DELETE FROM edges WHERE kind IN ('annotated','licensed_as','owns','generated_by','depends_on_module') AND (?)",
"coverage_spelling_purge.go:175": "INSERT INTO covdom_doomed_nodes(id) SELECT t.id FROM covdom_shared_targets t WHERE EXISTS (SELECT 1 FROM nodes n WHERE n.id = t.id) AND t.id NOT IN (SELECT id FROM covdom_doomed_nodes) AND NOT EXISTS (SELECT 1 FROM edges e WHERE e.from_id = t.id) AND NOT EXISTS (SELECT 1 FROM edges e WHERE e.to_id = t.id)",
"dataflow_batch.go:119": "SELECT COALESCE(MAX(id), 0) FROM edges WHERE kind IN (?) AND view_gen = ?",
"dataflow_batch.go:148": "SELECT id, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges NOT INDEXED WHERE id > ? AND id <= ? AND kind IN (?) AND view_gen = ? ORDER BY id LIMIT ?",
"dataflow_batch.go:82": "SELECT MIN(id) FROM edges INDEXED BY edges_by_generation WHERE view_gen = ? AND id > ? AND id <= ?",
"derivation_stamps.go:501": "DELETE FROM edges WHERE view_gen = ? AND from_id IN (?) AND kind IN (?, ?)",
"derivation_stamps.go:618": "SELECT quote(from_id)||','||quote(to_id)||','||quote(kind)||','||quote(file_path)||','||quote(line)||','|| quote(confidence)||','||quote(confidence_label)||','||quote(origin)||','||quote(tier)||','||quote(cross_repo)||','||quote(meta)||','|| quote(resolve_terminal)||','||quote(resolve_terminal_reason)||','||quote(semantic_source) FROM edges WHERE view_gen = ? AND from_id IN (?) AND kind IN (?, ?)",
"derived_contract_replace.go:113": "WITH touched(id) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), orphan(id) AS ( SELECT node.id FROM touched JOIN nodes AS node ON node.id = touched.id AND node.view_gen = ? WHERE node.kind = ? AND NOT EXISTS ( SELECT 1 FROM edges AS owner WHERE owner.to_id = node.id AND owner.kind IN (?, ?) AND owner.view_gen = ? ) ) SELECT id FROM orphan",
"edge_endpoint_projection.go:25": "SELECT from_id, to_id, kind, file_path FROM edges WHERE file_path IN (?)",
"edge_endpoint_projection.go:33": "SELECT from_id, to_id, kind, file_path FROM edges INDEXED BY edges_by_file_generation WHERE file_path IN (?)",
"edge_endpoint_projection.go:58": "SELECT from_id, to_id, kind, file_path FROM edges WHERE view_gen = ? AND from_id IN (?)",
"edge_identity_lookup.go:165": "WITH wanted(from_id, to_id, kind, file_path, line) AS (VALUES (?, ?, ?, ?, ?), (?, ?, ?, ?, ?)) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM edges AS e WHERE e.id IN ( SELECT matched.id FROM wanted AS w CROSS JOIN edges AS matched ON matched.from_id = w.from_id AND matched.to_id = w.to_id AND matched.kind = w.kind AND matched.file_path = w.file_path AND matched.line = w.line AND matched.view_gen = ? ) ORDER BY e.id",
"edge_kind_evict.go:10": "DELETE FROM edges WHERE kind IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND +view_gen = ?",
"edge_kind_evict.go:6": "DELETE FROM edges WHERE kind IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?",
"edge_provenance_set.go:82": "WITH wanted(from_id,to_id,kind,file_path,line) AS (VALUES (?, ?, ?, ?, ?), (?, ?, ?, ?, ?)) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.origin FROM wanted AS w CROSS JOIN edges AS e INDEXED BY sqlite_autoindex_edges_1 ON e.from_id = w.from_id AND e.to_id = w.to_id AND e.kind = w.kind AND e.file_path = w.file_path AND e.line = w.line AND e.view_gen = ?",
"edge_remove_batch.go:21": "WITH wanted(from_id, to_id, kind, file_path, line) AS (VALUES (?, ?, ?, ?, ?), (?, ?, ?, ?, ?)) DELETE FROM edges WHERE id IN ( SELECT e.id FROM wanted AS w CROSS JOIN edges AS e ON e.from_id = w.from_id AND e.to_id = w.to_id AND e.kind = w.kind AND e.file_path = w.file_path AND e.line = w.line AND e.view_gen = ? )",
"file_batch_evict.go:395": "DELETE FROM edges WHERE to_key IN ()",
"file_batch_evict.go:555": "SELECT id FROM nodes WHERE view_gen = ? UNION ALL SELECT to_id FROM edges WHERE from_id IN (SELECT id FROM nodes WHERE view_gen = ?) AND view_gen = ? AND kind IN (?, ?, ?)",
"file_batch_evict.go:570": "SELECT e.to_id FROM json_each(?) AS doomed CROSS JOIN edges AS e ON e.from_id = CAST(doomed.value AS TEXT) WHERE e.view_gen = ? AND e.kind IN (?, ?, ?)",
"file_batch_evict.go:676": "SELECT owner.to_id, owner.from_id, source.repo_prefix, owner.meta FROM edges AS owner JOIN nodes AS source ON source.id = owner.from_id AND source.view_gen = ? WHERE owner.to_id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND owner.view_gen = ? AND owner.kind IN (?, ?, ?) AND source.file_path NOT IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND owner.file_path NOT IN (SELECT CAST(value AS TEXT) FROM json_each(?))",
"file_batch_evict.go:839": "DELETE FROM edges WHERE to_id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ? AND kind IN (?, ?, ?)",
"file_input_pages.go:10": "WITH own AS MATERIALIZED ( SELECT from_id, to_id, kind, file_path, line FROM edges INDEXED BY edges_by_to WHERE view_gen = ?2 AND to_id IN (SELECT id FROM nodes WHERE file_path = ?1 AND view_gen = ?2) LIMIT ?3) SELECT count(*) FROM own CROSS JOIN edges AS hit",
"file_input_pages.go:6": "WITH own AS MATERIALIZED ( SELECT id, from_id, to_id, kind, file_path, line FROM edges INDEXED BY edges_by_file WHERE file_path = ?1 AND view_gen = ?2 LIMIT ?3) SELECT count(*) FROM own CROSS JOIN edges AS hit",
"file_replace_evict.go:428": "UPDATE edges SET line = ? WHERE id = ?",
"file_replace_evict.go:433": "DELETE FROM edges WHERE id IN (SELECT value FROM json_each(?))",
"generation_write_counters.go:249": "SELECT COUNT(DISTINCT file_path) FROM edges WHERE view_gen = ?",
"graph_export.go:28": "WITH requested(prefix) AS ( SELECT CAST(value AS TEXT) FROM json_each(?1) ), scoped(id) AS MATERIALIZED ( SELECT n.id FROM requested AS r CROSS JOIN nodes AS n ON n.repo_prefix = r.prefix WHERE n.view_gen = ?2 ) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, (e.cross_repo != 0) FROM scoped AS s CROSS JOIN edges AS e ON e.view_gen = ?2 AND e.from_id = s.id WHERE +e.to_id IN (SELECT id FROM scoped)",
"graph_preview.go:114": "SELECT nodes, edges FROM generation_row_counts WHERE view_gen = ?",
"graph_preview.go:130": "SELECT COUNT(*) FROM edges WHERE view_gen = ?",
"import_adjacency_projection.go:39": "WITH requested(file_path) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.file_path, e.to_id, 0 AS malformed FROM requested AS r CROSS JOIN edges AS e INDEXED BY edges_by_file ON e.file_path = r.file_path AND e.kind = ? AND e.view_gen = ? CROSS JOIN nodes AS source ON source.id = e.from_id AND source.view_gen = e.view_gen AND source.file_path = e.file_path UNION ALL SELECT r.file_path, '', 1 AS malformed FROM requested AS r WHERE EXISTS ( SELECT 1 FROM edges AS e INDEXED BY edges_by_from CROSS JOIN nodes AS source ON source.id = e.from_id AND source.view_gen = e.view_gen AND source.file_path = r.file_path WHERE e.from_id = r.file_path AND e.kind = ? AND e.view_gen = ? AND e.file_path <> r.file_path ) UNION ALL SELECT source.file_path, '', 1 AS malformed FROM edges AS e INDEXED BY edges_by_file CROSS JOIN nodes AS source ON source.id = e.from_id AND source.view_gen = e.view_gen WHERE e.file_path = '' AND e.kind = ? AND e.view_gen = ? AND source.file_path IN (SELECT file_path FROM requested)",
"incoming_source_candidates.go:16": "SELECT from_id, file_path FROM edges INDEXED BY edges_by_to WHERE to_id = ? AND kind = ? AND from_id <> '' AND view_gen = ? LIMIT ?",
"incoming_sources_grouped_page.go:14": "SELECT MAX(id), from_id, file_path, COUNT(*) FROM ( SELECT id, from_id, file_path FROM edges INDEXED BY edges_by_to WHERE to_id = ? AND kind = ? AND id > ? AND from_id <> '' AND view_gen = ? ORDER BY id LIMIT ? ) AS selected_page GROUP BY from_id, file_path ORDER BY MIN(id)",
"incoming_sources_scoped.go:15": "SELECT id, from_id, file_path FROM edges INDEXED BY edges_by_to WHERE to_id = ? AND kind = ? AND id > ? AND from_id <> '' AND view_gen = ? ORDER BY id LIMIT ?",
"lsp_projection.go:126": "WITH requested_languages(language) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), requested_files(file_path) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM requested_files AS f CROSS JOIN nodes AS n JOIN requested_languages AS l ON l.language = n.language CROSS JOIN edges AS e WHERE n.file_path = f.file_path AND e.from_id = n.id AND +n.repo_prefix = ? AND e.kind NOT IN (?, ?, ?, ?, ?, ?) AND n.view_gen = ? AND e.view_gen = n.view_gen ORDER BY e.from_id, e.to_id, e.kind, e.file_path, e.line",
"lsp_projection.go:188": "WITH requested_languages(language) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), requested_files(file_path) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), requested_kinds(kind) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM requested_files AS f CROSS JOIN nodes AS n JOIN requested_languages AS l ON l.language = n.language CROSS JOIN edges AS e JOIN requested_kinds AS k ON k.kind = e.kind WHERE n.file_path = f.file_path AND e.from_id = n.id AND +n.repo_prefix = ? AND n.view_gen = ? AND e.view_gen = n.view_gen ORDER BY e.from_id, e.to_id, e.kind, e.file_path, e.line",
"lsp_projection.go:239": "WITH requested_nodes(id) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT r.id, COUNT(e.to_id) FROM requested_nodes AS r LEFT JOIN edges AS e ON e.to_id = r.id AND e.view_gen = ? GROUP BY r.id ORDER BY r.id",
"lsp_projection.go:277": "WITH requested_nodes(id) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), requested_kinds(kind) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM requested_nodes AS r CROSS JOIN requested_kinds AS k CROSS JOIN edges AS e WHERE e.view_gen = ? AND e.to_id = r.id AND e.kind = k.kind ORDER BY e.from_id, e.to_id, e.kind, e.file_path, e.line",
"method_receiver_rebind.go:191": "DELETE FROM edges WHERE id IN ( SELECT old.id FROM edges AS old JOIN temp.go_receiver_rebind_candidates AS r ON r.edge_id = old.id WHERE EXISTS ( SELECT 1 FROM edges AS existing WHERE existing.id <> old.id AND existing.from_id = old.from_id AND existing.to_id = r.new_to AND existing.kind = old.kind AND existing.file_path = old.file_path AND existing.line = old.line AND existing.view_gen = old.view_gen ) )",
"method_receiver_rebind.go:215": "DELETE FROM edges WHERE id IN ( SELECT edge_id FROM ( SELECT old.id AS edge_id, ROW_NUMBER() OVER ( PARTITION BY old.from_id, r.new_to, old.kind, old.file_path, old.line ORDER BY old.id ) AS duplicate_rank FROM edges AS old JOIN temp.go_receiver_rebind_candidates AS r ON r.edge_id = old.id ) WHERE duplicate_rank > 1 )",
"method_receiver_rebind.go:233": "UPDATE edges SET to_id = ( SELECT r.new_to FROM temp.go_receiver_rebind_candidates AS r WHERE r.edge_id = edges.id ) WHERE id IN (SELECT edge_id FROM temp.go_receiver_rebind_candidates)",
"method_receiver_rebind_batch.go:152": "UPDATE edges SET to_id = ( SELECT r.new_to FROM temp.go_receiver_rebind_candidates AS r WHERE r.edge_id = edges.id ) WHERE id IN (SELECT edge_id FROM temp.go_receiver_rebind_candidates)",
"method_receiver_rebind_batch.go:182": "DELETE FROM edges WHERE id IN ( SELECT old.id FROM temp.go_receiver_rebind_candidates AS r CROSS JOIN edges AS old ON old.id = r.edge_id WHERE EXISTS ( SELECT 1 FROM edges AS existing WHERE existing.id <> old.id AND existing.from_id = old.from_id AND existing.to_id = r.new_to AND existing.kind = old.kind AND existing.file_path = old.file_path AND existing.line = old.line AND existing.view_gen = old.view_gen ) )",
"method_receiver_rebind_batch.go:202": "DELETE FROM edges WHERE id IN ( SELECT edge_id FROM ( SELECT old.id AS edge_id, ROW_NUMBER() OVER ( PARTITION BY old.from_id, r.new_to, old.kind, old.file_path, old.line ORDER BY old.id ) AS duplicate_rank FROM temp.go_receiver_rebind_candidates AS r CROSS JOIN edges AS old ON old.id = r.edge_id ) WHERE duplicate_rank > 1 )",
"migration_unprefixed_purge.go:44": "DELETE FROM edges WHERE from_id IN (SELECT id FROM nodes WHERE repo_prefix = '' AND file_path <> '') OR to_id IN (SELECT id FROM nodes WHERE repo_prefix = '' AND file_path <> '')",
"mutation_preflight.go:100": "WITH wanted(from_id, to_id, kind, file_path, line) AS (VALUES (?, ?, ?, ?, ?), (?, ?, ?, ?, ?)) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line FROM wanted AS w CROSS JOIN edges AS e ON e.from_id = w.from_id AND e.to_id = w.to_id AND e.kind = w.kind AND e.file_path = w.file_path AND e.line = w.line AND e.view_gen = ?",
"override_dispatch_projection.go:64": "SELECT e.id, e.from_id, e.to_id, e.file_path, e.line, e.meta, caller.language FROM edges AS e INDEXED BY edges_by_to JOIN nodes AS caller ON caller.id = e.from_id AND caller.view_gen = e.view_gen WHERE e.kind = ? AND e.id > ? AND e.id <= ? AND e.view_gen = ? AND (substr(e.to_id, 1, 12) = 'unresolved::' OR instr(e.to_id, '::unresolved::') > 0) AND caller.language IN ('java', 'php')",
"payload_generation.go:927": "DELETE FROM edges WHERE view_gen = ? AND id IN ( SELECT id FROM edges WHERE view_gen > 0 AND view_gen = ? LIMIT ?)",
"payload_generation_copy.go:660": "SELECT NOT EXISTS(SELECT 1 FROM nodes WHERE view_gen > 0 AND view_gen = ?) AND NOT EXISTS(SELECT 1 FROM edges WHERE view_gen > 0 AND view_gen = ?)",
"payload_generation_flatten.go:405": "SELECT from_id FROM edges WHERE view_gen = ?1 UNION SELECT to_id FROM edges WHERE view_gen = ?1",
"reach_coupling.go:18": "SELECT id FROM edges INDEXED BY edges_by_generation WHERE view_gen = ? AND id > ? ORDER BY id LIMIT 1 OFFSET ?",
"reach_coupling.go:29": "SELECT DISTINCT nf.repo_prefix, nt.repo_prefix FROM edges e INDEXED BY edges_by_generation CROSS JOIN nodes nf INDEXED BY sqlite_autoindex_nodes_1 ON nf.id = e.from_id AND nf.view_gen = e.view_gen CROSS JOIN nodes nt INDEXED BY sqlite_autoindex_nodes_1 ON nt.id = e.to_id AND nt.view_gen = e.view_gen WHERE e.view_gen = ? AND e.id > ? AND e.id <= ? AND NOT (instr(e.from_id, '/') > 1 AND instr(substr(e.from_id, 1, instr(e.from_id, '/')), ':') = 0 AND substr(e.to_id, 1, instr(e.from_id, '/')) = substr(e.from_id, 1, instr(e.from_id, '/')) AND NOT EXISTS (WITH RECURSIVE next_prefix(p) AS ( SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > '' UNION ALL SELECT (SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > next_prefix.p) FROM next_prefix WHERE next_prefix.p IS NOT NULL ) SELECT 1 FROM next_prefix WHERE instr(p, '/') > 0)) AND nf.repo_prefix <> nt.repo_prefix AND (nt.repo_prefix <> '' OR EXISTS ( SELECT 1 FROM edges o WHERE o.view_gen = e.view_gen AND o.from_id = e.to_id))",
"reach_coupling.go:68": "WITH frontier(id) AS ( SELECT e.id FROM edges e WHERE e.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) UNION SELECT e.id FROM nodes n CROSS JOIN edges e ON e.from_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) UNION SELECT e.id FROM nodes n CROSS JOIN edges e ON e.to_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) ), joined(from_id, to_id, from_repo, to_repo) AS MATERIALIZED ( SELECT e.from_id, e.to_id, nf.repo_prefix, nt.repo_prefix FROM frontier f CROSS JOIN edges e ON e.id = f.id CROSS JOIN nodes nf INDEXED BY sqlite_autoindex_nodes_1 ON nf.id = e.from_id AND nf.view_gen = e.view_gen CROSS JOIN nodes nt INDEXED BY sqlite_autoindex_nodes_1 ON nt.id = e.to_id AND nt.view_gen = e.view_gen WHERE e.view_gen = ? AND NOT (instr(e.from_id, '/') > 1 AND instr(substr(e.from_id, 1, instr(e.from_id, '/')), ':') = 0 AND substr(e.to_id, 1, instr(e.from_id, '/')) = substr(e.from_id, 1, instr(e.from_id, '/')) AND NOT EXISTS (WITH RECURSIVE next_prefix(p) AS ( SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > '' UNION ALL SELECT (SELECT MIN(repo_prefix) FROM nodes INDEXED BY nodes_by_repo_kind WHERE repo_prefix > next_prefix.p) FROM next_prefix WHERE next_prefix.p IS NOT NULL ) SELECT 1 FROM next_prefix WHERE instr(p, '/') > 0)) AND nf.repo_prefix <> nt.repo_prefix ) SELECT from_repo, to_repo FROM joined j WHERE j.to_repo <> '' OR EXISTS (SELECT 1 FROM edges o WHERE o.view_gen = ? AND o.from_id = j.to_id) UNION SELECT ni.repo_prefix, '' FROM joined j CROSS JOIN edges i ON i.to_id = j.from_id AND i.view_gen = ? CROSS JOIN nodes ni INDEXED BY sqlite_autoindex_nodes_1 ON ni.id = i.from_id AND ni.view_gen = i.view_gen WHERE j.from_repo = '' AND ni.repo_prefix <> ''",
"receiver_mutation_projection.go:182": "SELECT id, from_id, to_id, meta FROM edges WHERE kind = ? AND id > ? AND id <= ? AND view_gen = ? ORDER BY id LIMIT ?",
"receiver_mutation_projection.go:239": "WITH requested(id) AS ( SELECT CAST(value AS INTEGER) FROM json_each(?) ) SELECT e.id, e.from_id, e.to_id, e.file_path, e.line, target.kind, target.name, target.meta FROM requested AS r CROSS JOIN edges AS e ON e.id = r.id AND e.view_gen = ? LEFT JOIN nodes AS target ON target.id = e.to_id AND target.view_gen = e.view_gen ORDER BY e.id",
"receiver_mutation_projection.go:266": "SELECT id, meta FROM edges WHERE kind = ? AND id > ? AND id <= ? AND view_gen = ? ORDER BY id LIMIT ?",
"receiver_mutation_projection.go:33": "SELECT COALESCE(MAX(id), 0) FROM edges WHERE kind = ? AND view_gen = ?",
"recorded_edges.go:14": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE file_path IN (?)",
"recorded_edges.go:20": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_file_generation WHERE file_path IN (?)",
"ref_facts_rebuild.go:146": "WITH selected AS ( SELECT n.repo_prefix, e.from_id, e.to_id, e.kind, COALESCE(t.name, '') AS ref_name, e.line, CASE WHEN e.origin <> '' THEN e.origin WHEN COALESCE(e.semantic_source, '') <> '' THEN CASE WHEN e.kind = 'implements' THEN 'lsp_dispatch' ELSE 'lsp_resolved' END WHEN e.kind IN ('implements', 'extends', 'composes') THEN 'ast_resolved' WHEN e.confidence >= 0.9 THEN 'ast_resolved' WHEN e.confidence >= 0.5 THEN 'ast_inferred' ELSE 'text_matched' END AS effective_origin, n.file_path, n.language, e.id AS edge_id FROM json_each(?) AS requested CROSS JOIN nodes AS n ON n.repo_prefix = ? AND n.file_path = CAST(requested.value AS TEXT) CROSS JOIN edges AS e INDEXED BY edges_by_from ON e.from_id = n.id AND e.view_gen = n.view_gen LEFT JOIN nodes AS t ON t.id = e.to_id AND t.view_gen = e.view_gen WHERE e.kind IN ('calls', 'references', 'reads', 'writes', 'typed_as', 'returns', 'instantiates', 'implements', 'extends', 'composes') AND e.to_id <> '' AND substr(e.to_id, 1, 12) <> 'unresolved::' AND instr(e.to_id, '::unresolved::') = 0 AND substr(e.to_id, 1, 8) <> 'stdlib::' AND substr(e.to_id, 1, 15) <> 'external_call::' AND substr(e.to_id, 1, 9) <> 'builtin::' AND substr(e.to_id, 1, 8) <> 'module::' AND NOT ( instr(e.to_id, '::') > 0 AND ( substr(e.to_id, instr(e.to_id, '::') + 2, 8) = 'stdlib::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 15) = 'external_call::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 9) = 'builtin::' OR substr(e.to_id, instr(e.to_id, '::') + 2, 8) = 'module::' ) ) AND n.view_gen = ? ), ranked AS ( SELECT ? AS view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, effective_origin AS origin, CASE effective_origin WHEN 'lsp_resolved' THEN 'lsp' WHEN 'lsp_dispatch' THEN 'lsp' WHEN 'ast_resolved' THEN 'ast' ELSE 'heuristic' END AS tier, '' AS candidates, file_path, language AS lang, ROW_NUMBER() OVER ( PARTITION BY repo_prefix, from_id, to_id, kind, line ORDER BY edge_id DESC ) AS fact_rank FROM selected ), desired AS MATERIALIZED ( SELECT view_gen, repo_prefix, from_id, to_id, kind, ref_name, line, origin, tier, candidates, file_path, lang FROM ranked WHERE fact_rank = 1 ) SELECT * FROM selected",
"reindex_set.go:1056": "WITH wanted(from_id, to_id, kind, file_path, line) AS (VALUES (?, ?, ?, ?, ?), (?, ?, ?, ?, ?)) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM wanted AS w CROSS JOIN edges AS e ON e.from_id = w.from_id AND e.to_id = w.to_id AND e.kind = w.kind AND e.file_path = w.file_path AND e.line = w.line AND e.view_gen = ?",
"repo_projections.go:462": "WITH requested_repos(repo_prefix) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), requested_kinds(kind) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT n.repo_prefix, e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM requested_kinds AS k CROSS JOIN edges AS e ON e.kind = k.kind AND +e.view_gen = ? CROSS JOIN nodes AS n ON n.id = e.from_id AND n.view_gen = e.view_gen CROSS JOIN requested_repos AS r ON r.repo_prefix = n.repo_prefix",
"repo_projections.go:483": "WITH requested_repos(repo_prefix) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ), requested_kinds(kind) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT n.repo_prefix, e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM requested_repos AS r CROSS JOIN nodes AS n ON n.repo_prefix = r.repo_prefix AND n.view_gen = ? CROSS JOIN requested_kinds AS k CROSS JOIN edges AS e ON e.from_id = n.id AND e.kind = k.kind AND e.view_gen = n.view_gen",
"repo_projections.go:572": "SELECT EXISTS(SELECT 1 FROM nodes WHERE view_gen = ?), EXISTS(SELECT 1 FROM edges WHERE view_gen = ?)",
"repo_scoped_in_edges.go:75": "SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM edges e INDEXED BY edges_by_to WHERE e.to_id IN (?) AND e.view_gen = ? AND (EXISTS (SELECT 1 FROM nodes n INDEXED BY nodes_by_repo WHERE n.repo_prefix IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND n.view_gen = e.view_gen AND n.id = e.from_id))",
"repository_base_drain.go:211": "DELETE FROM edges WHERE view_gen = 0 AND from_id IN ()",
"repository_base_drain.go:386": "WITH RECURSIVE gens(g) AS ( SELECT MIN(view_gen) FROM edges UNION ALL SELECT (SELECT MIN(view_gen) FROM edges WHERE view_gen > g) FROM gens WHERE g IS NOT NULL ) SELECT g FROM gens WHERE g IS NOT NULL",
"repository_base_drain.go:434": "SELECT DISTINCT to_id FROM edges WHERE view_gen = ? AND to_id IN ()",
"repository_base_drain.go:466": "SELECT DISTINCT from_id FROM edges WHERE view_gen != 0 AND from_id IN ()",
"resolver_projection.go:481": "SELECT from_id, to_id, kind, file_path, line FROM edges WHERE to_id IN (?) AND view_gen = ?",
"row_counters.go:392": "SELECT view_gen, count(*) FROM edges INDEXED BY edges_by_generation GROUP BY view_gen",
"row_counters.go:434": "INSERT INTO generation_row_counts(view_gen, nodes, edges) VALUES (?, ?, ?) ON CONFLICT(view_gen) DO UPDATE SET nodes = nodes + excluded.nodes, edges = edges + excluded.edges",
"row_counters.go:520": "SELECT view_gen, nodes, edges FROM generation_row_counts",
"schema_version.go:1166": "SELECT id, meta FROM edges WHERE id > ? AND semantic_source IS NULL AND meta IS NOT NULL AND instr(CAST(meta AS BLOB), ?) > 0 ORDER BY id LIMIT ?",
"schema_version.go:1270": "WITH updates(id, semantic_source, meta) AS (VALUES (?, ?, ?), (?, ?, ?)) UPDATE edges AS e SET semantic_source = u.semantic_source, meta = u.meta FROM updates AS u WHERE e.id = u.id AND e.semantic_source IS NULL",
"schema_version.go:1309": "WITH ph AS ( SELECT id, from_id, to_id FROM edges WHERE (to_id >= 'unresolved::fnvalue::' AND to_id < 'unresolved::fnvalue:;') OR (is_unresolved = 1 AND to_id LIKE '%::unresolved::fnvalue::%') ), keep AS ( SELECT MIN(id) AS id FROM ph GROUP BY from_id, to_id ) DELETE FROM edges WHERE id IN (SELECT id FROM ph) AND id NOT IN (SELECT id FROM keep)",
"schema_version.go:737": "SELECT COUNT(*) FROM pragma_index_list('edges') AS il JOIN pragma_index_info(il.name) AS ii WHERE il.origin = 'u' AND ii.name = ?",
"schema_version.go:748": "SELECT seq FROM sqlite_sequence WHERE name = 'edges'",
"schema_version.go:785": "UPDATE sqlite_sequence SET seq = ? WHERE name = 'edges' AND seq < ?",
"schema_version.go:801": "SELECT COUNT(*) FROM sqlite_sequence WHERE name = 'edges'",
"schema_version.go:807": "INSERT INTO sqlite_sequence(name, seq) VALUES ('edges', ?)",
"schema_version.go:922": "SELECT COUNT(*) FROM pragma_table_xinfo('edges') WHERE name = ?",
"schema_version.go:956": "DELETE FROM edges WHERE kind = 'tests' AND (to_id LIKE 'unresolved::%' OR to_id LIKE '%::unresolved::%')",
"scoped_dead_code.go:243": "SELECT e.from_id, n.id, n.meta FROM edges e LEFT JOIN nodes implementing ON implementing.id = e.from_id AND implementing.view_gen = e.view_gen JOIN nodes n ON n.id = e.to_id AND n.view_gen = e.view_gen WHERE e.kind = ? AND n.kind = ? AND n.meta IS NOT NULL AND e.view_gen = ?",
"scoped_dead_code.go:249": "SELECT e.from_id, n.id, n.meta FROM nodes AS implementing INDEXED BY nodes_by_repo CROSS JOIN edges e INDEXED BY edges_by_from ON e.from_id = implementing.id AND e.view_gen = implementing.view_gen AND e.kind = ? JOIN nodes n ON n.id = e.to_id AND n.view_gen = e.view_gen WHERE implementing.view_gen = ? AND implementing.repo_prefix = ? AND n.kind = ? AND n.meta IS NOT NULL",
"scoped_edge_kind_evict.go:73": "DELETE FROM edges WHERE from_id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND kind IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?",
"scoped_projection.go:532": "SELECT id FROM edges INDEXED BY edges_by_kind WHERE kind = ? AND id > ? AND id <= ? ORDER BY id LIMIT 1 OFFSET ?",
"scoped_projection.go:534": "SELECT id FROM edges INDEXED BY edges_by_generation WHERE view_gen = ? AND id > ? AND id <= ? ORDER BY id LIMIT 1 OFFSET ?",
"scoped_projection.go:545": "SELECT view_gen, id FROM edges INDEXED BY edges_by_generation WHERE view_gen > ? ORDER BY view_gen, id LIMIT 1",
"scoped_projection.go:720": "WITH requested_repos(repo_prefix) AS (SELECT CAST(value AS TEXT) FROM json_each(?)) SELECT e.id, e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM nodes AS n JOIN edges AS e ON e.from_id = n.id AND e.view_gen = n.view_gen JOIN requested_repos AS r ON r.repo_prefix = n.repo_prefix WHERE e.kind = ? AND e.view_gen = ? AND e.id > ? AND e.id <= ? ORDER BY e.id LIMIT ?",
"shadow_repo_evict.go:135": "SELECT id, view_gen, from_id, to_id FROM edges WHERE id > ? ORDER BY id LIMIT ?",
"shadow_repo_evict.go:252": "SELECT COALESCE(MAX(id), 0) FROM edges",
"shadow_repo_evict.go:341": "DELETE FROM edges WHERE id IN (SELECT CAST(value AS INTEGER) FROM json_each(?)) AND view_gen=?",
"store.go:1283": "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('nodes','edges')",
"store.go:2257": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_generation WHERE view_gen = ? ORDER BY id",
"store.go:2268": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_generation WHERE view_gen > 0 AND view_gen = ? ORDER BY id",
"store.go:2272": "SELECT COUNT(*) FROM edges INDEXED BY edges_by_generation WHERE view_gen > 0 AND view_gen = ?",
"store.go:2284": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE kind = ? AND +view_gen = ?",
"store.go:2286": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_kind_generation WHERE kind = ? AND view_gen = ?",
"store.go:2289": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_generation WHERE view_gen > 0 AND view_gen = ? AND kind = ?",
"store.go:2414": "SELECT COUNT(*) FROM edges WHERE view_gen = ?2 AND from_id IN ( SELECT id FROM nodes WHERE repo_prefix = ?1 AND view_gen = ?2 )",
"store.go:2440": "INSERT OR IGNORE INTO edges (view_gen, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
"store.go:2453": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE from_id = ? AND view_gen = ? ORDER BY line, id",
"store.go:2455": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE to_id = ? AND view_gen = ? ORDER BY kind, id",
"store.go:2459": "SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM edges e JOIN nodes n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE n.repo_prefix = ? AND e.view_gen = ?",
"store.go:2468": "SELECT COUNT(*) FROM edges WHERE view_gen = ?",
"store.go:2476": "DELETE FROM edges WHERE from_id = ? AND to_id = ? AND kind = ? AND view_gen = ?",
"store.go:2479": "SELECT origin FROM edges WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ?",
"store.go:2481": "UPDATE edges SET origin = ?, tier = ? WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ?",
"store.go:2483": "UPDATE edges SET confidence = ?, confidence_label = ?, origin = ?, tier = ?, meta = ?, resolve_terminal = ?, resolve_terminal_reason = ?, semantic_source = ? WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ?",
"store.go:2485": "DELETE FROM edges WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ?",
"store.go:2491": "SELECT 1 FROM edges WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ? LIMIT 1",
"store.go:2848": "UPDATE edges SET origin = ?, tier = ? WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ?",
"store.go:2888": "UPDATE edges SET confidence = ?, confidence_label = ?, origin = ?, tier = ?, meta = ?, resolve_terminal = ?, resolve_terminal_reason = ?, semantic_source = ? WHERE from_id = ? AND to_id = ? AND kind = ? AND file_path = ? AND line = ? AND view_gen = ?",
"store.go:3251": "DELETE FROM edges WHERE from_id = ? AND to_id = ? AND kind = ? AND view_gen = ?",
"store.go:3612": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE from_id IN (?) AND view_gen = ?",
"store.go:4007": "SELECT n.repo_prefix, COUNT(*) FROM nodes n INDEXED BY nodes_by_repo_kind CROSS JOIN edges e ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE n.repo_prefix > '' AND n.view_gen = ? GROUP BY n.repo_prefix",
"store.go:4014": "SELECT n.repo_prefix, COUNT(*) FROM edges e JOIN nodes n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE n.repo_prefix <> '' AND e.view_gen = ? GROUP BY n.repo_prefix",
"store.go:4027": "SELECT edges > 0 AND edges >= (SELECT SUM(nodes) FROM generation_row_counts) AND EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'index' AND tbl_name = 'edges' AND name IN ('edges_by_from', 'edges_by_from_line', 'edges_by_from_line_kind')) FROM generation_row_counts WHERE view_gen = ?",
"store.go:4245": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE view_gen > 0 AND view_gen = ? AND kind = ?",
"store_aggregators.go:140": "SELECT kind, COUNT(*) FROM edges WHERE view_gen = ? GROUP BY kind",
"store_aggregators.go:171": "SELECT n.id, (SELECT COUNT(*) FROM edges e WHERE e.to_id = n.id AND e.view_gen = ?) AS in_count, (SELECT COUNT(*) FROM edges e WHERE e.from_id = n.id AND e.view_gen = ?) AS out_count FROM nodes n WHERE n.kind IN (?) AND n.view_gen = ?",
"store_aggregators.go:286": "SELECT COALESCE(NULLIF(n.file_path, ''), n.id) AS path, COUNT(*) AS cnt FROM edges e JOIN nodes n ON e.to_id = n.id AND n.view_gen = e.view_gen WHERE e.kind = ? AND e.view_gen = ?",
"store_aggregators.go:346": "SELECT to_id, COUNT(*) FROM edges WHERE to_id IN (?) AND view_gen = ? GROUP BY to_id",
"store_aggregators.go:371": "SELECT e.kind, nf.repo_prefix, nt.repo_prefix, COUNT(*) FROM edges e JOIN nodes nf ON e.from_id = nf.id AND nf.view_gen = e.view_gen JOIN nodes nt ON e.to_id = nt.id AND nt.view_gen = e.view_gen WHERE nf.repo_prefix <> nt.repo_prefix AND e.view_gen = ? GROUP BY e.kind, nf.repo_prefix, nt.repo_prefix",
"store_aggregators.go:420": "SELECT nf.file_path, nf.id, nf.name, nf.kind FROM edges e JOIN nodes nt ON e.to_id = nt.id AND nt.view_gen = e.view_gen JOIN nodes nf ON e.from_id = nf.id AND nf.view_gen = e.view_gen WHERE e.kind = ? AND (nt.file_path = ? OR nt.id = ?) AND e.view_gen = ? ORDER BY nf.file_path",
"store_aggregators.go:506": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE kind IN (?) AND view_gen = ? ORDER BY id",
"store_aggregators.go:533": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE kind IN ('calls','references') AND (to_id GLOB 'dep::*' OR to_id GLOB 'external::*' OR to_id GLOB 'stdlib::*' OR to_id GLOB '*::stdlib::*' OR to_id GLOB 'external-call::*') AND view_gen = ? ORDER BY id",
"store_aggregators.go:545": "SELECT COALESCE(MAX(id), 0) FROM edges",
"store_aggregators.go:578": "SELECT id, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_external WHERE view_gen = ? AND id > ? AND id <= ? AND kind = ? AND (to_id GLOB 'dep::*' OR to_id GLOB 'external::*' OR to_id GLOB 'stdlib::*' OR to_id GLOB '*::stdlib::*' OR to_id GLOB 'external-call::*') ORDER BY id LIMIT 512",
"store_aggregators.go:610": "SELECT DISTINCT to_id FROM edges WHERE kind IN (?) AND (to_id GLOB 'dep::*' OR to_id GLOB 'external::*' OR to_id GLOB 'stdlib::*' OR to_id GLOB '*::stdlib::*' OR to_id GLOB 'external-call::*') AND view_gen = ?",
"store_aggregators.go:764": "SELECT e.from_id, e.to_id FROM edges e JOIN nodes nf ON e.from_id = nf.id AND nf.view_gen = e.view_gen JOIN nodes nt ON e.to_id = nt.id AND nt.view_gen = e.view_gen WHERE e.kind IN (?) AND nf.kind IN (?) AND nt.kind IN (?) AND e.view_gen = ?",
"store_aggregators.go:810": "SELECT n.id, (SELECT COUNT(*) FROM edges e WHERE e.to_id = n.id AND e.view_gen = ?) AS in_count, (SELECT COUNT(*) FROM edges e WHERE e.from_id = n.id AND e.view_gen = ?) AS out_count, 0 AS usage_in FROM nodes n WHERE n.id IN (?) AND n.view_gen = ?",
"store_aggregators.go:907": "SELECT from_id, to_id FROM edges WHERE kind IN (?) AND view_gen = ?",
"store_aggregators.go:92": "SELECT to_id, COUNT(*) FROM edges WHERE kind IN (?) AND view_gen = ? GROUP BY to_id",
"store_analysis.go:227": "SELECT e.from_id, n.id, n.meta FROM edges e JOIN nodes n ON n.id = e.to_id AND n.view_gen = e.view_gen WHERE e.kind = ? AND n.kind = ? AND n.meta IS NOT NULL AND e.view_gen = ?",
"store_analysis.go:279": "SELECT e.to_id, n.id, n.name, n.file_path, n.start_line, n.repo_prefix FROM edges e JOIN nodes n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE e.kind = ? AND n.kind = ? AND e.view_gen = ? ORDER BY e.id",
"store_analysis.go:285": "SELECT e.to_id, n.id, n.name, n.file_path, n.start_line, n.repo_prefix FROM edges AS e INDEXED BY edges_by_generation JOIN nodes n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE e.view_gen > 0 AND e.view_gen = ? AND e.kind = ? AND n.kind = ? ORDER BY e.id",
"store_analysis.go:345": "SELECT e.from_id, e.to_id, nf.kind, nt.kind, e.origin FROM edges e JOIN nodes nf ON nf.id = e.from_id AND nf.view_gen = e.view_gen JOIN nodes nt ON nt.id = e.to_id AND nt.view_gen = e.view_gen WHERE e.kind IN (?,?,?) AND nf.kind IN (?,?) AND nt.kind IN (?,?) AND e.view_gen = ? ORDER BY e.id",
"store_analysis.go:587": "SELECT e.id FROM edges e WHERE e.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND e.kind IN (?)",
"store_analysis.go:606": "SELECT e.id FROM nodes n CROSS JOIN edges e ON e.from_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND e.kind IN (?)",
"store_analysis.go:613": "SELECT e.id FROM nodes n CROSS JOIN edges e ON e.to_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND e.kind IN (?)",
"store_analysis.go:817": "SELECT from_id, to_id, file_path, line FROM edges WHERE kind = ? AND view_gen = ?",
"store_analysis.go:884": "SELECT n.name, n.meta FROM edges e JOIN nodes n ON n.id = e.to_id AND n.view_gen = e.view_gen WHERE e.from_id = ? AND e.kind = ? AND n.kind = ? AND n.meta IS NOT NULL AND e.view_gen = ? ORDER BY e.id",
"store_call_reference_outgoing.go:88": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges INDEXED BY edges_by_from_line_kind WHERE from_id IN (?) AND view_gen = ? AND kind IN (?, ?)",
"store_call_reference_outgoing.go:90": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE from_id IN (?) AND view_gen = ?",
"store_fnvalue.go:33": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE to_id >= 'unresolved::fnvalue::' AND to_id < 'unresolved::fnvalue:;' AND view_gen = ?",
"store_fnvalue.go:41": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE to_id LIKE '%::unresolved::fnvalue::%' AND view_gen = ?",
"store_light_edges.go:34": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo FROM edges WHERE view_gen = ? ORDER BY id",
"store_light_edges.go:39": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo FROM edges INDEXED BY edges_by_kind_generation WHERE kind IN (?) AND view_gen = ? ORDER BY id",
"store_light_edges.go:51": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo FROM edges WHERE kind IN (?) AND view_gen = ? ORDER BY id",
"store_lookups.go:354": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo FROM edges WHERE from_id IN (?) AND view_gen = ? LIMIT ?",
"store_lookups.go:650": "WITH wanted(from_id, to_id) AS (VALUES (?, ?), (?, ?)) SELECT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM wanted AS w CROSS JOIN edges AS e INDEXED BY sqlite_autoindex_edges_1 ON e.from_id = w.from_id AND e.to_id = w.to_id WHERE +e.view_gen = ? ORDER BY e.kind, e.id",
"store_lookups.go:659": "WITH wanted(from_id, line, kind) AS (VALUES (?, ?, ?), (?, ?, ?)) SELECT DISTINCT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM wanted AS w CROSS JOIN edges AS e ON e.from_id = w.from_id AND e.kind = w.kind AND e.line = w.line WHERE e.view_gen = ?",
"store_lookups.go:667": "WITH wanted(from_id, line) AS (VALUES (?, ?), (?, ?)) SELECT DISTINCT e.from_id, e.to_id, e.kind, e.file_path, e.line, e.confidence, e.confidence_label, e.origin, e.tier, e.cross_repo, e.meta, e.resolve_terminal, e.resolve_terminal_reason, e.semantic_source FROM wanted AS w CROSS JOIN edges AS e ON e.from_id = w.from_id AND e.line = w.line WHERE e.view_gen = ?",
"store_outgoing_metadata.go:52": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE from_id IN (?) AND view_gen = ? LIMIT ?",
"store_purge.go:464": "DELETE FROM edges WHERE from_id >= ? AND from_id < ? AND file_path >= ? AND file_path < ? AND kind IN ('arg_of', 'value_flow')",
"store_purge.go:505": "DELETE FROM edges WHERE from_id IN ()",
"store_purge.go:534": "SELECT MIN(id) FROM edges",
"store_purge.go:537": "SELECT MAX(id) FROM edges",
"store_purge.go:545": "SELECT id FROM edges WHERE id > ? ORDER BY id LIMIT 1 OFFSET ?",
"store_purge.go:549": "DELETE FROM edges WHERE id > ? AND id <= ? AND to_id IN (SELECT id FROM purge_node_ids)",
"store_stats_context.go:54": "SELECT nodes, edges FROM generation_row_counts WHERE view_gen = ?",
"store_valueref.go:20": "SELECT from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE to_id >= 'unresolved::valueref::' AND to_id < 'unresolved::valueref:;' AND kind = 'reads' AND view_gen = ?",
"structural_integrity.go:155": "SELECT COALESCE(NULLIF(n.repo_prefix, ''), 'unknown'), e.kind, CASE WHEN instr(e.to_id, '#param:') > 0 THEN 'parameter_target' ELSE 'local_target' END, CASE WHEN trim(COALESCE(e.origin, '')) = '' THEN 'unknown' ELSE lower(substr(trim(e.origin), 1, 48)) END, COUNT(*) FROM edges e LEFT JOIN nodes n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE e.kind IN (?, ?, ?, ?, ?) AND (instr(e.to_id, '#param:') > 0 OR instr(e.to_id, '#local:') > 0) AND e.view_gen = ? GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3, 4",
"structural_integrity.go:194": "SELECT COALESCE(NULLIF(n.repo_prefix, ''), 'unknown'), e.kind, CASE WHEN instr(e.to_id, '#param:') > 0 THEN 'parameter_target' ELSE 'local_target' END, CASE WHEN trim(COALESCE(e.origin, '')) = '' THEN 'unknown' ELSE lower(substr(trim(e.origin), 1, 48)) END, e.from_id, e.to_id, e.file_path, e.line FROM edges e LEFT JOIN nodes n ON n.id = e.from_id AND n.view_gen = e.view_gen WHERE e.kind IN (?, ?, ?, ?, ?) AND (instr(e.to_id, '#param:') > 0 OR instr(e.to_id, '#local:') > 0) AND e.view_gen = ? ORDER BY 1, 2, 3, 4, e.from_id, e.to_id, e.file_path, e.line, e.id LIMIT ?",
"test_edge_projection.go:131": "SELECT MAX(id) FROM edges WHERE kind = ? AND view_gen = ?",
"test_edge_projection.go:141": "SELECT id, from_id, to_id, kind, file_path, line FROM edges WHERE kind = ? AND id > ? AND id <= ? AND view_gen = ? ORDER BY id LIMIT ?",
"test_edge_projection.go:181": "WITH requested(from_id) AS ( SELECT CAST(value AS TEXT) FROM json_each(?) ) SELECT e.from_id, e.to_id, e.file_path, e.line FROM requested AS r CROSS JOIN edges AS e INDEXED BY edges_by_from WHERE e.from_id = r.from_id AND e.kind = ? AND e.view_gen = ? AND e.id <= ? ORDER BY e.from_id, e.id",
"test_edge_projection.go:224": "SELECT MAX(id) FROM edges WHERE kind = ? AND view_gen = ?",
"save: moved node lines (UPDATE nodes)": "UPDATE nodes SET start_line = json_extract(moved.value, '$[1]') FROM json_each(?) AS moved WHERE nodes.id = json_extract(moved.value, '$[0]') AND nodes.view_gen = ?",
"save: clone_sig (UPDATE nodes)": "UPDATE nodes SET clone_sig = NULL WHERE id IN (SELECT value FROM json_each(?)) AND view_gen = ?",
"save: doomed edges (DELETE by id)": "DELETE FROM edges WHERE id IN (SELECT value FROM json_each(?))",
"save: outgoing edges (read)": "SELECT id, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE from_id IN (SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND view_gen = ?",
"save: outgoing edges with contracts (read)": "SELECT id, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE from_id IN (SELECT id FROM nodes WHERE ((file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND kind <> ?) OR (id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND kind = ? AND view_gen = ?)) AND view_gen = ?",
"save: detached edges (read)": "SELECT id, from_id, to_id, kind, file_path, line, confidence, confidence_label, origin, tier, cross_repo, meta, resolve_terminal, resolve_terminal_reason, semantic_source FROM edges WHERE file_path IN (SELECT value FROM json_each(?)) AND +view_gen = ? AND from_id NOT IN (SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?)",
"save: incoming edges (DELETE)": "DELETE FROM edges WHERE to_id IN (SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND view_gen = ? AND (from_id, to_id, kind, file_path, line) NOT IN (SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]'), json_extract(value, '$[2]'), json_extract(value, '$[3]'), json_extract(value, '$[4]') FROM json_each(?)) AND from_id NOT IN (SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND NOT (kind = ? AND to_id IN (SELECT value FROM json_each(?)))",
"save: incoming edges with contracts (DELETE)": "DELETE FROM edges WHERE to_id IN (SELECT id FROM nodes WHERE ((file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND kind <> ?) OR (id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND kind = ? AND view_gen = ?)) AND view_gen = ? AND (from_id, to_id, kind, file_path, line) NOT IN (SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]'), json_extract(value, '$[2]'), json_extract(value, '$[3]'), json_extract(value, '$[4]') FROM json_each(?)) AND from_id NOT IN (SELECT id FROM nodes WHERE ((file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND kind <> ?) OR (id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND kind = ? AND view_gen = ?)) AND NOT (kind = ? AND to_id IN (SELECT value FROM json_each(?)))",
"save: stored nodes of the files (read)": "SELECT id, kind, name, qual_name, file_path, repo_prefix, start_line, end_line, start_column, end_column, clone_sig IS NOT NULL FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?",
"save: nodes that go (DELETE)": "DELETE FROM nodes WHERE (file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND id NOT IN (SELECT value FROM json_each(?))",
"save: coupling, edges sited in the files": "SELECT e.id FROM edges e WHERE e.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))",
"save: coupling, edges from the files' nodes": "SELECT e.id FROM nodes n CROSS JOIN edges e ON e.from_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))",
"save: coupling, edges to the files' nodes": "SELECT e.id FROM nodes n CROSS JOIN edges e ON e.to_id = n.id AND e.view_gen = n.view_gen WHERE n.file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?))",
"save: coupling, edges into an unowned source": "SELECT ni.repo_prefix FROM (SELECT value AS from_id FROM json_each(?)) j CROSS JOIN edges i ON i.to_id = j.from_id AND i.view_gen = ? CROSS JOIN nodes ni INDEXED BY sqlite_autoindex_nodes_1 ON ni.id = i.from_id AND ni.view_gen = i.view_gen",
"save: coupling, edges of a frontier": "SELECT e.from_id FROM (SELECT value AS id FROM json_each(?)) f CROSS JOIN edges e ON e.id = f.id CROSS JOIN nodes nf INDEXED BY sqlite_autoindex_nodes_1 ON nf.id = e.from_id AND nf.view_gen = e.view_gen CROSS JOIN nodes nt INDEXED BY sqlite_autoindex_nodes_1 ON nt.id = e.to_id AND nt.view_gen = e.view_gen WHERE e.view_gen = ?",
"save: stored nodes, with contracts (read)": "SELECT id, kind, name, qual_name, file_path, repo_prefix, start_line, end_line, start_column, end_column, clone_sig IS NOT NULL FROM nodes WHERE ((file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND kind <> ?) OR (id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND kind = ? AND view_gen = ?)",
"save: stored nodes, with old spellings (read)": "SELECT id, kind, name, qual_name, file_path, repo_prefix, start_line, end_line, start_column, end_column, clone_sig IS NOT NULL FROM nodes WHERE id IN (SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ? UNION ALL SELECT id FROM nodes WHERE id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND view_gen = ?",
"save: nodes that go, with contracts (DELETE)": "DELETE FROM nodes WHERE (((file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND kind <> ?) OR (id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND kind = ? AND view_gen = ?)) AND id NOT IN (SELECT value FROM json_each(?))",
"save: nodes that go, with old spellings (DELETE)": "DELETE FROM nodes WHERE (id IN (SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ? UNION ALL SELECT id FROM nodes WHERE id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND view_gen = ?) AND id NOT IN (SELECT value FROM json_each(?))",
"save: incoming edges, with old spellings (DELETE)": "DELETE FROM edges WHERE to_id IN (SELECT id FROM nodes WHERE id IN (SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ? UNION ALL SELECT id FROM nodes WHERE id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND view_gen = ?) AND view_gen = ? AND (from_id, to_id, kind, file_path, line) NOT IN (SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]'), json_extract(value, '$[2]'), json_extract(value, '$[3]'), json_extract(value, '$[4]') FROM json_each(?)) AND from_id NOT IN (SELECT id FROM nodes WHERE id IN (SELECT id FROM nodes WHERE file_path IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ? UNION ALL SELECT id FROM nodes WHERE id IN (SELECT CAST(value AS TEXT) FROM json_each(?)) AND view_gen = ?) AND view_gen = ?) AND NOT (kind = ? AND to_id IN (SELECT value FROM json_each(?)))"
},
"temp": [
"CREATE TEMP TABLE IF NOT EXISTS go_receiver_rebind_candidates ( edge_id INTEGER PRIMARY KEY, new_to TEXT NOT NULL ) WITHOUT ROWID",
"CREATE TABLE temp.go_receiver_rebind_files (file_path TEXT PRIMARY KEY) WITHOUT ROWID",
"CREATE TABLE temp.edge_update_matches (edge_id INTEGER PRIMARY KEY, a, b, c, d, e, f, g, h, i)"
]
}
JSON
cat > "$work/toy.py" <<'PY'
import collections, json, os, pathlib, queue, socket, subprocess, sys, threading, time

P, WINDOWS = pathlib.Path, os.name == 'nt'
QUIET = 6 if os.environ.get("MINI") else 30
MINI = bool(os.environ.get("MINI"))


def say(*a, **kw):
    print(*a, flush=True, **kw)


def percentile(xs, p):
    xs = sorted(xs)
    return xs[min(len(xs) - 1, len(xs) * p // 100)] if xs else float('nan')


def line(name, xs):
    return f'{name}: {len(xs)} calls, p50 {percentile(xs, 50):.3f} s, p95 {percentile(xs, 95):.3f} s, p99 {percentile(xs, 99):.3f} s, longest {max(xs, default=float("nan")):.3f} s'


class Session:
    """One agent: its own `gortex mcp` process, started in its worktree."""

    def __init__(self, daemon, cwd, name):
        self.n, self.replies, self.cwd = 0, queue.Queue(), str(cwd)
        self.errors = open(daemon.root / f'{name}.err', 'a')
        self.p = subprocess.Popen([daemon.binary, 'mcp'], cwd=cwd, env=daemon.env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=self.errors, text=True, encoding='utf-8', bufsize=1)
        threading.Thread(target=self.read, daemon=True).start()
        _, m = self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'load-check', 'version': '1'}}, 180)
        if 'result' not in m:
            sys.exit(f'{name}: no session: {m}')
        self.send({'jsonrpc': '2.0', 'method': 'notifications/initialized'})

    def read(self):
        for text in self.p.stdout:
            try:
                m = json.loads(text)
            except ValueError:
                continue
            if 'id' in m and 'method' not in m:
                self.replies.put(m)

    def send(self, m):
        self.p.stdin.write(json.dumps(m) + '\n')
        self.p.stdin.flush()

    def rpc(self, method, params, limit):
        self.n += 1
        start = time.perf_counter()
        self.send({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params})
        while True:
            try:
                m = self.replies.get(timeout=max(.01, limit - (time.perf_counter() - start)))
            except queue.Empty:
                return time.perf_counter() - start, {'error': {'code': 0, 'message': f'no answer in {limit} s'}}
            if m['id'] == self.n:
                return time.perf_counter() - start, m

    def tool(self, name, **arguments):
        """(seconds, outcome, body): outcome is ok, given up, busy or error."""
        # The folder is named in every call: this program is the parent of all sessions and sits in none of the worktrees.
        seconds, m = self.rpc('tools/call', {'name': name, 'arguments': arguments, '_meta': {'cwd': self.cwd}}, 90)
        if 'error' in m:
            e = m['error']
            return seconds, 'busy' if e.get('code') == -32002 else 'given up' if e.get('code') in (0, -32001) or 'abandoned' in str(e) else 'error', e
        r = m['result']
        text = '\n'.join(c.get('text', '') for c in r.get('content', []))
        if r.get('isError'):
            return seconds, 'given up' if 'was abandoned' in text else 'error', text[:600]
        try:
            return seconds, 'ok', json.loads(text)
        except ValueError:
            return seconds, 'ok', text

    def changes(self):
        return self.tool('change', operation='detect', source={'scope': 'all'}, output={'format': 'json', 'max_bytes': 0})

    def close(self):
        self.p.stdin.close()
        try:
            self.p.wait(20)
        except subprocess.TimeoutExpired:
            self.p.kill()


class Daemon:
    def __init__(self, root, binary, **extra):
        self.root, self.binary = root, binary
        drop = ('GORTEX_', 'GIT_', 'XDG_', 'GITHUB_', 'RUNNER_', 'ACTIONS_')
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(drop)}
        for name in ('GOCACHE', 'GOMODCACHE', 'GOPATH'):
            self.env[name] = subprocess.run(['go', 'env', name], capture_output=True, text=True, check=True).stdout.strip()
        for d in ('home', 'tmp'):
            (root / d).mkdir(parents=True, exist_ok=True)
        home, tmp = str(root / 'home'), str(root / 'tmp')
        self.env.update({k: home for k in ('HOME', 'USERPROFILE', 'APPDATA', 'LOCALAPPDATA', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')})
        self.env.update({k: tmp for k in ('TMPDIR', 'TMP', 'TEMP')})
        self.env.update(GORTEX_DAEMON_SOCKET=str(root / 'd.sock'), GORTEX_DAEMON_PIDFILE=str(root / 'd.pid'), GORTEX_DAEMON_LOGFILE=str(root / 'daemon.log'),
                        GORTEX_POTION_DOWNLOAD='0', GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL=str(root / 'gitconfig'), **extra)
        (root / 'gitconfig').write_text('[user]\n\tname = t\n\temail = t@example.invalid\n[core]\n\tautocrlf = false\n\tlongpaths = true\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n')
        self.log = root / 'stdout.txt'
        self.out = open(self.log, 'a')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(root / 'store.sqlite')], cwd=root, env=self.env,
                                  stdin=subprocess.DEVNULL, stdout=self.out, stderr=subprocess.STDOUT)
        start = time.time()
        while self.status() is None:
            if time.time() - start > 600 or self.p.poll() is not None:
                self.fail('the daemon did not answer')
            time.sleep(1)

    def fail(self, why):
        say(why, '\n'.join(self.log.read_text(errors='replace').split('\n')[-25:]))
        sys.exit(1)

    def control(self, kind):
        if WINDOWS:
            return None
        s = socket.socket(socket.AF_UNIX)
        s.settimeout(60)
        try:
            s.connect(str(self.root / 'd.sock'))
            f = s.makefile('rw')
            for m in ({'version': 1, 'mode': 'control', 'client': 'load-check'}, {'kind': kind}):
                f.write(json.dumps(m) + '\n')
                f.flush()
                r = json.loads(f.readline() or '{}')
            return r.get('result')
        except (OSError, ValueError):
            return None
        finally:
            s.close()

    def status(self):
        if not WINDOWS:
            return self.control('status')
        r = subprocess.run([self.binary, 'daemon', 'status', '--format', 'json'], cwd=self.root, env=self.env, capture_output=True, text=True, encoding='utf-8')
        try:
            return json.loads(r.stdout)
        except ValueError:
            return None

    def busy(self):
        """(processor seconds used so far, whether a child process runs)"""
        pid = self.p.pid
        if WINDOWS:
            ask = f"(Get-Process -Id {pid}).CPU; @(Get-CimInstance Win32_Process -Filter 'ParentProcessId={pid}').Count"
            r = subprocess.run(['powershell', '-NoProfile', '-Command', ask], capture_output=True, text=True).stdout.split()
            return (float(r[0].replace(',', '.')), int(r[1]) > 0) if len(r) == 2 else (0, True)
        ticks, children = 0, False
        for x in filter(str.isdigit, os.listdir('/proc')):
            try:
                f = open(f'/proc/{x}/stat').read().rsplit(')', 1)[1].split()
            except OSError:
                continue
            if int(x) == pid:
                ticks = int(f[11]) + int(f[12])
            children = children or (int(f[1]) == pid and f[0] != 'Z')
        return ticks / os.sysconf('SC_CLK_TCK'), children

    def ready(self, limit=5400, quiet=QUIET):
        """Waits until everything is indexed and the daemon has rested for a while."""
        start = rested = time.time()
        used, _ = self.busy()
        while time.time() - start < limit and self.p.poll() is None:
            time.sleep(3)
            before, (used, children) = used, self.busy()
            probe = {'ready': True, 'enriched': True} if WINDOWS else self.control('probe') or {}
            if used - before > .6 or children or not (probe.get('ready') and probe.get('enriched')):
                rested = time.time()
            if time.time() - rested > quiet:
                return
        self.fail('not ready in time')

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            self.p.wait(300)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.out.close()


def git(daemon, cwd, *a):
    return subprocess.run(['git', *a], cwd=cwd, env=daemon.env, check=True, capture_output=True, text=True, encoding='utf-8').stdout


import re, shutil, sqlite3

root, old, new, label = P(sys.argv[1]).resolve(), sys.argv[2], sys.argv[3], sys.argv[4]
project = os.environ['PROJECT']
FILES = ['internal/graph/store_sqlite/file_replace_evict.go', 'internal/graph/store_sqlite/store.go']
STORE = root / 'store.sqlite'
LIMIT = 40 if MINI else 300
MINI_KEEPS = ('go.mod', 'internal/graph/store_sqlite')


def store(query, *args):
    c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True, timeout=30)
    try:
        return c.execute(query, args).fetchall()
    finally:
        c.close()


RESULT = {'times': {}, 'plans': {}}


def record(when):
    rows = store("SELECT idx, stat FROM sqlite_stat1 WHERE tbl = 'edges' ORDER BY idx")
    say(f'  {when}: {store("SELECT count(*) FROM edges")[0][0]} edges; measured: ' + ', '.join(f'{i} {s}' for i, s in rows))
    given = json.load(open(os.environ['STATEMENTS'], encoding='utf-8'))
    c = sqlite3.connect(f'file:{STORE}?mode=ro', uri=True, timeout=30, isolation_level=None)
    for t in given['temp']:
        c.execute(t)
    plans = RESULT['plans'][when] = {}
    for name, q in given['statements'].items():
        marks = max([int(x) for x in re.findall(r'\?(\d+)', q)] or [0]) or q.count('?')
        try:
            plans[name] = [r[3] for r in c.execute('EXPLAIN QUERY PLAN ' + q, ('[]',) * marks)]
        except sqlite3.Error as e:
            plans[name] = [f'no plan: {e}']
    c.close()


def repo(path):
    git(d, path, 'add', '-A')
    git(d, path, 'commit', '-q', '-m', 'change')


def track(path):
    start = time.time()
    r = subprocess.run([d.binary, 'track', '--loading-wait', '90m', str(path)], cwd=path, env=d.env, stdout=subprocess.DEVNULL, stderr=d.out)
    if r.returncode:
        d.fail('the project could not be tracked')
    usable = time.time() - start
    d.ready()
    return usable


def series(when, count):
    """Saves one after the other: each adds a function at the top of the file that calls the one before it, so every line below moves."""
    for f in FILES:
        s, path, kind = Session(d, large, 'editor'), large / f, 'T' + str(FILES.index(f))
        n = int(re.search(rf'// top {kind} (\d+)\n', path.read_text())[1])
        _, outcome, body = s.tool('search', operation='symbols', query=f'Top{kind}N{n - 1}', output={'format': 'json'})
        m = re.search(rf'"([^"]*)::Top{kind}N{n - 1}"', json.dumps(body))
        if not m:
            d.fail(f'RESULT BAD  Top{kind}N{n - 1} is not found: {outcome} {str(body)[:600]}')
        times = []
        for _ in range(count):
            start = time.time()
            text = f'func Top{kind}N{n}() int {{\n\treturn Top{kind}N{n - 1}() + 1\n}}\n\n// top {kind} {n + 1}'
            confirmed, outcome, body = s.tool('edit', operation='file', target={'file': str(path)}, match=f'// top {kind} {n}', replacement=text)
            if f'// top {kind} {n + 1}\n' not in path.read_text():
                d.fail(f'RESULT BAD  save {n} was not written: {outcome} {str(body)[:600]}')
            linked = None
            while time.time() - start < LIMIT:
                _, outcome, body = s.tool('relations', operation='callers', target={'symbol': f'{m[1]}::Top{kind}N{n - 1}'}, options={'depth': 1, 'limit': 20}, output={'format': 'json'})
                if outcome == 'ok' and re.search(rf'::Top{kind}N{n}\b', json.dumps(body)):
                    linked = time.time() - start
                    break
                time.sleep(.1)
            times.append((confirmed, linked))
            n += 1
            if linked is None:
                break  # one save over the limit is enough
            time.sleep(2)
        s.close()
        edges = store('SELECT count(*) FROM edges WHERE file_path LIKE ?', '%' + f)[0][0] if 'file_path' in [c[1] for c in store('PRAGMA table_info(edges)')] else '?'
        RESULT['times'].setdefault(when, {})[P(f).name] = times
        seen = [x for _, x in times if x is not None]
        say(f'RESULT {label} | {"small" if MINI else "large"} project, {when} | {P(f).name}, {edges} edges | {len(times)} saves | confirmed p50 {percentile([c for c, _ in times], 50):.2f} s | links there after '
            + ' '.join('more than %d' % LIMIT if x is None else f'{x:.1f}' for _, x in times) + f' s, p50 {percentile(seen, 50):.1f}')
        d.ready(quiet=6)


root.mkdir(parents=True)
toy, large = root / 'toy', root / 'large'
d = Daemon(root, old)
toy.mkdir()
(toy / 'go.mod').write_text('module example.com/toy\n\ngo 1.24\n')
(toy / 'main.go').write_text('package main\n\nfunc main() {\n\tprintln(add(1, 2))\n}\n\nfunc add(a, b int) int {\n\treturn a + b\n}\n')
git(d, toy, 'init', '-q')
repo(toy)
git(d, root, 'clone', '-q', '--no-hardlinks', os.getcwd(), str(large))
git(d, large, 'checkout', '-q', '--detach', project)
if MINI:
    git(d, large, 'rm', '-q', '-r', '--', '.', *(f':!{x}' for x in MINI_KEEPS))
for i, f in enumerate(FILES):
    t = (large / f).read_text()
    head, tail = t.split('\n)\n', 1)  # after the imports
    (large / f).write_text(f'{head}\n)\n\nfunc TopT{i}N0() int {{\n\treturn 0\n}}\n\n// top T{i} 1\n{tail}')
repo(large)
track(toy)
record('the toy project')
d.stop()
d = Daemon(root, new)
d.ready()
record('opened by this version')
start = time.time()
usable = track(large)
say(f'  the large project was usable after {usable:.0f} s, at rest after {time.time() - start - QUIET:.0f} s')
record('with the large project')
series('before the commit', 3 if MINI else 6)
repo(large)
time.sleep(5)
d.ready()
record('after the commit')
series('after the commit', 3 if MINI else 6)
for f in (d.log, root / 'daemon.log'):
    for t in open(f, errors='replace') if f.exists() else ():
        if 'planner stats' in t:
            say('  log:', t.strip()[:300])
d.stop()
json.dump(RESULT, open(sys.argv[5], 'w', encoding='utf-8'))
PY
cat > "$work/judge.py" <<'PY'
import json, re, sys

without, with_ = (json.load(open(p, encoding='utf-8')) for p in sys.argv[1:3])
large = sys.argv[3] == 'large'
LIMITS = {'store.go': 8, 'file_replace_evict.go': 1.5}
bad = 0
median = lambda xs: sorted(999 if x is None else x for x in xs)[len(xs) // 2]
for when, files in with_['times'].items():
    for name, times in files.items():
        for k, what in ((0, 'confirmed'), (1, 'links there')):
            new, old = median([t[k] for t in times]), median([t[k] for t in without['times'][when][name]])
            wrong = []
            if new > old * 1.1 + .2:
                wrong.append('slower than without the change')
            if large and when == 'before the commit' and k == 1 and new > LIMITS[name]:
                wrong.append(f'over the limit of {LIMITS[name]} s')
            bad += len(wrong)
            print(f"RESULT {'RED  ' if wrong else 'GREEN'} | {sys.argv[3]} project, {when} | {name}, {what}: median {new:.2f} s with the change, {old:.2f} s without {' '.join(wrong)}")
# The tables that a plan walks, whatever the index.
walks = lambda p: {x.split()[1] for x in p if x.startswith('SCAN ') or x.endswith('(view_gen=?)')}
stale, fresh, later = without['plans']['with the large project'], with_['plans']['with the large project'], without['plans']['after the commit']
changed = [n for n in fresh if fresh[n] != stale[n]]
worse = [n for n in changed if walks(fresh[n]) - walks(stale[n])]
none = sum(p[0].startswith('no plan') for p in fresh.values() if p)
save = lambda names: sum(n.startswith('save: ') for n in names)
bad += save(worse)
print(f"RESULT {'RED  ' if save(worse) else 'GREEN'} | {sys.argv[3]} project, plans | {len(fresh)} statements, {none} without a plan; {len(changed)} change with the second refresh, {save(changed)} of them among the {save(fresh)} of a save;"
      f" {len(worse)} walk another table than before ({save(worse)} of a save), {sum(bool(walks(stale[n]) - walks(fresh[n])) for n in changed)} no longer walk one; {sum(fresh[n] != later[n] for n in fresh)} differ from those without the change after the next commit")
for n in sorted(changed, key=lambda n: (n not in worse, n)):
    if n in worse or n.startswith('save: '):
        gone, new = [x for x in stale[n] if x not in fresh[n]], [x for x in fresh[n] if x not in stale[n]]
        print(f"  {'LOOK, walks ' + ', '.join(walks(fresh[n]) - walks(stale[n])) if n in worse else 'changed'} | {n} | before: {' / '.join(gone)[:230]} | after: {' / '.join(new)[:230]}")
for n in fresh:
    if fresh[n] != later[n] and n.startswith('save: '):
        print(f'  not as after the next commit | {n} | {" / ".join(x for x in fresh[n] if x not in later[n])[:200]} | {" / ".join(x for x in later[n] if x not in fresh[n])[:200]}')
sys.exit(bad > 0)
PY
export STATEMENTS=$work/statements.json PROJECT=$project
build() { # <commit> <program>
	git worktree add -q --detach "$work/src-$2" "$1" && (cd "$work/src-$2" && go build -o "$work/$2" ./cmd/gortex) || { echo "RESULT BAD  $1 does not build"; exit 1; }
}
build $release old; build $base without; build "$changed" with
order="without with"; [ "$PART" = 1 ] || order="with without"
for size in small large; do
	for v in $order; do
		say "$size project, $v the change"
		MINI=$([ $size = small ] && echo 1) $PY "$work/toy.py" "$work/$size-$v" "$work/old" "$work/$v" "$v the change" "$work/$size-$v.json" || { echo "RESULT BAD  $v the change, $size project"; exit 1; }
		rm -rf "$work/$size-$v"
	done
	$PY "$work/judge.py" "$work/$size-without.json" "$work/$size-with.json" $size || bad=1
done
finish
