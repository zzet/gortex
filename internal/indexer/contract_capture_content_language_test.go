//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

const (
	contentHeader     = "fixture/shape.h"
	contentHeaderText = "class Shape {\npublic:\n  int area();\n};\n"
)

// newContentLanguageFixture is the route/constant fixture with a header of
// C++. Its name alone says C.
func newContentLanguageFixture(t *testing.T) (*contractJobFixture, map[string]string) {
	t.Helper()
	registry := newTestRegistry()
	registry.Register(languages.NewCExtractor())
	registry.Register(languages.NewCppExtractor())
	named, ok := registry.DetectLanguage(contentHeader)
	require.True(t, ok)
	require.Equal(t, "c", named)
	files := map[string]string{"routes.go": jobRoutes, "consts.go": jobConsts, "helper.go": jobHelper, "shape.h": contentHeaderText}
	return newContractJobFixtureWithRegistry(t, files, registry), files
}

// saveContentHeader saves the header in the main checkout and returns its
// receipt, which names the language of the content.
func saveContentHeader(t *testing.T, f *contractJobFixture) (*graph.ContractBoundaryReceipt, *contractBoundaryReceipt) {
	t.Helper()
	f.save("shape.h", contentHeaderText+"int sides();\n")
	row, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", contentHeader)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.True(t, row.Accepted)
	receipt, known, err := contractCorePriorReceipt(row, true)
	require.NoError(t, err)
	require.True(t, known)
	require.Equal(t, "cpp", receipt.Language)
	return row, receipt
}

func TestContractCaptureTakesTheLanguageOfAnAmbiguousFileFromItsReceipt(t *testing.T) {
	f, _ := newContentLanguageFixture(t)
	_, receipt := saveContentHeader(t, f)
	var captured ContractFollowupFile
	f.adjust = func(snapshot *ContractFollowupSnapshot) {
		for _, file := range snapshot.Files {
			if file.Path == contentHeader {
				captured = file
			}
		}
	}
	report, err := f.job(nil, nil)
	require.NoError(t, err)
	require.True(t, report.Published)
	require.Equal(t, "cpp", captured.Language)
	require.Equal(t, receipt.Policy, captured.Policy)
	require.NotEmpty(t, f.contracts())
}

// The first capture of a worktree is accepted, so its scheduler has nothing
// to try again, whichever checkout wrote the header's receipt.
func TestContractLinkedCaptureTakesTheLanguageOfAnAmbiguousFileFromItsReceipt(t *testing.T) {
	for name, changed := range map[string]string{"main checkout": "consts.go", "worktree": "shape.h"} {
		t.Run("receipt of the "+name, func(t *testing.T) {
			f, files := newContentLanguageFixture(t)
			if changed != "shape.h" {
				saveContentHeader(t, f)
			}
			files["shape.h"] = contentHeaderText + "int sides();\n"
			w := newContractLinkedWorktree(t, f, files, changed)
			view := w.view(t)
			report, err := w.job(t, view, nil)
			require.NoError(t, err)
			require.True(t, report.Published)
			require.NotEmpty(t, w.contracts(t, view))
		})
	}
}

// The receipt of a file with too many declarations names no language.
func TestContractCaptureTakesTheLanguageOfALargeAmbiguousFileFromItsNode(t *testing.T) {
	f, _ := newContentLanguageFixture(t)
	var text strings.Builder
	text.WriteString(contentHeaderText)
	for i := range contractCoreReceiptKeyLimit / 4 {
		fmt.Fprintf(&text, "inline int side%d() { return %d; }\n", i, i)
	}
	f.save("shape.h", text.String())
	row, _, err := f.store.ContractBoundaryReceiptContext(t.Context(), "fixture", "", contentHeader)
	require.NoError(t, err)
	_, large := contractReceiptOverflowPolicy(row)
	require.True(t, large)
	report, err := f.job(nil, nil)
	require.NoError(t, err)
	require.True(t, report.Published)
	require.NotEmpty(t, f.contracts())
}

// The receipt's language counts only with this release's policy for it.
func TestContractCaptureRefusesAnAmbiguousFileWithAnEarlierPolicy(t *testing.T) {
	f, _ := newContentLanguageFixture(t)
	row, receipt := saveContentHeader(t, f)
	receipt.Policy = contractInputHash([]byte("an earlier release"))
	payload, err := json.Marshal(receipt)
	require.NoError(t, err)
	row.Payload, row.Fingerprint, row.Accepted, row.Previous = payload, contractInputHash(payload), false, nil
	rows := []graph.ContractBoundaryReceipt{*row}
	require.NoError(t, f.store.SetContractBoundaryReceiptsContext(t.Context(), rows))
	require.NoError(t, f.store.AcceptContractBoundaryReceiptsContext(t.Context(), rows))
	inputs, err := f.options.Materializer.CaptureContractInputs(t.Context(), nil, "fixture", "")
	require.NoError(t, err)
	snapshot, _, err := NewContractFollowupCapture(f.options)(t.Context(), nil, inputs, "fixture", "")
	if err == nil {
		snapshot.Release()
	}
	require.ErrorIs(t, err, graph.ErrContractProjectionStale)
}
