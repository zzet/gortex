package indexer

import (
	"fmt"
	"strings"
)

// closureBudgetRetainedDeclaredTree builds Go declared context (package
// dedicated) in two shapes for §4.12a / §4.12, using hub file a_0_hub.go
// ("a_0_hub.go" < "a_retained_contract_00.go" < "b_leaf_0000.go" < "go.mod"):
//   - base-served contracts (fixedRetained == 0): each b_leaf_NNNN.go emits
//     its own distinct env-var contract served at that same path by the base;
//   - fixed retained subset (fixedRetained > 0): fixedRetained files
//     a_retained_contract_NN.go each emit os.Getenv("RETAINED_CONTRACT_NN"),
//     and the base a_0_hub.go ALSO emits those same os.Getenv calls so the
//     base assigns each canonical KindContract node to a_0_hub.go. On
//     edited == true, a_0_hub.go removes those os.Getenv calls while keeping
//     its Go calls to RetainedContractNN() and LeafNNNN() intact.
func closureBudgetRetainedDeclaredTree(leaves, fixedRetained int, edited bool, tag string) map[string]string {
	tree := make(map[string]string, leaves+fixedRetained+1)
	var hub strings.Builder
	hub.WriteString("package dedicated\n\n")
	if !edited && fixedRetained > 0 {
		hub.WriteString("import \"os\"\n\n")
	}
	hub.WriteString("func Hub() string {\n")
	for i := range fixedRetained {
		envName := fmt.Sprintf("RETAINED_CONTRACT_%02d", i)
		fnName := fmt.Sprintf("RetainedContract%02d", i)
		tree[fmt.Sprintf("a_retained_contract_%02d.go", i)] = fmt.Sprintf(
			"package dedicated\n\nimport \"os\"\n\nfunc %s() string {\n\treturn os.Getenv(%q)\n}\n",
			fnName, envName)
		if !edited {
			fmt.Fprintf(&hub, "\t_ = os.Getenv(%q)\n", envName)
		}
		hub.WriteString("\t_ = " + fnName + "()\n")
	}
	for i := range leaves {
		envName := fmt.Sprintf("BASE_SERVED_LEAF_%04d", i)
		fnName := fmt.Sprintf("Leaf%04d", i)
		tree[fmt.Sprintf("b_leaf_%04d.go", i)] = fmt.Sprintf(
			"package dedicated\n\nimport \"os\"\n\nfunc %s() string {\n\treturn os.Getenv(%q)\n}\n",
			fnName, envName)
		hub.WriteString("\t_ = " + fnName + "()\n")
	}
	if edited {
		if tag != "" {
			fmt.Fprintf(&hub, "\t// %s\n", tag)
		}
		fmt.Fprintf(&hub, "\treturn %q\n", "edited:"+tag)
	} else {
		hub.WriteString("\treturn \"base\"\n")
	}
	hub.WriteString("}\n")
	tree["a_0_hub.go"] = hub.String()
	return tree
}
