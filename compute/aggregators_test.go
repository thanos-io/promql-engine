// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package compute

import (
	"math"
	"testing"

	"github.com/efficientgo/core/testutil"
)

func TestQuantile(t *testing.T) {
	subnormal := math.SmallestNonzeroFloat64
	cases := []struct {
		name   string
		q      float64
		points []float64
		want   float64
	}{
		{name: "interpolates", q: 0.5, points: []float64{1, 2}, want: 1.5},
		{name: "exact rank next to infinity", q: 0, points: []float64{1, math.Inf(1)}, want: 1},
		{name: "equal subnormal neighbors", q: 0.5, points: []float64{subnormal, subnormal}, want: subnormal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Quantile(tc.q, tc.points)
			testutil.Equals(t, math.Float64bits(tc.want), math.Float64bits(got))
		})
	}
}
