package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
)

// TestReconcileCheckoutsReportsPrefixMismatch covers the reconcile surface for
// a family whose primary graph the catalog binds under one prefix while the
// live registry serves the same root under another. The reconcile itself
// cannot clear that, so it has to say so: the cause rides on the primary
// owner's per-checkout detail, which every front door already prints.
//
// The family is reconciled by the root, which is the command the blocker
// text names: the whole-daemon sweep finds families through their live
// prefixes, so a family reachable only under its stale prefix is not in it.
func TestReconcileCheckoutsReportsPrefixMismatch(t *testing.T) {
	f := newCheckoutAdminFixture(t)
	ctx := context.Background()
	family := f.families(t, map[string]any{}).Families[0]

	graphs, err := f.catalog.ListDedicatedGraphs(ctx, family.FamilyID)
	require.NoError(t, err)
	var owner string
	for _, graph := range graphs {
		if graph.IsPrimaryBase {
			owner = graph.OwnerCheckoutID
		}
	}
	require.NotEmpty(t, owner, "the family has no primary to bind")

	// The daemon re-tracks the same root under another key; the catalog
	// binding stays where it was.
	f.mi.UntrackRepo(f.prefix)
	_, err = f.mi.TrackRepo(config.RepoEntry{Path: f.main, Name: "main-repo-live"})
	require.NoError(t, err)
	var live string
	for prefix, meta := range f.mi.AllMetadata() {
		if meta != nil && pathkey.SamePathIdentity(pathkey.CanonicalPath(meta.RootPath), pathkey.CanonicalPath(f.main)) {
			live = prefix
		}
	}
	require.NotEmpty(t, live, "the main checkout has no live index")
	require.NotEqual(t, f.prefix, live, "the live key must differ from the catalog prefix")

	var payload struct {
		Families []struct {
			FamilyID  string `json:"family_id"`
			Checkouts []struct {
				CheckoutID string `json:"checkout_id"`
				Detail     string `json:"detail"`
			} `json:"checkouts"`
		} `json:"families"`
	}
	require.NoError(t, json.Unmarshal(
		callAdminTool(t, f.srv.handleReconcileCheckouts, map[string]any{"family": f.main}), &payload))
	require.Len(t, payload.Families, 1, "reconciling by the root reaches the family")
	var detail string
	for _, reported := range payload.Families {
		if reported.FamilyID != family.FamilyID {
			continue
		}
		for _, checkout := range reported.Checkouts {
			if checkout.CheckoutID == owner {
				detail = checkout.Detail
			}
		}
	}
	assert.Contains(t, detail, "prefix mismatch")
	// The live key may extend the catalog prefix, so each is matched in its
	// own position rather than as a bare substring.
	assert.Contains(t, detail, "bound to corpus "+f.prefix+" but", "the stale catalog prefix is named")
	assert.Contains(t, detail, "is registered as "+live, "the live prefix is named")
	assert.NotRegexp(t, `\byet\b`, detail)
	assert.NotRegexp(t, `(?i)\bforget\b`, detail)
}
