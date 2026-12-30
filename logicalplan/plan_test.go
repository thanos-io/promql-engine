// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package logicalplan

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/thanos-io/promql-engine/query"

	"github.com/efficientgo/core/testutil"
	"github.com/prometheus/prometheus/promql/parser"
)

var spaces = regexp.MustCompile(`\s+`)
var openParenthesis = regexp.MustCompile(`\(\s+`)
var closedParenthesis = regexp.MustCompile(`\s+\)`)

// renderExprTree renders the expression into a string. It is useful
// in tests to use strings for assertions in cases where the "String()"
// method might not yield enough information or would panic because of
// internal logical expression types. Implementations were largeley taken
// from upstream prometheus.
//
// TODO: maybe its better to Traverse the expression here and inject
// new nodes with prepared String methods? Like replacing MatrixSelector
// by testMatrixSelector that has a overridden string method?
func renderExprTree(expr Node) string {
	switch t := expr.(type) {
	case *NumberLiteral:
		return fmt.Sprint(t.Val)
	case *VectorSelector:
		var b strings.Builder
		base := t.VectorSelector.String()
		if t.BatchSize > 0 {
			base += fmt.Sprintf("[batch=%d]", t.BatchSize)
		}
		if t.Projection != nil {
			sort.Strings(t.Projection.Labels)
			if t.Projection.Include {
				base += fmt.Sprintf("[projection=include(%s)]", strings.Join(t.Projection.Labels, ","))
			} else if len(t.Projection.Labels) > 0 {
				base += fmt.Sprintf("[projection=exclude(%s)]", strings.Join(t.Projection.Labels, ","))
			}
		}
		if len(t.Filters) > 0 {
			b.WriteString("filter(")
			b.WriteString(fmt.Sprintf("%s", t.Filters))
			b.WriteString(", ")
			b.WriteString(base)
			b.WriteRune(')')
			return b.String()
		}
		return base
	case *MatrixSelector:
		// Render the inner vector selector first
		vsStr := renderExprTree(t.VectorSelector)
		// Then add the range
		return fmt.Sprintf("%s[%s]", vsStr, t.Range.String())
	case *Binary:
		var b strings.Builder
		b.WriteString(renderExprTree(t.LHS))
		b.WriteString(" ")
		b.WriteString(t.Op.String())
		b.WriteString(" ")
		if vm := t.VectorMatching; vm != nil && (len(vm.MatchingLabels) > 0 || vm.On) {
			vmTag := "ignoring"
			if vm.On {
				vmTag = "on"
			}
			matching := fmt.Sprintf("%s (%s)", vmTag, strings.Join(vm.MatchingLabels, ", "))

			if vm.Card == parser.CardManyToOne || vm.Card == parser.CardOneToMany {
				vmCard := "right"
				if vm.Card == parser.CardManyToOne {
					vmCard = "left"
				}
				matching += fmt.Sprintf(" group_%s (%s)", vmCard, strings.Join(vm.Include, ", "))
			}
			b.WriteString(matching)
			b.WriteString(" ")
		}
		b.WriteString(renderExprTree(t.RHS))
		return b.String()
	case *FunctionCall:
		var b strings.Builder
		b.Write([]byte(t.Func.Name))
		b.WriteRune('(')
		for i := range t.Args {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(renderExprTree(t.Args[i]))
		}
		b.WriteRune(')')
		return b.String()
	case *Aggregation:
		var b strings.Builder
		b.Write([]byte(t.Op.String()))
		switch {
		case t.Without:
			b.WriteString(fmt.Sprintf(" without (%s) ", strings.Join(t.Grouping, ", ")))
		case len(t.Grouping) > 0:
			b.WriteString(fmt.Sprintf(" by (%s) ", strings.Join(t.Grouping, ", ")))
		}
		b.WriteRune('(')
		if t.Param != nil {
			b.WriteString(renderExprTree(t.Param))
			b.WriteString(", ")
		}
		b.WriteString(renderExprTree(t.Expr))
		b.WriteRune(')')
		return b.String()
	case *StepInvariantExpr:
		return renderExprTree(t.Expr)
	case *CheckDuplicateLabels:
		return renderExprTree(t.Expr)
	case *RelabelChain:
		var b strings.Builder
		b.WriteString("relabel_chain(")
		b.WriteString(renderExprTree(t.Expr))
		for _, rule := range t.Rules {
			b.WriteString(", ")
			b.WriteString(rule.render("_"))
		}
		b.WriteRune(')')
		return b.String()
	case *Subquery:
		var b strings.Builder

		// Render the inner expression
		innerExpr := renderExprTree(t.Expr)
		b.WriteString(innerExpr)

		// Add the subquery range and step
		b.WriteString(fmt.Sprintf("[%s:%s]", t.Range.String(), t.Step.String()))
		return b.String()
	default:
		return t.String()
	}
}

func TestTimestampSelector(t *testing.T) {
	for _, tc := range []struct {
		selector string
		offset   time.Duration
	}{
		{"metric", 0},
		{"metric offset 1m", time.Minute},
		{"metric offset -1m", -time.Minute},
		{"metric @ 1000", 0},
		{"metric @ 1000 offset 1m", 0},
		{"metric @ 1000 offset -1m", 0},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			for _, wrappers := range []struct {
				name     string
				selector bool
				call     bool
			}{
				{name: "unwrapped"},
				{name: "invariant selector", selector: true},
				{name: "invariant call", call: true},
				{name: "both invariant", selector: true, call: true},
			} {
				t.Run(wrappers.name, func(t *testing.T) {
					expr, err := parser.NewParser(parser.Options{}).ParseExpr("timestamp((" + tc.selector + "))")
					testutil.Ok(t, err)
					call := expr.(*parser.Call)
					selector := UnwrapParens(call.Args[0]).(*parser.VectorSelector)
					originalOffset := selector.Offset

					// Exercise both upstream AST shapes, including parentheses on
					// either side of the step-invariant wrapper.
					wantWrappers := 0
					if wrappers.selector {
						call.Args[0] = &parser.ParenExpr{Expr: &parser.StepInvariantExpr{Expr: call.Args[0]}}
						wantWrappers++
					}
					if wrappers.call {
						expr = &parser.StepInvariantExpr{Expr: expr}
						wantWrappers++
					}

					node := replacePrometheusNodes(expr)
					for range wantWrappers {
						invariant, ok := node.(*StepInvariantExpr)
						testutil.Assert(t, ok, "step-invariant wrappers must be preserved")
						node = invariant.Expr
					}
					vector, ok := node.(*VectorSelector)
					testutil.Assert(t, ok, "timestamp must be pushed into the selector")
					testutil.Assert(t, vector.SelectTimestamp)
					testutil.Equals(t, tc.offset, vector.OriginalOffset)
					testutil.Equals(t, originalOffset, vector.Offset, "the effective offset must not change")
				})
			}
		})
	}
}

func TestTimestampSelectorDoesNotCrossExpressions(t *testing.T) {
	for _, arg := range []string{"sort(metric)", "timestamp(metric)", "abs(metric)", "metric + other"} {
		t.Run(arg, func(t *testing.T) {
			expr, err := parser.NewParser(parser.Options{}).ParseExpr("timestamp(" + arg + ")")
			testutil.Ok(t, err)
			call := expr.(*parser.Call)
			_, ok := timestampSelector(call.Args[0])
			testutil.Assert(t, !ok, "must not push timestamp through another expression")

			call.Args[0] = &parser.StepInvariantExpr{Expr: &parser.ParenExpr{Expr: call.Args[0]}}
			_, ok = timestampSelector(call.Args[0])
			testutil.Assert(t, !ok, "wrapping an expression must not make it eligible for pushdown")
			converted, ok := replacePrometheusNodes(call).(*FunctionCall)
			testutil.Assert(t, ok, "the outer timestamp must remain a function call")
			testutil.Equals(t, "timestamp", converted.Func.Name)
		})
	}
}

func TestDefaultOptimizers(t *testing.T) {
	cases := []struct {
		name     string
		expr     string
		expected string
	}{
		{
			name:     "common selectors",
			expr:     `sum(metric{a="b", c="d"}) / sum(metric{a="b"})`,
			expected: `sum(filter([c="d"], metric{a="b"})) / sum(metric{a="b"})`,
		},
		{
			name:     "common selectors with duplicate matchers",
			expr:     `sum(metric{a="b", c="d", a="b"}) / sum(metric{a="b"})`,
			expected: `sum(filter([c="d"], metric{a="b"})) / sum(metric{a="b"})`,
		},
		{
			name:     "common selectors with different operators",
			expr:     `sum(metric{a="b"}) / sum(metric{a=~"b"})`,
			expected: `sum(metric{a="b"}) / sum(metric{a=~"b"})`,
		},
		{
			name:     "common selectors with regex",
			expr:     `http_requests_total / on () group_left sum(http_requests_total{pod=~"p1.+"})`,
			expected: `http_requests_total / on () group_left () sum(filter([pod=~"p1.+"], http_requests_total))`,
		},
		{
			name: "common selectors in different metrics",
			expr: `
	sum(metric_1{a="b", c="d"}) / sum(metric_1{a="b"}) +
	sum(metric_2{a="b", c="d"}) / sum(metric_2{a="b"})
`,
			expected: `
	sum(filter([c="d"], metric_1{a="b"})) / sum(metric_1{a="b"}) +
	sum(filter([c="d"], metric_2{a="b"})) / sum(metric_2{a="b"})`,
		},
		{
			name:     "different selectors",
			expr:     `sum(metric{a="b"}) / sum(metric{c="d"})`,
			expected: `sum(metric{a="b"}) / sum(metric{c="d"})`,
		},
		{
			name:     "different operator",
			expr:     `sum(metric{a="b"}) / sum(metric{a=~"b"})`,
			expected: `sum(metric{a="b"}) / sum(metric{a=~"b"})`,
		},
		{
			name:     "different metrics",
			expr:     `sum(metric_1{a="b"}) / sum(metric_2{a="b"})`,
			expected: `sum(metric_1{a="b"}) / sum(metric_2{a="b"})`,
		},
		{
			name:     "duplicate matchers",
			expr:     `metric_1{a="1", b="2", a="1"} / metric_2{a="1", b="2", a="1"}`,
			expected: `metric_1{a="1",a="1",b="2"} / metric_2{a="1",a="1",b="2"}`,
		},
		{
			name:     "duplicate matchers",
			expr:     `metric_1{a="1", b="2", a="1", e="f"} / metric_1{a="1", b="2", a="1"}`,
			expected: `filter([e="f"], metric_1{a="1",a="1",b="2"}) / metric_1{a="1",a="1",b="2"}`,
		},
	}

	for _, tcase := range cases {
		t.Run(tcase.name, func(t *testing.T) {
			expr, err := parser.NewParser(parser.Options{}).ParseExpr(tcase.expr)
			testutil.Ok(t, err)

			plan, _ := NewFromAST(expr, &query.Options{Start: time.Unix(0, 0), End: time.Unix(0, 0)}, PlanOptions{})
			optimizedPlan, _ := plan.Optimize(DefaultOptimizers)
			expectedPlan := strings.Trim(spaces.ReplaceAllString(tcase.expected, " "), " ")
			testutil.Equals(t, expectedPlan, renderExprTree(optimizedPlan.Root()))
		})
	}
}

func TestMatcherPropagation(t *testing.T) {
	cases := []struct {
		name     string
		expr     string
		expected string
	}{
		{
			name:     "common matchers with same metric",
			expr:     `node_filesystem_files{host="$host", mountpoint="/"} - node_filesystem_files`,
			expected: `node_filesystem_files{host="$host",mountpoint="/"} - node_filesystem_files`,
		},
		{
			name:     "common matchers with same overlapping selectors",
			expr:     `node_filesystem_files{host="$host", mountpoint="/"} - node_filesystem_files{host!="$host"}`,
			expected: `node_filesystem_files{host="$host",mountpoint="/"} - node_filesystem_files{host!="$host"}`,
		},
		{
			name:     "common matchers with many-to-one",
			expr:     `node_filesystem_files{host="$host",mountpoint="/"} - on () group_left () node_filesystem_files_free`,
			expected: `node_filesystem_files{host="$host",mountpoint="/"} - on () group_left () node_filesystem_files_free`,
		},
		{
			name:     "common matchers",
			expr:     `node_filesystem_files{host="$host", mountpoint="/"} - node_filesystem_files_free`,
			expected: `node_filesystem_files{host="$host",mountpoint="/"} - node_filesystem_files_free{host="$host",mountpoint="/"}`,
		},
		{
			name:     "vector matching on specific labels",
			expr:     `node_filesystem_files{host="$host", mountpoint="/"} - on(host) node_filesystem_files_free`,
			expected: `node_filesystem_files{host="$host",mountpoint="/"} - on (host) node_filesystem_files_free{host="$host"}`,
		},
		{
			name:     "vector matching ignoring specific labels",
			expr:     `node_filesystem_files{host="$host", mountpoint="/"} - ignoring(mountpoint) node_filesystem_files_free`,
			expected: `node_filesystem_files{host="$host",mountpoint="/"} - ignoring (mountpoint) node_filesystem_files_free{host="$host"}`,
		},
		{
			name:     "type matcher stops propagation",
			expr:     `a{__type__="counter", p="1"} - b`,
			expected: `a{__type__="counter",p="1"} - b`,
		},
		{
			name:     "unit matcher stops propagation with ignoring",
			expr:     `a{p="1"} - ignoring(q) b{__unit__="bytes"}`,
			expected: `a{p="1"} - ignoring (q) b{__unit__="bytes"}`,
		},
		{
			name:     "type matcher in on() is propagated",
			expr:     `a{__type__="counter", p="1"} - on(__type__) b`,
			expected: `a{__type__="counter",p="1"} - on (__type__) b{__type__="counter"}`,
		},
		{
			name:     "type matcher not in on() stops propagation",
			expr:     `a{__type__="counter", p="1"} - on(p) b`,
			expected: `a{__type__="counter",p="1"} - on (p) b`,
		},
		{
			name:     "repeated label matchers stop propagation",
			expr:     `a{p!="x", p=~"x|y"} - b`,
			expected: `a{p!="x",p=~"x|y"} - b`,
		},
		{
			name:     "vector matching on metric name",
			expr:     `node_filesystem_files{host="$host"} - on(__name__, host) node_filesystem_files_free`,
			expected: `node_filesystem_files{host="$host"} - on (__name__, host) node_filesystem_files_free`,
		},
		{
			name:     "OR operation with common labels",
			expr:     `node_filesystem_files{host="$host", mountpoint="/"} or node_filesystem_files_free`,
			expected: `node_filesystem_files{host="$host",mountpoint="/"} or node_filesystem_files_free`,
		},
		{
			name:     "OR operation with conflicting labels",
			expr:     `node_filesystem_files{host="host1"} or node_filesystem_files{host="host2"}`,
			expected: `node_filesystem_files{host="host1"} or node_filesystem_files{host="host2"}`,
		},
		{
			name:     "UNLESS operation with common labels",
			expr:     `node_filesystem_files{host="$host", mountpoint="/"} unless node_filesystem_files_free`,
			expected: `node_filesystem_files{host="$host",mountpoint="/"} unless node_filesystem_files_free`,
		},
		{
			name:     "one-to-many with group_right",
			expr:     `node_filesystem_files - on(host) group_right(mountpoint) node_filesystem_files_free{host="$host"}`,
			expected: `node_filesystem_files{host="$host"} - on (host) group_right (mountpoint) node_filesystem_files_free{host="$host"}`,
		},
		{
			name:     "many-to-one with group_left",
			expr:     `node_filesystem_files{host="$host",mountpoint="/"} - on(host) group_left(device) node_filesystem_files_free`,
			expected: `node_filesystem_files{host="$host",mountpoint="/"} - on (host) group_left (device) node_filesystem_files_free{host="$host"}`,
		},
		{
			name:     "non-mergeable matchers with regex",
			expr:     `node_filesystem_files{host=~"host1.*"} - node_filesystem_files_free{host=~"host2.*"}`,
			expected: `node_filesystem_files{host=~"host1.*"} - node_filesystem_files_free{host=~"host2.*"}`,
		},
		{
			name:     "overlapping matchers with different types",
			expr:     `node_filesystem_files{host=~"host.*",env="prod"} - node_filesystem_files_free{host="host1",env!="dev"}`,
			expected: `node_filesystem_files{env="prod",host="host1"} - node_filesystem_files_free{env="prod",host="host1"}`,
		},
		{
			name:     "complex vector matching with multiple labels",
			expr:     `node_filesystem_files{host="$host",env="prod",dc="us-east"} - on(host,dc) group_left(device) node_filesystem_files_free`,
			expected: `node_filesystem_files{dc="us-east",env="prod",host="$host"} - on (host, dc) group_left (device) node_filesystem_files_free{dc="us-east",host="$host"}`,
		},
		{
			name:     "OR with vector matching",
			expr:     `node_filesystem_files{host="$host"} - on(host) group_left() node_filesystem_files_free or node_filesystem_files_reserved`,
			expected: `node_filesystem_files{host="$host"} - on (host) group_left () node_filesystem_files_free{host="$host"} or node_filesystem_files_reserved`,
		},
		{
			name:     "UNLESS with vector matching",
			expr:     `node_filesystem_files{host="$host"} unless on(host,mountpoint) node_filesystem_files_free`,
			expected: `node_filesystem_files{host="$host"} unless on (host, mountpoint) node_filesystem_files_free`,
		},
		{
			name:     "mixed operations with common labels",
			expr:     `node_filesystem_files{host="$host"} - node_filesystem_files_free or node_filesystem_files_reserved`,
			expected: `node_filesystem_files{host="$host"} - node_filesystem_files_free{host="$host"} or node_filesystem_files_reserved`,
		},
		{
			name:     "repeated label matchers stop propagation",
			expr:     `a{x="prod",x!=".*"} + b{x!="dev"}`,
			expected: `a{x!=".*",x="prod"} + b{x!="dev"}`,
		},
		{
			name:     "not equal matchers with regexp characters",
			expr:     `a{x!="a+b"} + b{x!="["}`,
			expected: `a{x!~"a\\+b|\\["} + b{x!~"a\\+b|\\["}`,
		},
	}

	optimizers := []Optimizer{PropagateMatchersOptimizer{}}
	for _, tcase := range cases {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()
			expr, err := parser.NewParser(parser.Options{}).ParseExpr(tcase.expr)
			testutil.Ok(t, err)

			plan, _ := NewFromAST(expr, &query.Options{Start: time.Unix(0, 0), End: time.Unix(0, 0)}, PlanOptions{})
			optimizedPlan, _ := plan.Optimize(optimizers)
			expectedPlan := strings.Trim(spaces.ReplaceAllString(tcase.expected, " "), " ")
			testutil.Equals(t, expectedPlan, renderExprTree(optimizedPlan.Root()))
		})
	}
}

func TestTrimSorts(t *testing.T) {
	cases := []struct {
		name     string
		expr     string
		expected string
	}{
		// this test case is ok since the engine determines sorting order
		// before running optimziers
		{
			name:     "simple sort",
			expr:     "sort(X)",
			expected: "X",
		},
		{
			name:     "sort",
			expr:     "sum(sort(X))",
			expected: "sum(X)",
		},
		{
			name:     "nested",
			expr:     "sum(sort(rate(X[1m])))",
			expected: "sum(rate(X[1m]))",
		},
		{
			name:     "weirdly nested",
			expr:     "sum(sort(sqrt(sort(X))))",
			expected: "sum(sqrt(X))",
		},
		{
			name:     "sort in binary expression",
			expr:     "sort(sort(sqrt(X))/sort(sqrt(Y)))",
			expected: "sqrt(X) / sqrt(Y)",
		},
		{
			name:     "sort in argument to timestamp function",
			expr:     "timestamp(sort(X))",
			expected: "timestamp(sort(X))",
		},
		{
			name:     "sort in step invariant argument to timestamp function",
			expr:     "timestamp(sort_desc(X @ 10))",
			expected: "timestamp(sort_desc(X @ 10.000))",
		},
		{
			name:     "sort in step invariant argument with offset to timestamp function",
			expr:     "timestamp(sort(X @ 10 offset 1m))",
			expected: "timestamp(sort(X @ 10.000 offset 1m))",
		},
	}
	for _, tcase := range cases {
		t.Run(tcase.name, func(t *testing.T) {
			expr, err := parser.NewParser(parser.Options{}).ParseExpr(tcase.expr)
			testutil.Ok(t, err)

			plan, _ := NewFromAST(expr, &query.Options{}, PlanOptions{})
			testutil.Equals(t, tcase.expected, plan.Root().String())
		})
	}
}

func TestReduceConstantExpressions(t *testing.T) {
	cases := []struct {
		name     string
		expr     string
		expected string
	}{
		{
			name:     "binary add",
			expr:     "5+3",
			expected: "8",
		},
		{
			name:     "binary pow",
			expr:     "2^8",
			expected: "256",
		},
		{
			name:     "binary mod",
			expr:     "12%5",
			expected: "2",
		},
		{
			name:     "unary negation",
			expr:     "2+(-5)",
			expected: "(-3)",
		},
		{
			name:     "function",
			expr:     "predict_linear(X[1h], 24*60)",
			expected: "predict_linear(X[1h], 1440)",
		},
		{
			name:     "function and parens",
			expr:     "predict_linear(X[1h], (2*12)*60)",
			expected: "predict_linear(X[1h], 1440)",
		},
		{
			name:     "aggregation",
			expr:     "topk((3), X)",
			expected: "topk(3, X)",
		},
	}
	for _, tcase := range cases {
		t.Run(tcase.name, func(t *testing.T) {
			expr, err := parser.NewParser(parser.Options{}).ParseExpr(tcase.expr)
			testutil.Ok(t, err)

			plan, _ := NewFromAST(expr, &query.Options{}, PlanOptions{})
			testutil.Equals(t, tcase.expected, plan.Root().String())
		})
	}
}

func cleanUp(replacements map[string]*regexp.Regexp, expr string) string {
	for replacement, match := range replacements {
		expr = match.ReplaceAllString(expr, replacement)
	}
	return strings.Trim(expr, " ")
}
