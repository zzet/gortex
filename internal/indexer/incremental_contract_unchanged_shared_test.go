package indexer

import (
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

const constantRouteConsumer = "package fixture\nfunc setup(r Router) { r.GET(Route, handler) }\nfunc handler() {}\n"

func constantProviderPaths(store graph.Store, repo string) []string {
	var paths []string
	registry := contracts.LoadRegistryFromGraph(store, repo)
	if registry == nil {
		return nil
	}
	for _, record := range registry.ByRepo(repo) {
		if record.Type == contracts.ContractHTTP && record.Role == contracts.RoleProvider {
			value, _ := record.Meta["path"].(string)
			paths = append(paths, value)
		}
	}
	return paths
}

const unchangedTypedRouteSource = `package fixture

import "github.com/gin-gonic/gin"

type LoginReq struct{ Email string }
type LoginResp struct{ Token string }

func register(r *gin.Engine) { r.POST("/login", login) }

func login(c *gin.Context) {
	var req LoginReq
	if err := c.ShouldBindJSON(&req); err != nil { c.JSON(400, gin.H{"error": err.Error()}); return }
	resp := LoginResp{Token: req.Email}
	c.JSON(200, resp)
}

func Value() int { return 1 }
`
