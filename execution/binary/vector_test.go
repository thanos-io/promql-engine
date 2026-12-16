// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package binary

import (
	"fmt"
	"testing"

	"github.com/efficientgo/core/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
)

// overwritingJoin returns the operator and the series of a + on() group_left(q) b
// with n distinct q on each side: every pair of a match group gives one of
// only n result labels.
func overwritingJoin(n int) (*vectorOperator, []labels.Labels, []labels.Labels) {
	matching := &parser.VectorMatching{Card: parser.CardManyToOne, On: true, Include: []string{"q"}}
	o := &vectorOperator{
		matching: matching,
		opType:   parser.ADD,
		sigFunc:  signatureFunc(matching.On, matching.MatchingLabels...),
	}
	hc := make([]labels.Labels, n)
	lc := make([]labels.Labels, n)
	for i := range n {
		hc[i] = labels.FromStrings(labels.MetricName, "a", "q", fmt.Sprintf("a%d", i))
		lc[i] = labels.FromStrings(labels.MetricName, "b", "q", fmt.Sprintf("b%d", i))
	}
	return o, hc, lc
}

// TestJoinTablesShareRepeatedResults checks that the pairs of high card series
// that give the same results are shared, so that the join tables grow with
// the results and not with the pairs.
func TestJoinTablesShareRepeatedResults(t *testing.T) {
	o, hc, lc := overwritingJoin(100)
	o.initJoinTables(hc, lc)
	testutil.Equals(t, 100, len(o.series))
	testutil.Equals(t, 100, len(o.pairOutput))
	// The high card series share their pairs: each must be unique per step.
	testutil.Equals(t, 100, len(o.pairTs))
	testutil.Assert(t, o.outputTs == nil)
}

func BenchmarkInitJoinTablesRepeatedResults(b *testing.B) {
	for _, n := range []int{100, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				o, hc, lc := overwritingJoin(n)
				o.initJoinTables(hc, lc)
			}
		})
	}
}
