package mcp

import "github.com/zzet/gortex/internal/graph"

func qualifiedLeafFixture() (exploreSyntacticAnchor, *graph.Node, *graph.Node) {
	anchor, _ := newExploreSyntacticAnchor("HipChatHandler::buildContent")
	owner := &graph.Node{
		ID: "src/HipChatHandler.php::HipChatHandler", Name: "HipChatHandler",
		Kind: graph.KindType, FilePath: "src/HipChatHandler.php", StartLine: 10,
	}
	member := &graph.Node{
		ID:   "src/HipChatHandler.php::HipChatHandler.buildcontent",
		Name: "HipChatHandler::buildcontent", QualName: "HipChatHandler.buildcontent",
		Kind: graph.KindMethod, FilePath: "src/HipChatHandler.php", StartLine: 40,
	}
	return anchor, owner, member
}
