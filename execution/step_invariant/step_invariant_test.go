// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package step_invariant_test

import (
	"testing"
	"time"

	"github.com/thanos-io/promql-engine/execution/step_invariant"
	"github.com/thanos-io/promql-engine/execution/telemetry"
	"github.com/thanos-io/promql-engine/logicalplan"
	"github.com/thanos-io/promql-engine/query"

	"github.com/efficientgo/core/testutil"
)

func TestStepInvariantTelemetryStepCount(t *testing.T) {
	t.Parallel()

	opts := &query.Options{
		Start:          time.Unix(0, 0),
		End:            time.Unix(600, 0),
		Step:           time.Minute,
		EnableAnalysis: true,
	}

	for name, tc := range map[string]struct {
		expr     logicalplan.Node
		expected int
	}{
		// The result is cached and repeated at every step.
		"vector selector": {expr: &logicalplan.VectorSelector{VectorSelector: nil}, expected: 11},
		// The result is passed through once, so it is not repeated per step.
		"matrix selector": {expr: &logicalplan.MatrixSelector{}, expected: 1},
		"subquery":        {expr: &logicalplan.Subquery{}, expected: 1},
	} {
		t.Run(name, func(t *testing.T) {
			op, err := step_invariant.NewStepInvariantOperator(nil, tc.expr, opts)
			testutil.Ok(t, err)

			tm, ok := op.(*telemetry.Operator)
			testutil.Assert(t, ok, "expected a telemetry operator")
			counter, ok := tm.OperatorTelemetry.(telemetry.StepCounter)
			testutil.Assert(t, ok, "expected a step counter")
			testutil.Equals(t, tc.expected, counter.TotalSteps())
		})
	}
}
