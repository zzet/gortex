package indexer

import (
	"context"
	"fmt"
	"testing"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

func dedicatedRuntimeFixture(t testing.TB) (*dedicatedBaseRuntime, *dedicatedBasePublisher, dedicatedBaseObservation, dedicatedBuilderFixtureRequest) {
	t.Helper()
	builder, request, _ := privateDedicatedBuilderFixture(t)
	runtime := &dedicatedBaseRuntime{store: builder.Store}
	publisher, err := runtime.install(context.Background(), store_sqlite.AcquireDedicatedBaseAuthorityRequest{
		GraphID: request.Identity.GraphID, Token: "runtime-authority-one",
		Owner: store_sqlite.DedicatedBaseOwner{CheckoutID: request.Identity.CheckoutID, Incarnation: "private-incarnation"},
	})
	if err != nil {
		t.Fatal(err)
	}
	observation := dedicatedBaseObservation{
		Identity: store_sqlite.DedicatedBaseIdentity{TreeOID: request.Identity.TreeOID, ConfigHash: request.Identity.ConfigHash,
			ExtractorVersions: request.Identity.ExtractorVersions, ResolverVersion: request.Identity.ResolverVersion},
		RootPath: request.RootPath, WorkspaceID: request.WorkspaceID, ProjectID: request.ProjectID,
		ProvenanceCommitOID: request.Identity.ProvenanceCommitOID, CreatedAt: 1, Builder: *builder,
	}
	return runtime, publisher, observation, request
}

func dedicatedRuntimeObserver(runtime *dedicatedBaseRuntime, publisher *dedicatedBasePublisher, observation dedicatedBaseObservation) func(context.Context) (dedicatedBaseObservation, error) {
	return func(ctx context.Context) (dedicatedBaseObservation, error) {
		graph, found, err := runtime.store.Catalog().GetDedicatedGraph(ctx, publisher.authority.GraphID)
		if err != nil {
			return dedicatedBaseObservation{}, err
		}
		if !found {
			return dedicatedBaseObservation{}, fmt.Errorf("fixture graph absent")
		}
		observation.ExpectedActiveGenerationID = graph.ActiveGenerationID
		return observation, nil
	}
}
