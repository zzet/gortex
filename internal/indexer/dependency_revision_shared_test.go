package indexer

import (
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graphview"
)

// dependencyRevisionCohort is the shared fixture: a two-repository cohort with
// one cross-repository input, one ownership fact, a named configuration section
// per non-index domain, a producer policy and a capability set.
func dependencyRevisionCohort() DependencyRevisionInputs {
	return DependencyRevisionInputs{
		Target:         DependencyRevisionTarget{RepoPrefix: "alpha", WorkspaceID: "ws", ProjectID: "pj"},
		RosterComplete: true,
		Repositories: []DependencyRevisionRepository{
			{RepoPrefix: "alpha", Kind: DependencyRevisionRepositoryDedicated,
				GraphID: "g-a", CheckoutID: "co-a", Incarnation: "inc-a", SourceIdentity: "src-a"},
			{RepoPrefix: "beta", Kind: DependencyRevisionRepositoryRaw,
				Incarnation: "inc-b", RootIdentity: "root-b", SourceIdentity: "src-b"},
		},
		OwnershipComplete: true,
		Ownership: []DependencyRevisionOwnership{
			{RepoPrefix: "alpha", Language: "go", Scope: "internal/x", Owner: "example.com/alpha"},
			{RepoPrefix: "beta", Language: "go", Scope: "", Owner: "example.com/beta"},
		},
		Config: config.IndexConfig{},
		ConfigSections: []DependencyRevisionConfigSection{
			{Name: DependencyRevisionConfigLSP, Digest: "lsp-digest"},
			{Name: DependencyRevisionConfigArtifacts, Digest: "art-digest"},
			{Name: DependencyRevisionConfigWorkspace, Digest: "workspace-digest"},
			{Name: DependencyRevisionConfigProject, Digest: "project-digest"},
			{Name: DependencyRevisionConfigSemantic, Digest: "semantic-digest"},
		},
		Producers: []DependencyRevisionProducer{
			{Producer: string(graphview.CapSearchText), State: "unavailable", Reason: "no working copy"},
			{Producer: string(graphview.CapSyntaxGraph), State: "complete"},
		},
		Capabilities: []string{
			string(graphview.CapSearchText),
			string(graphview.CapSyntaxGraph),
		},
		ExtractorVersions: `{"go":3}`,
	}
}
