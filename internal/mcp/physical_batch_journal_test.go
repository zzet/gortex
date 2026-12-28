//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/platform"
)

func TestPhysicalBatchJournalCodec(t *testing.T) {
	t.Setenv(batchTransactionDirEnv, t.TempDir())
	f := newRealCheckoutMutationFixture(t)
	ctx := t.Context()
	checkout, found, err := f.store.Catalog().GetCheckout(ctx, f.checkoutID)
	require.NoError(t, err)
	require.True(t, found)
	lease, err := f.srv.lifecycle.BeginCheckoutPhysicalBatch(ctx, f.checkoutID, f.worktree, checkout.Incarnation)
	require.NoError(t, err)
	defer lease.Close()
	proof, ok := lease.PhysicalBatchAuthority()
	require.True(t, ok)
	generation, _, _, _ := lease.BatchAuthority()
	path := filepath.Join(proof.Root, "edit.go")
	before, info, id, err := readPhysicalBatchFile(path)
	require.NoError(t, err)
	mode := info.Mode().Perm()
	after := []byte("package repo\n")
	stage := func(data []byte) physicalBatchStage {
		value, err := stagePhysicalBatchFile(path, id.Parent, data, mode)
		require.NoError(t, err)
		t.Cleanup(func() { _ = cleanupPhysicalBatchStage(path, id.Parent, value, digestBatchBytes(data), mode) })
		return value
	}
	forward, restore := stage(after), stage(before)
	const transaction = "codec-physical"
	receipt := batchTransactionReceipt{
		Version: batchTransactionVersion, TransactionID: transaction, Fingerprint: batchEditFingerprint([]batchEditItem{{Op: "edit_file", Path: path, OldString: string(before), NewString: string(after)}}),
		CheckoutID: proof.CheckoutID, Incarnation: proof.Incarnation, CheckoutRoot: proof.Root, RootIdentity: proof.RootIdentity, CheckoutGeneration: generation,
		HeadRef: proof.HeadRef, HeadCommit: proof.HeadCommit, HeadTree: proof.HeadTree,
		Status: "prepared", DiskStatus: "unknown", GraphStatus: "not_started",
		Results: []batchEditResult{{Op: "edit_file", FilePath: "edit.go", Status: "validated"}},
		Files:   []batchTransactionFile{{Path: path, RelativePath: "edit.go", Mode: mode, Backup: "before-0000.bin", BeforeSHA256: digestBatchBytes(before), AfterSHA256: digestBatchBytes(after)}},
	}
	journal := physicalBatchJournal{Phase: physicalAuthorized, Proof: proof, Entries: []physicalBatchEntry{{Original: id, Forward: forward}}}
	require.NoError(t, f.srv.persistBatchJournal(receipt, &journal))
	got, authority, found, err := readBatchJournal(transaction)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, receipt, got)
	require.Equal(t, &journal, authority)
	payload, err := platform.ReadFile(batchManifestPath(transaction))
	require.NoError(t, err)
	var legacy batchTransactionReceipt
	require.NoError(t, json.Unmarshal(payload, &legacy))
	require.NotEqual(t, batchTransactionVersion, legacy.Version, "a generation-bearing physical journal must not pass a legacy reader")
	public, err := json.Marshal(f.srv.batchAcknowledgementResponse(got))
	require.NoError(t, err)
	require.Contains(t, string(public), `"version":1`)
	require.NotContains(t, string(public), forward.Identity)
	require.NotContains(t, string(public), forward.Name)
	require.NotContains(t, string(public), `"proof"`)

	for _, tc := range []struct {
		name   string
		damage func(*physicalBatchEnvelope)
	}{
		{"wrong transaction", func(m *physicalBatchEnvelope) { m.Receipt.TransactionID = "other" }},
		{"legacy downgrade", func(m *physicalBatchEnvelope) { m.Version = 1 }},
		{"unsupported version", func(m *physicalBatchEnvelope) { m.Version = 3 }},
		{"wrong receipt version", func(m *physicalBatchEnvelope) { m.Receipt.Version = 2 }},
		{"wrong authority", func(m *physicalBatchEnvelope) { m.Authority = "routed" }},
		{"unknown phase", func(m *physicalBatchEnvelope) { m.Phase = "committing" }},
		{"preauthorized stage", func(m *physicalBatchEnvelope) { m.Phase = physicalPrepared }},
		{"prepared commit", func(m *physicalBatchEnvelope) {
			m.Phase = physicalPrepared
			m.Entries[0].Forward = physicalBatchStage{}
			m.Receipt.Status = "committed"
			m.Receipt.DiskStatus = "committed"
			m.Receipt.GraphStatus = "pending"
		}},
		{"rollback commit", func(m *physicalBatchEnvelope) {
			m.Phase = physicalRollingBack
			m.Installed = 1
			m.Entries[0].Restore = restore
			m.Receipt.Status = "committed"
			m.Receipt.DiskStatus = "committed"
			m.Receipt.GraphStatus = "pending"
		}},
		{"reservation reuses installed stage", func(m *physicalBatchEnvelope) { m.Reservations = []physicalBatchStage{forward} }},
		{"reservation escape", func(m *physicalBatchEnvelope) { m.Reservations = []physicalBatchStage{{Name: "../file"}} }},
		{"reservation overflow", func(m *physicalBatchEnvelope) { m.Reservations = []physicalBatchStage{restore, restore} }},
		{"reservation during rollback", func(m *physicalBatchEnvelope) {
			m.Phase, m.Installed = physicalRollingBack, 1
			m.Entries[0].Restore = restore
			m.Reservations = []physicalBatchStage{{Name: newPhysicalStageName()}}
		}},
		{"missing prefix", func(m *physicalBatchEnvelope) { m.Phase = physicalRollingBack }},
		{"prefix overflow", func(m *physicalBatchEnvelope) { m.Phase = physicalRollingBack; m.Installed = 2 }},
		{"missing restore evidence", func(m *physicalBatchEnvelope) { m.Phase = physicalRollingBack; m.Installed = 1 }},
		{"restoring a forward object", func(m *physicalBatchEnvelope) {
			m.Phase = physicalRollingBack
			m.Installed = 1
			m.Entries[0].Restore = forward
		}},
		{"unbound proof", func(m *physicalBatchEnvelope) { m.Receipt.HeadTree = "other" }},
		{"missing checkout proof", func(m *physicalBatchEnvelope) { m.Proof.Incarnation = ""; m.Receipt.Incarnation = "" }},
		{"bad fingerprint", func(m *physicalBatchEnvelope) { m.Receipt.Fingerprint = "garbage" }},
		{"empty", func(m *physicalBatchEnvelope) { m.Entries = nil; m.Receipt.Files = nil }},
		{"duplicate target", func(m *physicalBatchEnvelope) {
			m.Entries = append(m.Entries, m.Entries[0])
			m.Receipt.Files = append(m.Receipt.Files, m.Receipt.Files[0])
		}},
		{"missing parent", func(m *physicalBatchEnvelope) { m.Entries[0].Original.Parent = "" }},
		{"missing original", func(m *physicalBatchEnvelope) { m.Entries[0].Original.File = "" }},
		{"same identity", func(m *physicalBatchEnvelope) { m.Entries[0].Forward.Identity = id.File }},
		{"missing stage identity", func(m *physicalBatchEnvelope) { m.Entries[0].Forward.Identity = "" }},
		{"stage escape", func(m *physicalBatchEnvelope) { m.Entries[0].Forward.Name = filepath.Join("..", forward.Name) }},
		{"backup escape", func(m *physicalBatchEnvelope) { m.Receipt.Files[0].Backup = "../before-0000.bin" }},
		{"backup substitution", func(m *physicalBatchEnvelope) { m.Receipt.Files[0].Backup = "manifest.json" }},
		{"sibling", func(m *physicalBatchEnvelope) { m.Receipt.Files[0].Path = filepath.Join(f.primary, "edit.go") }},
		{"creation", func(m *physicalBatchEnvelope) { m.Receipt.Files[0].BeforeAbsent = true }},
		{"lifecycle", func(m *physicalBatchEnvelope) { m.Receipt.Results[0].Op = "delete_file" }},
		{"missing hash", func(m *physicalBatchEnvelope) { m.Receipt.Files[0].BeforeSHA256 = "" }},
		{"malformed hash", func(m *physicalBatchEnvelope) { m.Receipt.Files[0].AfterSHA256 = "xy" }},
		{"non-permission mode", func(m *physicalBatchEnvelope) { m.Receipt.Files[0].Mode = os.ModeSymlink }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m physicalBatchEnvelope
			require.NoError(t, json.Unmarshal(payload, &m))
			tc.damage(&m)
			encoded, err := json.Marshal(m)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(batchManifestPath(transaction), encoded, 0o600))
			_, _, _, err = readBatchJournal(transaction)
			require.Error(t, err)
		})
	}
}
