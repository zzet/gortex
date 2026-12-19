package mcp

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const monologForwardingConstructorSource = `public function __construct($filename, $maxFiles = 0, $filePermission = 0644) { parent::__construct($filename, $filePermission); }`

type divergentDefaultFixture struct {
	store                     graph.Store
	targets                   []exploreTarget
	write, baseType, baseCtor *graph.Node
	childType, childCtor      *graph.Node
}

func divergentDefaultTestSource(node *graph.Node) string {
	if node != nil && node.Name == "__construct" {
		return monologForwardingConstructorSource
	}
	return ""
}

func divergentDefaultTestNode(id string, kind graph.NodeKind, name, path, signature string) *graph.Node {
	meta := map[string]any{}
	if signature != "" {
		meta["signature"] = signature
	}
	return &graph.Node{
		ID: id, Kind: kind, Name: name, QualName: strings.TrimPrefix(id[strings.LastIndex(id, "::")+2:], "."), FilePath: path,
		Language: "php", RepoPrefix: "repo", WorkspaceID: "workspace", ProjectID: "project", Meta: meta,
	}
}

func monologDivergentDefaultFixture() divergentDefaultFixture {
	basePath := "src/Monolog/Handler/StreamHandler.php"
	childPath := "src/Monolog/Handler/RotatingFileHandler.php"
	write := divergentDefaultTestNode(basePath+"::StreamHandler.write", graph.KindMethod, "write", basePath, "protected function write(array $record)")
	baseType := divergentDefaultTestNode(basePath+"::StreamHandler", graph.KindType, "StreamHandler", basePath, "class StreamHandler")
	baseCtor := divergentDefaultTestNode(basePath+"::StreamHandler.__construct", graph.KindMethod, "__construct", basePath,
		"public function __construct($stream, $level = null, $bubble = true, $filePermission = null)")
	childType := divergentDefaultTestNode(childPath+"::RotatingFileHandler", graph.KindType, "RotatingFileHandler", childPath,
		"class RotatingFileHandler extends StreamHandler")
	childCtor := divergentDefaultTestNode(childPath+"::RotatingFileHandler.__construct", graph.KindMethod, "__construct", childPath,
		"public function __construct($filename, $maxFiles = 0, $level = null, $bubble = true, $filePermission = 0644)")
	store := graph.New()
	store.AddBatch(
		[]*graph.Node{write, baseType, baseCtor, childType, childCtor},
		[]*graph.Edge{
			{From: childCtor.ID, To: baseCtor.ID, Kind: graph.EdgeCalls},
			{From: childType.ID, To: baseType.ID, Kind: graph.EdgeExtends},
		},
	)
	return divergentDefaultFixture{
		store: store,
		targets: []exploreTarget{
			{node: write, source: `fopen($this->url, 'a'); chmod($this->url, $this->filePermission);`, sourceLiteral: true},
			{node: baseType},
			{node: baseCtor},
		},
		write: write, baseType: baseType, baseCtor: baseCtor, childType: childType, childCtor: childCtor,
	}
}
