package languages

import sitter "github.com/zzet/gortex/internal/parser/tsitter"

// rubyReceiverShadowedByLocal reports whether name at call is a Ruby local
// variable, parameter, or pattern binding instead of the class_attribute-generated reader.
func rubyReceiverShadowedByLocal(call *sitter.Node, name string, src []byte) bool {
	if call == nil || name == "" {
		return false
	}
	before := call.StartByte()
	for scope := call.Parent(); scope != nil; scope = scope.Parent() {
		switch scope.Type() {
		case "method", "singleton_method":
			if rubyParametersBind(scope.ChildByFieldName("parameters"), name, src) {
				return true
			}
			if rubyBodyBindsLocalBefore(scope.ChildByFieldName("body"), name, before, src) {
				return true
			}
			return false
		case "class", "module":
			if rubyBodyBindsLocalBefore(scope.ChildByFieldName("body"), name, before, src) {
				return true
			}
			return false
		case "block", "do_block":
			if rubyParametersBind(scope.ChildByFieldName("parameters"), name, src) {
				return true
			}
			if rubyBodyBindsLocalBefore(scope.ChildByFieldName("body"), name, before, src) {
				return true
			}
		case "lambda":
			if rubyParametersBind(scope.ChildByFieldName("parameters"), name, src) {
				return true
			}
		case "program":
			return rubyBodyBindsLocalBefore(scope, name, before, src)
		}
	}
	return false
}

func rubyParametersBind(params *sitter.Node, name string, src []byte) bool {
	if params == nil {
		return false
	}
	switch params.Type() {
	case "identifier":
		return params.Content(src) == name
	case "method_parameters", "block_parameters", "lambda_parameters", "destructured_parameter":
		for i := 0; i < int(params.NamedChildCount()); i++ {
			if rubyParametersBind(params.NamedChild(i), name, src) {
				return true
			}
		}
	case "block_parameter", "optional_parameter", "keyword_parameter", "splat_parameter", "hash_splat_parameter":
		param := params.ChildByFieldName("name")
		return param != nil && param.Content(src) == name
	}
	return false
}

func rubyBodyBindsLocalBefore(body *sitter.Node, name string, before uint32, src []byte) bool {
	if body == nil {
		return false
	}
	var walk func(*sitter.Node) bool
	walk = func(node *sitter.Node) bool {
		if node == nil || node.StartByte() >= before {
			return false
		}
		if node != body && isRubyLocalScope(node.Type()) {
			return false
		}
		switch node.Type() {
		case "assignment", "operator_assignment":
			left := node.ChildByFieldName("left")
			if left != nil && left.StartByte() < before && rubyPatternBinds(left, name, src) {
				return true
			}
		case "for":
			pattern := node.ChildByFieldName("pattern")
			if pattern != nil && pattern.StartByte() < before && rubyPatternBinds(pattern, name, src) {
				return true
			}
		case "rescue":
			variable := node.ChildByFieldName("variable")
			if variable != nil && variable.StartByte() < before && rubyPatternBinds(variable, name, src) {
				return true
			}
		case "in_clause", "match_pattern", "test_pattern":
			pattern := node.ChildByFieldName("pattern")
			if pattern != nil && pattern.StartByte() < before && rubyPatternBinds(pattern, name, src) {
				return true
			}
		}
		for i := 0; i < int(node.NamedChildCount()); i++ {
			if walk(node.NamedChild(i)) {
				return true
			}
		}
		return false
	}
	return walk(body)
}

func isRubyLocalScope(kind string) bool {
	switch kind {
	case "method", "singleton_method", "class", "module", "block", "do_block", "lambda":
		return true
	}
	return false
}

func rubyPatternBinds(node *sitter.Node, name string, src []byte) bool {
	if node == nil {
		return false
	}
	switch node.Type() {
	case "identifier":
		return node.Content(src) == name
	case "keyword_pattern":
		if value := node.ChildByFieldName("value"); value != nil {
			return rubyPatternBinds(value, name, src)
		}
		key := node.ChildByFieldName("key")
		return key != nil && key.Type() == "hash_key_symbol" && key.Content(src) == name
	case "as_pattern":
		if alias := node.ChildByFieldName("name"); alias != nil && alias.Content(src) == name {
			return true
		}
		return rubyPatternBinds(node.ChildByFieldName("value"), name, src)
	case "variable_reference_pattern", "expression_reference_pattern", "lambda":
		return false
	case "splat_parameter", "hash_splat_parameter":
		param := node.ChildByFieldName("name")
		return param != nil && param.Content(src) == name
	case "left_assignment_list", "destructured_left_assignment", "rest_assignment", "splat_argument", "exception_variable",
		"array_pattern", "find_pattern", "hash_pattern", "parenthesized_pattern", "alternative_pattern", "pattern":
		for i := 0; i < int(node.NamedChildCount()); i++ {
			if rubyPatternBinds(node.NamedChild(i), name, src) {
				return true
			}
		}
	}
	return false
}
