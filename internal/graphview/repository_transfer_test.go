package graphview

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBareOwnerTransferPreservesPinnedGenerationsAndIsolatesRebuild(t *testing.T) {
	m := NewLeaseManager()
	source := RepositoryOwner{GraphID: "graph", RepoPrefix: "repo", CheckoutID: "old", Incarnation: "old-inc"}
	target := RepositoryOwner{GraphID: "graph", RepoPrefix: "repo", CheckoutID: "next", Incarnation: "next-inc"}
	old, err := m.RegisterRepositoryOwnerHandle(source, nil)
	require.NoError(t, err)
	mutable, err := m.AcquireRepositoryRead(source)
	require.NoError(t, err)
	immutable := m.Acquire(41)
	defer immutable.Release()
	drain, err := m.CloseRepositoryRegistration(old)
	require.NoError(t, err)
	_, err = m.ReplaceDrainedOwner(drain, target, true, nil)
	require.ErrorIs(t, err, ErrRepositoryLeaseInUse)
	mutable.Release()
	refused := errors.New("publisher refused replacement")
	_, err = m.ReplaceDrainedOwner(drain, target, true, func() error { return refused })
	require.ErrorIs(t, err, refused)
	private, err := m.ReplaceDrainedOwner(drain, target, true, nil)
	require.NoError(t, err)
	_, err = m.AcquireRepositoryRead(target)
	require.ErrorIs(t, err, ErrRepositoryAdmissionClosed)
	_, err = m.AcquireBaseCorpusMutation(t.Context(), "repo", "root")
	require.ErrorIs(t, err, ErrRepositoryAdmissionClosed)
	_, err = m.AcquireRepositoryRosterForOwner(drain)
	require.ErrorIs(t, err, ErrRepositoryAdmissionClosed)
	_, err = m.AcquireBaseCorpusMutationForOwner(t.Context(), "repo", "root", drain)
	require.ErrorIs(t, err, ErrRepositoryAdmissionClosed)
	writer, err := m.AcquireBaseCorpusMutationForOwner(t.Context(), "repo", "root", private)
	require.NoError(t, err)
	require.NoError(t, writer.Complete("new-tree"))
	writer.Release()
	roster, err := m.AcquireRepositoryRosterForOwner(private)
	require.NoError(t, err)
	require.NoError(t, roster.ValidateCurrent())
	_, err = m.ReplaceDrainedOwner(private, target, false, nil)
	require.ErrorIs(t, err, ErrRepositoryLeaseInUse)
	roster.Release()
	_, err = m.ReplaceDrainedOwner(private, target, false, nil)
	require.NoError(t, err)
	pin := m.AcquireBaseCorpus("repo")
	defer pin.Release()
	require.True(t, pin.Witnessed())
	require.NoError(t, pin.ValidateCurrent())
	require.True(t, m.InUse(41))
	_, err = m.CloseRepositoryRegistration(old)
	require.ErrorIs(t, err, ErrRepositoryOwnerUnknown)
}
