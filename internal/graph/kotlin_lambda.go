package graph

import (
	"strconv"
	"strings"
)

const (
	// MetaKotlinLambdas is set on a bare Kotlin call inside lambdas: the calls
	// that those are passed to, the innermost first.
	MetaKotlinLambdas = "kotlin_lambdas"
	// MetaKotlinLambdaParams is set on a Kotlin function: its parameters that
	// take a lambda, or could through a type alias. An entry without a name follows
	// if the last parameter isn't one of them, since a lambda after the call is for
	// the last. On such an alias it has one entry without a name.
	MetaKotlinLambdaParams = "kotlin_lambda_params"
	// MetaKotlinExtensionType is the full path of the type that an extension is for, if
	// its file imports that type.
	MetaKotlinExtensionType = "kotlin_extension_type"

	// KotlinTrailingLambda is the argument of a lambda written after the call.
	KotlinTrailingLambda = "*"
	// KotlinUnknownReceiver stands for a receiver that can be any type, such as
	// the T of `T.() -> Unit`.
	KotlinUnknownReceiver = "?"
)

// KotlinLambda is a lambda that a call is in. Either Receiver is known already,
// or Callee and Arg say which function decides it. All are "" if nothing does. Types
// have their package in front if the file imports them or writes it out.
type KotlinLambda struct {
	Callee   string
	Arg      string // KotlinTrailingLambda, a parameter name or a position
	On       string // type of what Callee is called on, KotlinUnknownReceiver if not known
	Imports  string // what the file imports as Callee, separated by commas
	Receiver string
}

// KotlinLambdaParam is a parameter that takes a lambda. Receiver is "" if the
// lambda has none.
type KotlinLambdaParam struct {
	Name     string
	Position int
	Receiver string
	Alias    string // the alias that has the function type
}

// EncodeKotlinLambdas renders lambdas for an edge.
func EncodeKotlinLambdas(lambdas []KotlinLambda) string {
	lines := make([]string, len(lambdas))
	for i, l := range lambdas {
		lines[i] = strings.TrimRight(strings.Join([]string{l.Callee, l.Arg, l.On, l.Imports, l.Receiver}, " "), " ")
	}
	return strings.Join(lines, "\n")
}

// KotlinLambdasOf returns the lambdas that e is in.
func KotlinLambdasOf(e *Edge) []KotlinLambda {
	text, ok := e.Meta[MetaKotlinLambdas].(string)
	if !ok {
		return nil
	}
	var lambdas []KotlinLambda
	for line := range strings.SplitSeq(text, "\n") {
		f := append(strings.Split(line, " "), "", "", "", "")
		lambdas = append(lambdas, KotlinLambda{Callee: f[0], Arg: f[1], On: f[2], Imports: f[3], Receiver: f[4]})
	}
	return lambdas
}

// EncodeKotlinLambdaParams renders params for a node.
func EncodeKotlinLambdaParams(params []KotlinLambdaParam) string {
	lines := make([]string, len(params))
	for i, p := range params {
		lines[i] = strings.TrimRight(strings.Join([]string{p.Name, strconv.Itoa(p.Position), p.Receiver, p.Alias}, " "), " ")
	}
	return strings.Join(lines, "\n")
}

// KotlinLambdaParamsOf returns the parameters of n that take a lambda.
func KotlinLambdaParamsOf(n *Node) []KotlinLambdaParam {
	text, ok := n.Meta[MetaKotlinLambdaParams].(string)
	if !ok {
		return nil
	}
	var params []KotlinLambdaParam
	for line := range strings.SplitSeq(text, "\n") {
		f := append(strings.Split(line, " "), "", "", "")
		position, _ := strconv.Atoi(f[1])
		params = append(params, KotlinLambdaParam{Name: f[0], Position: position, Receiver: f[2], Alias: f[3]})
	}
	return params
}

// KotlinLambdaPosition returns the position that arg of a KotlinLambda gives, or
// -1 if it is a name.
func KotlinLambdaPosition(arg string) int {
	if position, err := strconv.Atoi(arg); err == nil {
		return position
	}
	return -1
}
