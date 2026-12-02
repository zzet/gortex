package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"go.uber.org/zap"
)

func TestContractHandlerPostpassKeepsUnownedStubRegistration(t *testing.T) {
	for _, projected := range []bool{false, true} {
		for _, foreign := range []bool{false, true} {
			t.Run(map[bool]string{false: "full", true: "projected"}[projected]+map[bool]string{false: "_stub", true: "_foreign"}[foreign], func(t *testing.T) {
				root := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(root, "handlers.go"), []byte("package fixture\nfunc handle() {}\n"), 0600))
				base := graph.New()
				handler := &graph.Node{ID: "repo/handlers.go::handle", Name: "handle", Kind: graph.KindFunction, FilePath: "repo/handlers.go", RepoPrefix: "repo", StartLine: 2, EndLine: 2, Language: "go"}
				stub := &graph.Node{ID: graph.StubID("repo", graph.StubKindStdlib, "net/http::HandlerFunc"), Name: "HandlerFunc", Kind: graph.KindFunction, RepoPrefix: "repo", Language: "go"}
				if foreign {
					stub.ID = "outside/handler.go::HandlerFunc"
					stub.FilePath = "outside/handler.go"
					stub.RepoPrefix = "outside"
				}
				base.AddBatch([]*graph.Node{handler, stub}, nil)
				idx := &Indexer{graph: base, rootPath: root, repoPrefix: "repo", logger: zap.NewNop()}
				if projected {
					idx.contractHandlerCandidates = func([]string) (map[string][]*graph.Node, bool) {
						return map[string][]*graph.Node{"handle": {contractHandlerDeclaration(handler)}, "HandlerFunc": {contractHandlerDeclaration(stub)}}, true
					}
				}
				reg := contracts.NewRegistry()
				reg.Add(contracts.Contract{ID: "http::source", Type: contracts.ContractHTTP, Role: contracts.RoleProvider, FilePath: "repo/routes.go", Line: 9, RepoPrefix: "repo", Meta: map[string]any{"handler_ident": "handle"}})
				reg.Add(contracts.Contract{ID: "http::stub", Type: contracts.ContractHTTP, Role: contracts.RoleProvider, FilePath: "repo/routes.go", Line: 10, RepoPrefix: "repo", Meta: map[string]any{"handler_ident": "HandlerFunc"}})
				idx.resolveProviderHandlers(reg)
				require.NoError(t, idx.contractInputError(), "no empty or foreign file may enter the accepted source census")
				require.Equal(t, handler.ID, reg.ByID("http::source")[0].SymbolID)
				require.Equal(t, "repo/routes.go", reg.ByID("http::stub")[0].FilePath)
				require.Equal(t, 10, reg.ByID("http::stub")[0].Line)
				require.Empty(t, reg.ByID("http::stub")[0].SymbolID)
				require.NotContains(t, reg.ByID("http::stub")[0].Meta, "handler_ident")
			})
		}
	}
}
