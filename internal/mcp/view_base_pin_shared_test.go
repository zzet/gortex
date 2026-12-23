package mcp

import "github.com/zzet/gortex/internal/graphview"

// viewTestOwner is the dedicated owner of the fixture's repository: the
// registration a base pin finds when it looks up the view's repo prefix.
func viewTestOwner() graphview.RepositoryOwner {
	return graphview.RepositoryOwner{
		GraphID:     "repo",
		CheckoutID:  viewTestPrimary,
		Incarnation: "inc-primary",
		RepoPrefix:  "repo",
	}
}
