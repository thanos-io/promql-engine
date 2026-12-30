// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package compute

import (
	"math"

	"github.com/efficientgo/core/errors"
	"github.com/prometheus/prometheus/promql/parser"
)

// BitwiseBinOp evaluates the bitwise operator op (bitand, bitor or bitxor) on
// nonnegative integers that a float64 represents exactly. Like Prometheus, any
// other operand gives NaN instead of being truncated or rounded to an integer.
func BitwiseBinOp(op parser.ItemType, lhs, rhs float64) float64 {
	const maxSafeInteger = 1<<53 - 1
	if lhs < 0 || rhs < 0 || lhs > maxSafeInteger || rhs > maxSafeInteger ||
		math.IsNaN(lhs) || math.IsNaN(rhs) || math.Trunc(lhs) != lhs || math.Trunc(rhs) != rhs {
		return math.NaN()
	}
	l, r := uint64(lhs), uint64(rhs)
	switch op {
	case parser.BITAND:
		return float64(l & r)
	case parser.BITOR:
		return float64(l | r)
	case parser.BITXOR:
		return float64(l ^ r)
	}
	panic(errors.Newf("operator %q is not a bitwise operator", op))
}
