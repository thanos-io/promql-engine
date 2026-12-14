// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package logicalplan

import (
	"fmt"
	"slices"
	"strings"

	"github.com/thanos-io/promql-engine/query"

	"github.com/prometheus/prometheus/util/annotations"
)

// RelabelChainOptimizer replaces nested label_replace and label_join calls with
// a RelabelChain, so that they are executed as one operator instead of one per call.
type RelabelChainOptimizer struct{}

func (m RelabelChainOptimizer) Optimize(plan Node, _ *query.Options) (Node, annotations.Annotations) {
	collapseRelabelChains(&plan)
	return plan, nil
}

func collapseRelabelChains(node *Node) {
	call, ok := relabelCall(*node)
	if !ok {
		for _, child := range (*node).Children() {
			collapseRelabelChains(child)
		}
		return
	}
	rules := []RelabelRule{NewRelabelRule(call)}
	input := &call.Args[0]
	for inner, ok := relabelCall(*input); ok; inner, ok = relabelCall(*input) {
		rules = append(rules, NewRelabelRule(inner))
		input = &inner.Args[0]
	}
	if len(rules) == 1 {
		collapseRelabelChains(input)
		return
	}
	slices.Reverse(rules)
	chain := &RelabelChain{Expr: *input, Rules: rules}
	*node = chain
	collapseRelabelChains(&chain.Expr)
}

func relabelCall(node Node) (*FunctionCall, bool) {
	call, ok := node.(*FunctionCall)
	if !ok || (call.Func.Name != "label_replace" && call.Func.Name != "label_join") {
		return nil, false
	}
	return call, true
}

// RelabelRule is a label_replace or label_join call without its vector argument.
type RelabelRule struct {
	Func string
	Args []string
}

func NewRelabelRule(call *FunctionCall) RelabelRule {
	args := make([]string, 0, len(call.Args)-1)
	for _, arg := range call.Args[1:] {
		args = append(args, UnsafeUnwrapString(arg))
	}
	return RelabelRule{Func: call.Func.Name, Args: args}
}

func (r RelabelRule) Dst() string { return r.Args[0] }

// argNodes rebuilds the call's arguments, with the vector argument left nil.
func (r RelabelRule) argNodes() []Node {
	args := []Node{nil}
	for _, arg := range r.Args {
		args = append(args, &StringLiteral{Val: arg})
	}
	return args
}

func (r RelabelRule) render(input string) string {
	args := []string{input}
	for _, arg := range r.Args {
		args = append(args, fmt.Sprintf("%q", arg))
	}
	return fmt.Sprintf("%s(%s)", r.Func, strings.Join(args, ", "))
}
