//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

const (
	certificateGo        = "package sample\nfunc Kept() {}\nfunc Dropped() {}\n"
	certificateGoRenamed = "package sample\nfunc Kept() {}\nfunc Renamed() {}\n"
	certificateGoLater   = "package sample\nfunc Kept() {}\nfunc Renamed() { Kept() }\n"
	certificateApp       = "import { helper } from '@lib'\nexport function run(): number { return helper(); }\n"
	certificateToOne     = `{"compilerOptions":{"baseUrl":".","paths":{"@lib":["one.ts"]}}}`
	certificateToTwo     = `{"compilerOptions":{"baseUrl":".","paths":{"@lib":["two.ts"]}}}`
)

// certificateFixture is a Go repository that also holds TypeScript files. Its
// store certifies the inputs that the TypeScript files were bound with.
type certificateFixture struct {
	*catchupCarryFixture
	certified string
}

func newCertificateFixture(t *testing.T, files map[string]string) *certificateFixture {
	t.Helper()
	registry := parser.NewRegistry()
	registry.Register(languages.NewGoExtractor())
	registry.Register(languages.NewTypeScriptExtractor())
	f := &certificateFixture{catchupCarryFixture: newCatchupCarryFixtureFor(t, registry, files)}
	f.certified = f.certificate(t)
	require.NotEmpty(t, f.certified)
	return f
}

func newAliasedCertificateFixture(t *testing.T) *certificateFixture {
	t.Helper()
	f := newCertificateFixture(t, map[string]string{
		"main.go":       certificateGo,
		"tsconfig.json": certificateToOne,
		"one.ts":        "export function helper(): number { return 1; }\n",
		"two.ts":        "export function helper(): number { return 2; }\n",
		"app.ts":        certificateApp,
		"early.ts":      "import { late } from './late'\nexport function start(): number { return late(); }\n",
	})
	require.Equal(t, "repo/one.ts::helper", callTargetForName(t, f.store, "repo/app.ts", "run"))
	return f
}

func (f *certificateFixture) certificate(t *testing.T) string {
	t.Helper()
	digest, err := f.store.TSAliasDigest("repo")
	require.NoError(t, err)
	return digest
}

// saveNow lands content together with its relations and reports how many files
// the save read.
func (f *certificateFixture) saveNow(t *testing.T, name, content string) int {
	t.Helper()
	path := filepath.Join(f.root, name)
	advanceMtimeWrite(t, path, content)
	result, err := f.mi.incrementalReindexRepoRawMode("repo", []string{path}, f.watcher.pointRelationsMode(path, 0, nil))
	require.NoError(t, err)
	require.False(t, result.catchupParked)
	return result.StaleFileCount
}

// A save that removes a name clears the certificate only when its relations
// run. If they ran in a later hold, the certificate stayed cleared, and the
// next save of any file read every TypeScript file of the repository again.
func TestParkedCatchupKeepsResolutionCertificate(t *testing.T) {
	f := newCertificateFixture(t, map[string]string{
		"main.go": certificateGo,
		"app.ts":  "export function run(): number { return 1; }\n",
	})
	f.park(t, "main.go", certificateGoRenamed)
	require.True(t, f.idx.finishParkedCatchup())
	require.Equal(t, f.certified, f.certificate(t))
	require.Equal(t, 1, f.saveNow(t, "main.go", certificateGoLater), "the next save read files that nobody changed")
	require.Equal(t, f.certified, f.certificate(t))
}

// What another pass settled while a catch-up was parked stays as it is: the
// catch-up knows neither that pass's inputs nor the files it still owes.
func TestParkedCatchupLeavesSettledResolutionAlone(t *testing.T) {
	park := func(t *testing.T) *certificateFixture {
		f := newAliasedCertificateFixture(t)
		f.park(t, "app.ts", certificateApp+"export function more(): number { return 1; }\n")
		require.Empty(t, f.certificate(t))
		require.True(t, f.idx.resolutionRetry.parked)
		return f
	}
	// No mutation passes a parked catch-up today without finishing it or taking
	// it along, so the test makes the other pass's last call itself.
	t.Run("a newer certificate", func(t *testing.T) {
		f := park(t)
		advanceMtimeWrite(t, filepath.Join(f.root, "tsconfig.json"), certificateToTwo)
		newer, err := discoverResolutionInputs(f.root, nil)
		require.NoError(t, err)
		require.NotEqual(t, f.certified, newer.digest)
		require.NoError(t, f.idx.finishResolutionPass(resolutionCompletion{inputs: newer, success: true}))

		require.True(t, f.idx.finishParkedCatchup())
		require.Equal(t, newer.digest, f.certificate(t), "the catch-up certified its older inputs")
	})
	t.Run("files to read again", func(t *testing.T) {
		f := park(t)
		require.ErrorIs(t, f.idx.finishResolutionPass(resolutionCompletion{dropped: []string{"repo/one.ts"}, returnRefusal: true}),
			resolver.ErrReindexWriteRefused)

		require.True(t, f.idx.finishParkedCatchup())
		require.Empty(t, f.certificate(t))
		require.Equal(t, 2, f.saveNow(t, "main.go", certificateGoLater), "the refused file was not read again")
		require.Equal(t, f.certified, f.certificate(t))
	})
}

// A catch-up certifies the inputs it resolved with, not the ones the checkout
// holds by then. Whatever changed while it was parked is still read.
func TestInputsChangedWhileParkedAreRead(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *certificateFixture){
		"the catch-up finishes first": func(t *testing.T, f *certificateFixture) {
			advanceMtimeWrite(t, filepath.Join(f.root, "tsconfig.json"), certificateToTwo)
			require.True(t, f.idx.finishParkedCatchup())
			require.Equal(t, f.certified, f.certificate(t), "the catch-up certified inputs that nobody resolved with")
			require.Equal(t, "repo/one.ts::helper", callTargetForName(t, f.store, "repo/app.ts", "run"))
			f.saveNow(t, "main.go", certificateGoRenamed+"// a comment\n")
		},
		"the save of the change takes it along": func(t *testing.T, f *certificateFixture) {
			f.saveNow(t, "tsconfig.json", certificateToTwo)
			require.False(t, f.idx.catchup.parked())
		},
	} {
		t.Run("a path, "+name, func(t *testing.T) {
			f := newAliasedCertificateFixture(t)
			f.park(t, "main.go", certificateGoRenamed)
			change(t, f)
			require.Equal(t, "repo/two.ts::helper", callTargetForName(t, f.store, "repo/app.ts", "run"))
			changed := f.certificate(t)
			require.NotEmpty(t, changed)
			require.NotEqual(t, f.certified, changed)
			require.Equal(t, 1, f.saveNow(t, "main.go", certificateGoLater), "the change was read twice")
		})
	}
	t.Run("a new file", func(t *testing.T) {
		f := newAliasedCertificateFixture(t)
		f.park(t, "main.go", certificateGoRenamed)
		f.saveNow(t, "late.ts", "export function late(): number { return 3; }\n")
		require.Equal(t, "repo/late.ts::late", callTargetForName(t, f.store, "repo/early.ts", "start"))
		require.Equal(t, f.certified, f.certificate(t))
		require.Equal(t, 1, f.saveNow(t, "main.go", certificateGoLater), "the next save read files that nobody changed")
	})
}
