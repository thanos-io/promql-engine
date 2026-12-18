// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package logicalplan

import (
	"testing"

	"github.com/thanos-io/promql-engine/query"

	"github.com/efficientgo/core/testutil"
	"github.com/prometheus/prometheus/promql/parser"
)

func TestDetectHistogramStatsOptimizer(t *testing.T) {
	cases := []struct {
		name string
		expr string
		want []bool
	}{
		{
			name: "histogram stats function",
			expr: `histogram_count(metric)`,
			want: []bool{true},
		},
		{
			name: "histogram stats through range function",
			expr: `histogram_count(rate(metric[5m]))`,
			want: []bool{true},
		},
		{
			name: "only floats flow above stats function",
			expr: `histogram_quantile(0.5, histogram_count(metric))`,
			want: []bool{true},
		},
		{
			name: "histogram fraction above stats function",
			expr: `histogram_fraction(0, 1, histogram_count(metric))`,
			want: []bool{true},
		},
		{
			name: "whole histogram function with stats function in filtering branch",
			expr: `histogram_quantile(0.5, metric unless histogram_count(metric) == 0)`,
			want: []bool{false, true},
		},
		{
			name: "subquery under stats function",
			expr: `histogram_count(increase(metric[40m:9m]))`,
			want: []bool{false},
		},
		{
			name: "histogram stddev requires buckets",
			expr: `histogram_count(histogram_stddev(metric) * metric)`,
			want: []bool{false, true},
		},
		{
			name: "histogram stdvar requires buckets",
			expr: `histogram_count(histogram_stdvar(metric) * metric)`,
			want: []bool{false, true},
		},
		{
			name: "timestamp needs no buckets",
			expr: `timestamp(metric)`,
			want: []bool{true},
		},
		{
			name: "timestamp of an expression needs no buckets",
			expr: `timestamp(-metric)`,
			want: []bool{true},
		},
		{
			name: "timestamp under a subquery needs buckets",
			expr: `max_over_time(timestamp(metric)[5m:1m])`,
			want: []bool{false},
		},
		{
			name: "start_timestamp needs no buckets",
			expr: `start_timestamp(metric)`,
			want: []bool{true},
		},
		{
			name: "absent needs no buckets",
			expr: `absent(metric)`,
			want: []bool{true},
		},
		{
			name: "changes compares whole histograms",
			expr: `histogram_count(changes(metric[5m]))`,
			want: []bool{false},
		},
		{
			name: "count_values renders whole histograms",
			expr: `histogram_count(metric and on() count_values("value", metric))`,
			want: []bool{true, false},
		},
		{
			name: "count_values above stats function",
			expr: `count_values("value", histogram_count(metric))`,
			want: []bool{true},
		},
		{
			name: "equality compares whole histograms",
			expr: `histogram_count(metric == metric)`,
			want: []bool{false, false},
		},
		{
			name: "inequality compares whole histograms",
			expr: `histogram_count(metric != metric)`,
			want: []bool{false, false},
		},
		{
			name: "arithmetic keeps skipping buckets",
			expr: `histogram_count(metric * metric)`,
			want: []bool{true, true},
		},
		{
			name: "set operators and safe functions keep skipping buckets",
			expr: `histogram_count((sum(rate(metric[5m])) or label_replace(last_over_time(metric[5m]), "x", "$1", "y", "(.*)")) unless limitk(1, metric))`,
			want: []bool{true, true, true},
		},
		{
			name: "unknown function needs buckets",
			expr: `histogram_count(max_over_time(metric[5m]))`,
			want: []bool{false},
		},
		{
			name: "addition needs buckets",
			expr: `histogram_count(metric + metric)`,
			want: []bool{false, false},
		},
		{
			name: "subtraction needs buckets",
			expr: `histogram_count(first_over_time(metric[2m]) - last_over_time(metric[2m]))`,
			want: []bool{false, false},
		},
		{
			name: "aggregation that ignores histograms needs buckets",
			expr: `histogram_count(max(metric))`,
			want: []bool{false},
		},
		{
			name: "comparison above stats function keeps skipping buckets",
			expr: `histogram_count(increase(metric[5m])) == 0`,
			want: []bool{true},
		},
		{
			name: "absent of a comparison needs buckets",
			expr: `absent(metric == metric)`,
			want: []bool{false, false},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expr, err := parser.NewParser(parser.Options{EnableExperimentalFunctions: true}).ParseExpr(tc.expr)
			testutil.Ok(t, err)

			plan, err := NewFromAST(expr, &query.Options{}, PlanOptions{})
			testutil.Ok(t, err)

			optimized, _ := DetectHistogramStatsOptimizer{}.Optimize(plan.Root(), nil)
			testutil.Equals(t, tc.want, histogramStatsDecoding(optimized))
		})
	}
}

func TestDetectHistogramStatsOptimizerHistogramQuantiles(t *testing.T) {
	// histogram_quantiles is not available in the currently pinned Prometheus
	// parser. Build a minimal logical tree directly to check that it needs the
	// buckets of the histograms it reads.
	metric := &VectorSelector{VectorSelector: &parser.VectorSelector{Name: "metric"}}
	root := &FunctionCall{
		Func: parser.Function{Name: "histogram_count"},
		Args: []Node{
			&FunctionCall{
				Func: parser.Function{Name: "histogram_quantiles"},
				Args: []Node{metric, &StringLiteral{Val: "q"}, &NumberLiteral{Val: 0.5}},
			},
		},
	}

	optimized, _ := DetectHistogramStatsOptimizer{}.Optimize(root, nil)
	testutil.Equals(t, []bool{false}, histogramStatsDecoding(optimized))
}

func histogramStatsDecoding(root Node) []bool {
	var got []bool
	Traverse(&root, func(node *Node) {
		vs, ok := (*node).(*VectorSelector)
		if !ok {
			return
		}
		got = append(got, vs.DecodeNativeHistogramStats)
	})
	return got
}
