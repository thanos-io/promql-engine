// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package logicalplan

import (
	"slices"
	"testing"

	"github.com/thanos-io/promql-engine/query"

	"github.com/efficientgo/core/testutil"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/annotations"
)

func optimizeRelabelPlan(t *testing.T, expr string, optimizers ...Optimizer) Node {
	ast, err := parser.NewParser(parser.Options{}).ParseExpr(expr)
	testutil.Ok(t, err)
	plan, err := NewFromAST(ast, &query.Options{}, PlanOptions{})
	testutil.Ok(t, err)
	optimized, _ := plan.Optimize(optimizers)
	return optimized.Root()
}

func TestRelabelChainOptimizer(t *testing.T) {
	cases := []struct {
		expr     string
		expected string
	}{
		{
			expr:     `label_replace(X, "a", "$1", "b", "(.*)")`,
			expected: `label_replace(X, "a", "$1", "b", "(.*)")`,
		},
		{
			expr:     `label_replace(label_replace(X, "a", "$1", "b", "(.*)"), "c", "$1", "a", "(.*)")`,
			expected: `relabel_chain(X, label_replace(_, "a", "$1", "b", "(.*)"), label_replace(_, "c", "$1", "a", "(.*)"))`,
		},
		{
			expr:     `label_join(label_replace(label_join(X, "a", "-", "b", "c"), "d", "$1", "a", "(.*)"), "e", "-", "d")`,
			expected: `relabel_chain(X, label_join(_, "a", "-", "b", "c"), label_replace(_, "d", "$1", "a", "(.*)"), label_join(_, "e", "-", "d"))`,
		},
		{
			expr:     `sum(label_replace(label_replace(X, "a", "$1", "b", "(.*)"), "c", "$1", "a", "(.*)"))`,
			expected: `sum(relabel_chain(X, label_replace(_, "a", "$1", "b", "(.*)"), label_replace(_, "c", "$1", "a", "(.*)")))`,
		},
		{
			expr:     `label_replace(abs(label_replace(label_replace(X, "a", "$1", "b", "(.*)"), "c", "$1", "a", "(.*)")), "d", "$1", "c", "(.*)")`,
			expected: `label_replace(abs(relabel_chain(X, label_replace(_, "a", "$1", "b", "(.*)"), label_replace(_, "c", "$1", "a", "(.*)"))), "d", "$1", "c", "(.*)")`,
		},
		{
			expr:     `label_replace(label_replace(sum(label_replace(label_replace(X, "a", "$1", "b", "(.*)"), "c", "$1", "a", "(.*)")), "d", "$1", "c", "(.*)"), "e", "$1", "d", "(.*)")`,
			expected: `relabel_chain(sum(relabel_chain(X, label_replace(_, "a", "$1", "b", "(.*)"), label_replace(_, "c", "$1", "a", "(.*)"))), label_replace(_, "d", "$1", "c", "(.*)"), label_replace(_, "e", "$1", "d", "(.*)"))`,
		},
	}
	for _, tcase := range cases {
		t.Run(tcase.expr, func(t *testing.T) {
			testutil.Equals(t, tcase.expected, renderExprTree(optimizeRelabelPlan(t, tcase.expr, RelabelChainOptimizer{})))
		})
	}
}

func TestRelabelChainString(t *testing.T) {
	for _, expr := range []string{
		`label_replace(label_replace(sum(X), "a", "$1", "b", "(.*)"), "c", "$1", "a", "(.*)")`,
		`label_join(label_replace(X, "a", "\\d$1", "b", "(.*)"), "c", "-", "a", "b")`,
	} {
		t.Run(expr, func(t *testing.T) {
			chain := optimizeRelabelPlan(t, expr, RelabelChainOptimizer{})
			testutil.Equals(t, optimizeRelabelPlan(t, expr).String(), chain.String())
			testutil.Equals(t, renderExprTree(chain), renderExprTree(optimizeRelabelPlan(t, chain.String(), RelabelChainOptimizer{})))
		})
	}
}

func TestRelabelChainMarshalJSON(t *testing.T) {
	root := optimizeRelabelPlan(t, `label_replace(label_replace(X, "a", "$1", "b", "(.*)"), "c", "$1", "a", "(.*)")`, RelabelChainOptimizer{})

	bytes, err := Marshal(root)
	testutil.Ok(t, err)
	clone, err := Unmarshal(bytes)
	testutil.Ok(t, err)
	testutil.Equals(t, renderExprTree(root), renderExprTree(clone))
}

func TestRelabelChainUnmarshalWithoutRules(t *testing.T) {
	bytes, err := Marshal(&RelabelChain{Expr: &NumberLiteral{Val: 1}})
	testutil.Ok(t, err)
	_, err = Unmarshal(bytes)
	testutil.NotOk(t, err)
}

func TestRelabelChainDuplicateLabelCheck(t *testing.T) {
	root := optimizeRelabelPlan(t, `sum(label_replace(label_replace(X, "a", "$1", "b", "(.*)"), "c", "$1", "a", "(.*)"))`, RelabelChainOptimizer{})

	agg := root.(*CheckDuplicateLabels).Expr.(*Aggregation)
	check, ok := agg.Expr.(*CheckDuplicateLabels)
	testutil.Assert(t, ok)
	_, ok = check.Expr.(*RelabelChain)
	testutil.Assert(t, ok)
}

func selectorsOf(root Node) []*VectorSelector {
	var selectors []*VectorSelector
	Traverse(&root, func(node *Node) {
		if vs, ok := (*node).(*VectorSelector); ok {
			selectors = append(selectors, vs)
		}
	})
	return selectors
}

func TestRelabelChainMatchesUncollapsedPlan(t *testing.T) {
	for _, tc := range []struct {
		name      string
		expr      string
		optimizer Optimizer
	}{
		{
			name:      "projection",
			expr:      `sum by (out) (label_replace(label_replace(X, "mid", "$1", "zone", "(.*)"), "out", "$1", "mid", "(.*)"))`,
			optimizer: ProjectionOptimizer{},
		},
		{
			name:      "projection with label_join",
			expr:      `sum by (out) (label_join(label_replace(X, "mid", "$1", "zone", "(.*)"), "out", "-", "mid", "pod"))`,
			optimizer: ProjectionOptimizer{},
		},
		{
			name:      "batch size",
			expr:      `sum(label_replace(label_replace(X, "a", "$1", "b", "(.*)"), "c", "$1", "a", "(.*)"))`,
			optimizer: SelectorBatchSize{Size: 10},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := selectorsOf(optimizeRelabelPlan(t, tc.expr, tc.optimizer))
			got := selectorsOf(optimizeRelabelPlan(t, tc.expr, RelabelChainOptimizer{}, tc.optimizer))
			testutil.Equals(t, len(want), len(got))
			for i := range want {
				testutil.Equals(t, want[i].BatchSize, got[i].BatchSize)
				testutil.Equals(t, want[i].Projection == nil, got[i].Projection == nil)
				if want[i].Projection != nil {
					slices.Sort(want[i].Projection.Labels)
					slices.Sort(got[i].Projection.Labels)
					testutil.Equals(t, *want[i].Projection, *got[i].Projection)
				}
			}
		})
	}
}

func TestRelabelChainRewritingExternalLabel(t *testing.T) {
	root := optimizeRelabelPlan(t, `label_replace(label_replace(X, "region", "$1", "b", "(.*)"), "c", "$1", "a", "(.*)")`, RelabelChainOptimizer{})
	chain := root.(*CheckDuplicateLabels).Expr
	engineLabels := map[string]struct{}{"region": {}}

	warns := annotations.New()
	testutil.Assert(t, !DistributedExecutionOptimizer{}.isDistributiveOperation(&chain, engineLabels, warns))
	testutil.Equals(t, 1, len(*warns))
	testutil.Assert(t, !preservesPartitionLabels(chain, engineLabels))
	testutil.Assert(t, preservesPartitionLabels(chain, map[string]struct{}{"zone": {}}))
}

func TestRelabelChainConstantExpr(t *testing.T) {
	ast, err := parser.NewParser(parser.Options{}).ParseExpr(`label_replace(label_replace(vector(1), "a", "1", "b", "(.*)"), "c", "1", "a", "(.*)")`)
	testutil.Ok(t, err)
	plan, err := NewFromAST(ast, &query.Options{}, PlanOptions{})
	testutil.Ok(t, err)
	plain := plan.Root().(*StepInvariantExpr).Expr
	testutil.Assert(t, IsConstantExpr(plain))

	chain, _ := RelabelChainOptimizer{}.Optimize(plain.Clone(), nil)
	_, ok := chain.(*RelabelChain)
	testutil.Assert(t, ok)
	testutil.Assert(t, IsConstantExpr(chain))
}

func TestRelabelChainFuncFromPath(t *testing.T) {
	var outer Node = &FunctionCall{Func: parser.Function{Name: "xrate"}}
	var chain Node = &RelabelChain{Rules: []RelabelRule{{Func: "label_replace"}}}
	testutil.Equals(t, "label_replace", extractFuncFromPath([]*Node{&outer, &chain}))
}
