package graphview

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// TestSemanticCompletenessFollowsTheOrdinaryRule pins that graph.semantic
// composes like every other capability: a layer's silence reads as complete,
// and a layer that declares it incomplete makes the view incomplete. Every
// generation the builders write declares it (complete only when the type
// checker's rows cover its Go files), and a base an older binary built is
// re-parsed at upgrade because the capability joined the vocabulary, so no
// silent generation is left to read as holding rows it lacks.
func TestSemanticCompletenessFollowsTheOrdinaryRule(t *testing.T) {
	semantic := func(state store_sqlite.ProducerState) store_sqlite.ProducerCompleteness {
		return store_sqlite.ProducerCompleteness{Producer: string(CapSemantic), State: state, Reason: "test"}
	}
	complete := semantic(store_sqlite.ProducerStateComplete)
	incomplete := semantic(store_sqlite.ProducerStateIncomplete)
	cases := []struct {
		name          string
		commit, dirty []store_sqlite.ProducerCompleteness
		want          CapabilityState
	}{
		{"no layer declares it", nil, nil, StateComplete},
		{"both declare it complete", []store_sqlite.ProducerCompleteness{complete}, []store_sqlite.ProducerCompleteness{complete}, StateComplete},
		{"the base declares it incomplete", []store_sqlite.ProducerCompleteness{incomplete}, []store_sqlite.ProducerCompleteness{complete}, StateIncomplete},
		{"the dirty layer declares it incomplete", []store_sqlite.ProducerCompleteness{complete}, []store_sqlite.ProducerCompleteness{incomplete}, StateIncomplete},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openStackStore(t, "semantic-completeness")
			seedStackControlPlane(t, store)
			commit := writeProducerGeneration(t, store, "commit", stackCommitLayerID, 0, 1000, tc.commit...)
			dirty := writeProducerGeneration(t, store, "dirty", stackDirtyLayerID, commit, 3000, tc.dirty...)
			routeStack(t, store, commit, dirty, store_sqlite.RouteActive)

			view, err := newTestMaterializer(store).MaterializeCheckout(context.Background(), testCheckoutID)
			if err != nil {
				t.Fatalf("MaterializeCheckout: %v", err)
			}
			defer view.Close()
			if got := view.Completeness.State(CapSemantic); got != tc.want {
				t.Fatalf("%s = %q, want %q", CapSemantic, got, tc.want)
			}
		})
	}
	t.Run("a ref view over a generation that declares it incomplete", func(t *testing.T) {
		store := openStackStore(t, "semantic-refview")
		seedStackControlPlane(t, store)
		generation := writeProducerGeneration(t, store, "commit", stackCommitLayerID, 0, 1000, incomplete)
		view, err := newTestMaterializer(store).MaterializeRefView(context.Background(), testGraphID, generation)
		if err != nil {
			t.Fatalf("MaterializeRefView: %v", err)
		}
		defer view.Close()
		if got := view.Completeness.State(CapSemantic); got != StateIncomplete {
			t.Fatalf("%s = %q, want %q", CapSemantic, got, StateIncomplete)
		}
	})
}

// TestSemanticCompletenessAfterALaterPass pins which incomplete layers stop
// counting once complete layers above cover their files: one owed to the
// follow-up, and one whose Go pass failed. Any other reason lasts.
func TestSemanticCompletenessAfterALaterPass(t *testing.T) {
	type layer struct {
		reason string // empty: complete
		files  []string
	}
	both := []string{stackEditFile, stackKeepFile}
	for _, tc := range []struct {
		name   string
		layers []layer
		want   CapabilityState
	}{
		{"failed, nothing above", []layer{{ReasonGoTypecheckFailed, both}}, StateIncomplete},
		{"failed, one file checked again", []layer{{ReasonGoTypecheckFailed, both}, {"", both[:1]}}, StateIncomplete},
		{"failed, both files checked again", []layer{{ReasonGoTypecheckFailed, both}, {"", both[:1]}, {"", both[1:]}}, StateComplete},
		{"failed again above", []layer{{ReasonGoTypecheckFailed, both}, {ReasonGoTypecheckFailed, both}}, StateIncomplete},
		{"failed above the pass", []layer{{"", both}, {ReasonGoTypecheckFailed, both}}, StateIncomplete},
		{"owed, then failed, then checked", []layer{{ReasonDeferredToFollowup, both}, {ReasonGoTypecheckFailed, both}, {"", both}}, StateComplete},
		{"another reason", []layer{{"the build ran no type checker's stage", both}, {"", both}}, StateIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openStackStore(t, "semantic-later-pass")
			ctx := context.Background()
			var base int64
			var handles []*store_sqlite.Store
			for _, l := range tc.layers {
				id, handle, err := store.BeginPayloadGeneration(ctx, store_sqlite.PayloadGenerationRequest{
					OwnerKind: "dedicated_graph", GraphID: testGraphID, LayerID: stackDirtyLayerID,
					CheckoutID: testCheckoutID, GenerationKind: "dirty", BaseGenerationID: base,
					TreeOID: "later-pass", CreatedAt: 1000,
				})
				if err != nil {
					t.Fatal(err)
				}
				var masks []store_sqlite.FileMask
				for _, file := range l.files {
					handle.AddNode(stackFileNode(file, 1))
					masks = append(masks, store_sqlite.FileMask{RepoPrefix: stackRepo, FilePath: file, Mode: store_sqlite.OwnershipReplace})
				}
				if err := handle.SetFileMasks(masks); err != nil {
					t.Fatal(err)
				}
				row := store_sqlite.ProducerCompleteness{Producer: string(CapSemantic), State: store_sqlite.ProducerStateComplete, Reason: l.reason}
				if l.reason != "" {
					row.State = store_sqlite.ProducerStateIncomplete
				}
				if err := handle.SetProducerState(row); err != nil {
					t.Fatal(err)
				}
				if err := store.PublishPayloadGeneration(ctx, id, 1001); err != nil {
					t.Fatal(err)
				}
				base = id
				handles = append(handles, store.AtGeneration(id))
			}
			got, err := newTestMaterializer(store).completeness(handles)
			if err != nil {
				t.Fatal(err)
			}
			if got.State(CapSemantic) != tc.want {
				t.Fatalf("%s = %q, want %q", CapSemantic, got.State(CapSemantic), tc.want)
			}
		})
	}
}
