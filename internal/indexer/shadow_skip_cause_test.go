//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const (
	shadowDecisionMessage = "indexer: shadow-swap decision"
	shadowSkipMessage     = "indexer: skipping in-memory shadow; building against disk store (bounded RAM)"
)

// writeShadowFixtureRepo writes a small Go repository whose symbols carry tag,
// so two repositories indexed into one store stay distinguishable.
func writeShadowFixtureRepo(t *testing.T, tag string, files int) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < files; i++ {
		n := strconv.Itoa(i)
		writeFile(t, filepath.Join(dir, "f"+n+".go"),
			"package p\n\nfunc "+tag+"Func"+n+"() int { return "+n+" }\n")
	}
	return dir
}

// newShadowDecisionIndexer builds an indexer over target with a repository
// prefix and an observed logger. setup may adjust it before the first pass.
func newShadowDecisionIndexer(
	t *testing.T,
	target *store_sqlite.Store,
	prefix string,
	setup func(*Indexer),
) (*Indexer, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zapcore.InfoLevel)
	idx := newContentSourceIndexer(t, target)
	idx.logger = zap.New(core)
	idx.SetRepoPrefix(prefix)
	idx.SetWorkspaceID(prefix)
	idx.SetProjectID(prefix)
	if setup != nil {
		setup(idx)
	}
	t.Cleanup(idx.Close)
	return idx, logs
}

// indexForShadowDecision runs one full index of dir into target and returns
// the observed logs.
func indexForShadowDecision(t *testing.T, target *store_sqlite.Store, prefix, dir string) *observer.ObservedLogs {
	t.Helper()
	idx, logs := newShadowDecisionIndexer(t, target, prefix, nil)
	_, err := idx.IndexCtx(context.Background(), dir)
	require.NoError(t, err)
	return logs
}

func lastLogFields(t *testing.T, logs *observer.ObservedLogs, message string) map[string]any {
	t.Helper()
	entries := logs.FilterMessage(message).All()
	require.NotEmpty(t, entries, "%q must be logged", message)
	return entries[len(entries)-1].ContextMap()
}

// TestShadowRefusalLogsSkipCause pins the diagnostic contract of the shadow
// route choice: every decision names the gate that refused the in-memory
// shadow (or "none" when it was taken) and whether the pass targets a derived
// view generation. The decision line carries both on every pass, because the
// bounded-RAM skip line fires only on an empty store and so stays silent for a
// first index into a populated one. Where the skip line does fire, it carries
// the same two fields.
func TestShadowRefusalLogsSkipCause(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
	t.Setenv("GORTEX_SHADOW_MAX_BYTES", "1073741824")

	cases := []struct {
		name      string
		env       map[string]string
		derived   bool
		setup     func(*Indexer)
		reindex   bool
		wantCause string
		wantSkip  bool
	}{
		{name: "taken", wantCause: "none"},
		{
			name:      "over_file_count",
			env:       map[string]string{"GORTEX_SHADOW_MAX_FILES": "0"},
			wantCause: "over_file_count",
			wantSkip:  true,
		},
		{
			name:      "over_byte_budget",
			env:       map[string]string{"GORTEX_SHADOW_MAX_BYTES": "16"},
			wantCause: "over_byte_budget",
			wantSkip:  true,
		},
		{
			name:      "derived_generation_unfiltered",
			derived:   true,
			wantCause: "derived_generation_unfiltered",
			wantSkip:  true,
		},
		{
			name: "shadow_budget_refused",
			setup: func(idx *Indexer) {
				idx.shadowAdmission = newShadowAdmissionBudget(0, 1)
			},
			wantCause: "shadow_budget_refused",
			wantSkip:  true,
		},
		{name: "not_first_index", reindex: true, wantCause: "not_first_index"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			store := builderOpenStore(t, "skip-cause-"+tc.name)
			target := store
			if tc.derived {
				target = store.AtGeneration(41)
			}
			dir := writeShadowFixtureRepo(t, "Skip", 3)

			idx, logs := newShadowDecisionIndexer(t, target, "skiprepo", tc.setup)
			_, err := idx.IndexCtx(context.Background(), dir)
			require.NoError(t, err)
			if tc.reindex {
				_, err = idx.IndexCtx(context.Background(), dir)
				require.NoError(t, err)
			}

			decision := lastLogFields(t, logs, shadowDecisionMessage)
			require.Equal(t, tc.wantCause, decision["skip_cause"],
				"decision line must name the refusing gate: %#v", decision)
			require.Equal(t, tc.derived, decision["derived_generation"],
				"decision line must say whether the pass targets a derived generation: %#v", decision)
			require.Equal(t, tc.wantCause == "none", decision["shadow_taken"],
				"skip_cause and shadow_taken must agree: %#v", decision)

			skips := logs.FilterMessage(shadowSkipMessage).All()
			if !tc.wantSkip {
				require.Empty(t, skips, "no skip line when the shadow was taken or the store was not empty")
				return
			}
			require.Len(t, skips, 1, "an empty-store refusal logs the bounded-RAM skip line once")
			skip := skips[0].ContextMap()
			require.Equal(t, tc.wantCause, skip["skip_cause"], "skip line: %#v", skip)
			require.Equal(t, tc.derived, skip["derived_generation"], "skip line: %#v", skip)
		})
	}
}

// TestSmallFirstIndexPopulatedStoreTakesShadow characterizes today's route for
// the plain case behind the small-first-index report: a few-file repository
// indexed for the first time into a store that already holds another
// repository is shadow-eligible and takes the in-memory shadow. The sibling's
// rows survive the drain, and the new repository's rows land.
func TestSmallFirstIndexPopulatedStoreTakesShadow(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
	t.Setenv("GORTEX_SHADOW_MAX_BYTES", "1073741824")

	store := builderOpenStore(t, "populated-small-first-index")
	indexForShadowDecision(t, store, "bigrepo", writeShadowFixtureRepo(t, "Big", 40))
	siblingNodes := store.NodeCount()
	require.Positive(t, siblingNodes, "the sibling repository must populate the store")

	logs := indexForShadowDecision(t, store, "smallrepo", writeShadowFixtureRepo(t, "Small", 4))
	decision := lastLogFields(t, logs, shadowDecisionMessage)
	require.Equal(t, true, decision["first_index"], "decision: %#v", decision)
	require.Equal(t, true, decision["below_shadow_max"], "decision: %#v", decision)
	require.Equal(t, true, decision["below_shadow_bytes"], "decision: %#v", decision)
	require.Equal(t, true, decision["shadow_taken"],
		"a small first index into a populated store takes the shadow: %#v", decision)
	require.Empty(t, logs.FilterMessage(shadowSkipMessage).All(), "no bounded-RAM skip on the shadow route")

	var bigSeen, smallSeen bool
	for _, n := range store.AllNodes() {
		switch {
		case strings.Contains(n.ID, "BigFunc"):
			bigSeen = true
		case strings.Contains(n.ID, "SmallFunc"):
			smallSeen = true
		}
	}
	require.True(t, bigSeen, "the sibling repository's rows survive the shadow drain")
	require.True(t, smallSeen, "the small repository's rows land")
	require.Greater(t, store.NodeCount(), siblingNodes, "the small repository adds rows")
}
