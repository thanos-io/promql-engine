// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package logicalplan

import (
	"github.com/thanos-io/promql-engine/query"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/annotations"
)

// histogramStatsSafeFunctions are the functions that may appear between a
// vector selector and a histogram statistics function without needing the
// histogram buckets, as in Prometheus.
var histogramStatsSafeFunctions = map[string]struct{}{
	// Counter reset detection, where needed, happens in the histogram stats
	// iterator, which still sees the buckets.
	"rate":     {},
	"increase": {},
	"irate":    {},
	"delta":    {},
	"idelta":   {},

	"sum_over_time":         {},
	"avg_over_time":         {},
	"first_over_time":       {},
	"last_over_time":        {},
	"count_over_time":       {},
	"present_over_time":     {},
	"absent_over_time":      {},
	"ts_of_first_over_time": {},
	"ts_of_last_over_time":  {},

	"label_replace":      {},
	"label_join":         {},
	"sort_by_label":      {},
	"sort_by_label_desc": {},

	// info only adds labels from the info series, and passes the histograms
	// through unchanged.
	"info": {},
}

type DetectHistogramStatsOptimizer struct{}

func (DetectHistogramStatsOptimizer) Optimize(plan Node, _ *query.Options) (Node, annotations.Annotations) {
	TraverseWithParents(nil, &plan, func(parents []*Node, node *Node) {
		n, ok := (*node).(*VectorSelector)
		if !ok {
			return
		}
		n.DecodeNativeHistogramStats = canSkipHistogramBuckets(n, parents)
	})
	return plan, nil
}

// canSkipHistogramBuckets reports whether the vector selector n, under the
// given parents (from the root down), only needs histogram statistics. Like
// Prometheus, only nodes known not to look at buckets may appear between the
// selector and a histogram statistics function, so that any new function or
// operator needs buckets by default rather than silently giving wrong results.
func canSkipHistogramBuckets(n *VectorSelector, parents []*Node) bool {
	// timestamp(selector) is planned as a selector that returns sample
	// timestamps, which need no histogram buckets either.
	statsFuncFound := n.SelectTimestamp
	for i := len(parents) - 1; i >= 0; i-- { // Walk backwards up the path.
		if _, ok := (*parents[i]).(*Subquery); ok {
			// If we ever see a subquery in the path, we will not skip the
			// buckets. We need the buckets for correct counter reset
			// detection.
			return false
		}
		if statsFuncFound {
			// Only floats flow above the histogram statistics function, so
			// only subqueries are relevant from here.
			continue
		}
		switch p := (*parents[i]).(type) {
		case *FunctionCall:
			switch p.Func.Name {
			case "histogram_count", "histogram_sum", "histogram_avg", "timestamp", "start_timestamp", "absent":
				// These need only a histogram's count and sum, or no
				// values at all, and return floats.
				statsFuncFound = true
				continue
			}
			if _, ok := histogramStatsSafeFunctions[p.Func.Name]; !ok {
				return false
			}

		case *Aggregation:
			switch p.Op {
			case parser.SUM, parser.AVG, parser.COUNT, parser.GROUP, parser.LIMITK, parser.LIMIT_RATIO:
				// Do nothing.
			default:
				// Notably, count_values uses the string representation of
				// the whole histogram, and the others ignore histograms.
				return false
			}

		case *Binary:
			switch p.Op {
			case parser.MUL, parser.DIV, parser.LAND, parser.LOR, parser.LUNLESS:
				// Do nothing.
			default:
				// Notably, == and != compare the buckets, trimming changes
				// them, and the others drop histograms. Adding or
				// subtracting histograms drops the result on conflicting
				// counter resets, and the stats iterator sets more explicit
				// counter reset hints than full decoding does.
				return false
			}

		case *Parens, *Unary, *StepInvariantExpr, *MatrixSelector, *CheckDuplicateLabels:
			// Do nothing.

		default:
			return false
		}
	}
	return statsFuncFound
}
