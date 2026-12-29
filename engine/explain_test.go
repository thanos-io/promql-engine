// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package engine_test

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/thanos-io/promql-engine/api"
	"github.com/thanos-io/promql-engine/engine"
	"github.com/thanos-io/promql-engine/execution/telemetry"
	"github.com/thanos-io/promql-engine/internal/teststorage"
	"github.com/thanos-io/promql-engine/logicalplan"
	"github.com/thanos-io/promql-engine/query"

	"github.com/efficientgo/core/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/storage"
	"github.com/stretchr/testify/require"
)

func TestQueryExplain(t *testing.T) {
	t.Parallel()
	opts := engine.Opts{Timeout: 1 * time.Hour}
	series := storage.MockSeries(
		nil,
		[]int64{240, 270, 300, 600, 630, 660},
		[]float64{1, 2, 3, 4, 5, 6},
		[]string{labels.MetricName, "foo"},
	)

	start := time.Unix(0, 0)
	end := time.Unix(1000, 0)

	// Calculate concurrencyOperators according to max available CPUs.
	totalOperators := runtime.GOMAXPROCS(0) / 2
	var concurrencyOperators []engine.ExplainOutputNode
	for i := range totalOperators {
		concurrencyOperators = append(concurrencyOperators, engine.ExplainOutputNode{
			OperatorName: "[concurrent(buff=2)]", Children: []engine.ExplainOutputNode{
				{OperatorName: fmt.Sprintf("[vectorSelector] {[__name__=\"foo\"]} %d mod %d", i, totalOperators)},
			},
		})
	}

	for _, tc := range []struct {
		query      string
		optimizers []logicalplan.Optimizer
		expected   *engine.ExplainOutputNode
	}{
		{
			query: `time()`,
			expected: &engine.ExplainOutputNode{OperatorName: "[duplicateLabelCheck]", Children: []engine.ExplainOutputNode{
				{
					OperatorName: "[noArgFunction]",
					Children:     nil,
				},
			}},
		},
		{
			query: `foo`,
			expected: &engine.ExplainOutputNode{OperatorName: "[duplicateLabelCheck]", Children: []engine.ExplainOutputNode{
				{OperatorName: "[coalesce]", Children: concurrencyOperators},
			}},
		},
		{
			query: `sum by (job) (foo)`,
			expected: &engine.ExplainOutputNode{
				OperatorName: "[duplicateLabelCheck]",
				Children: []engine.ExplainOutputNode{
					{
						OperatorName: "[concurrent(buff=2)]", Children: []engine.ExplainOutputNode{
							{
								OperatorName: "[aggregate] sum by ([job])", Children: []engine.ExplainOutputNode{
									{
										OperatorName: "[coalesce]",
										Children:     concurrencyOperators,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			query:      `label_replace(label_replace(sum(foo), "a", "1", "foo", "(.*)"), "b", "1", "a", "(.*)")`,
			optimizers: logicalplan.AllOptimizers,
			expected: &engine.ExplainOutputNode{OperatorName: "[duplicateLabelCheck]", Children: []engine.ExplainOutputNode{
				{
					OperatorName: "[relabel] 2 rules", Children: []engine.ExplainOutputNode{
						{
							OperatorName: "[duplicateLabelCheck]", Children: []engine.ExplainOutputNode{
								{
									OperatorName: "[concurrent(buff=2)]", Children: []engine.ExplainOutputNode{
										{
											OperatorName: "[aggregate] sum by ([])", Children: []engine.ExplainOutputNode{
												{OperatorName: "[coalesce]", Children: concurrencyOperators},
											},
										},
									},
								},
							},
						},
					},
				},
			}},
		},
	} {
		{
			t.Run(tc.query, func(t *testing.T) {
				caseOpts := opts
				caseOpts.LogicalOptimizers = tc.optimizers
				ng := engine.New(caseOpts)
				ctx := context.Background()

				var (
					query promql.Query
					err   error
				)

				query, err = ng.NewInstantQuery(ctx, storageWithSeries(series), nil, tc.query, start)
				testutil.Ok(t, err)

				explainableQuery := query.(engine.ExplainableQuery)
				testutil.Equals(t, tc.expected, explainableQuery.Explain())

				query, err = ng.NewRangeQuery(ctx, storageWithSeries(series), nil, tc.query, start, end, 30*time.Second)
				testutil.Ok(t, err)

				explainableQuery = query.(engine.ExplainableQuery)
				testutil.Equals(t, tc.expected, explainableQuery.Explain())
			})
		}
	}
}

func TestQueryAnalyzeOperatorID(t *testing.T) {
	t.Parallel()
	opts := engine.Opts{Timeout: 1 * time.Hour}
	series := storage.MockSeries(
		nil,
		[]int64{240, 270, 300, 600, 630, 660},
		[]float64{1, 2, 3, 4, 5, 6},
		[]string{`__name__`, "foo"},
	)
	start := time.Unix(0, 0)

	for _, tc := range []struct {
		query       string
		expectedIDs []uint64
	}{
		{
			query:       `foo`,
			expectedIDs: []uint64{9607318204070194689},
		},
		{
			query:       `sum by (job) (foo)`,
			expectedIDs: []uint64{17184185013747611877},
		},
		{
			query:       `time()`,
			expectedIDs: nil,
		},
	} {
		t.Run(tc.query, func(t *testing.T) {
			ngOpts := opts
			ngOpts.EnableAnalysis = true
			ng := engine.New(ngOpts)
			ctx := context.Background()
			query, err := ng.NewInstantQuery(ctx, storageWithSeries(series), nil, tc.query, start)
			testutil.Ok(t, err)
			testutil.Ok(t, query.Exec(ctx).Err)

			var ids []uint64
			level := []*engine.AnalyzeOutputNode{query.(engine.ExplainableQuery).Analyze()}
			for len(level) > 0 {
				var next []*engine.AnalyzeOutputNode
				for _, node := range level {
					if node.OperatorID != nil {
						ids = append(ids, *node.OperatorID)
					}
					next = append(next, node.Children...)
				}
				level = next
			}
			testutil.Equals(t, tc.expectedIDs, ids)
		})
	}
}

func assertExecutionTimeNonZero(t *testing.T, got *engine.AnalyzeOutputNode) bool {
	if got != nil {
		if got.OperatorTelemetry.ExecutionTimeTaken() <= 0 {
			t.Errorf("expected non-zero ExecutionTime for Operator, got %s ", got.OperatorTelemetry.ExecutionTimeTaken())
			return false
		}
		for i := range got.Children {
			child := got.Children[i]
			return got.OperatorTelemetry.ExecutionTimeTaken() > 0 && assertExecutionTimeNonZero(t, child)
		}
	}
	return true
}

func assertSeriesExecutionTimeNonZero(t *testing.T, got *engine.AnalyzeOutputNode) bool {
	if got != nil {
		if got.OperatorTelemetry.SeriesExecutionTime() <= 0 {
			t.Errorf("expected non-zero SeriesExecutionTime for Operator, got %s ", got.OperatorTelemetry.SeriesExecutionTime())
			return false
		}
		for i := range got.Children {
			child := got.Children[i]
			return got.OperatorTelemetry.SeriesExecutionTime() > 0 && assertSeriesExecutionTimeNonZero(t, child)
		}
	}
	return true
}

func assertNextExecutionTimeNonZero(t *testing.T, got *engine.AnalyzeOutputNode) bool {
	if got != nil {
		if got.OperatorTelemetry.NextExecutionTime() <= 0 {
			t.Errorf("expected non-zero NextExecutionTime for Operator, got %s ", got.OperatorTelemetry.NextExecutionTime())
			return false
		}
		for i := range got.Children {
			child := got.Children[i]
			return got.OperatorTelemetry.NextExecutionTime() > 0 && assertNextExecutionTimeNonZero(t, child)
		}
	}
	return true
}

// getMaxSeriesCount gets the max series count from the explain output node tree.
func getMaxSeriesCount(got *engine.AnalyzeOutputNode) int {
	maxSeriesCount := 0
	if got != nil {
		maxSeriesCount = got.OperatorTelemetry.MaxSeriesCount()
		for i := range got.Children {
			child := got.Children[i]
			maxSeriesCount = max(maxSeriesCount, getMaxSeriesCount(child))
		}
	}
	return maxSeriesCount
}

func TestQueryAnalyze(t *testing.T) {
	opts := engine.Opts{Timeout: 1 * time.Hour}
	seriesList := []storage.Series{
		storage.MockSeries(
			nil,
			[]int64{240, 270, 300, 600, 630, 660},
			[]float64{1, 2, 3, 4, 5, 6},
			[]string{labels.MetricName, "foo"},
		),
		storage.MockSeries(
			nil,
			[]int64{240, 270, 300, 600, 630, 660},
			[]float64{1, 2, 3, 4, 5, 6},
			[]string{labels.MetricName, "http_requests_total", "pod", "nginx-1"},
		),
		storage.MockSeries(
			nil,
			[]int64{240, 270, 300, 600, 630, 660},
			[]float64{1, 2, 3, 4, 5, 6},
			[]string{labels.MetricName, "http_requests_total", "pod", "nginx-2"},
		),
		storage.MockSeries(
			nil,
			[]int64{240, 270, 300, 600, 630, 660},
			[]float64{1, 2, 3, 4, 5, 6},
			[]string{labels.MetricName, "http_requests_total", "pod", "nginx-3"},
		),
	}

	start := time.Unix(0, 0)
	end := time.Unix(1000, 0)

	for _, tc := range []struct {
		query          string
		maxSeriesCount int
	}{
		{
			query:          `foo`,
			maxSeriesCount: 1,
		},
		{
			query:          `time()`,
			maxSeriesCount: 0,
		},
		{
			query:          `sum by (job) (foo)`,
			maxSeriesCount: 1,
		},
		{
			query:          `rate(http_requests_total[30s]) > bool 0`,
			maxSeriesCount: 3,
		},
	} {
		{
			t.Run(tc.query, func(t *testing.T) {
				t.Parallel()
				ngOpts := opts
				ngOpts.EnableAnalysis = true
				ng := engine.New(ngOpts)
				ctx := context.Background()

				var (
					query promql.Query
					err   error
				)

				query, err = ng.NewInstantQuery(ctx, storageWithSeries(seriesList...), nil, tc.query, start)
				testutil.Ok(t, err)

				queryResults := query.Exec(context.Background())
				testutil.Ok(t, queryResults.Err)

				explainableQuery := query.(engine.ExplainableQuery)

				testutil.Assert(t, assertExecutionTimeNonZero(t, explainableQuery.Analyze()))
				testutil.Assert(t, assertSeriesExecutionTimeNonZero(t, explainableQuery.Analyze()))
				testutil.Assert(t, assertNextExecutionTimeNonZero(t, explainableQuery.Analyze()))

				testutil.Equals(t, tc.maxSeriesCount, getMaxSeriesCount(explainableQuery.Analyze()))

				query, err = ng.NewRangeQuery(ctx, storageWithSeries(seriesList...), nil, tc.query, start, end, 30*time.Second)
				testutil.Ok(t, err)

				queryResults = query.Exec(context.Background())
				testutil.Ok(t, queryResults.Err)

				explainableQuery = query.(engine.ExplainableQuery)
				testutil.Assert(t, assertExecutionTimeNonZero(t, explainableQuery.Analyze()))
				testutil.Assert(t, assertSeriesExecutionTimeNonZero(t, explainableQuery.Analyze()))
				testutil.Assert(t, assertNextExecutionTimeNonZero(t, explainableQuery.Analyze()))
			})
		}
	}
}
func TestAnalyzeOutputNode_Samples(t *testing.T) {
	t.Parallel()
	ng := engine.New(engine.Opts{Timeout: 1 * time.Hour, EnableAnalysis: true, DecodingConcurrency: 2})
	ctx := context.Background()

	load := `load 30s
				http_requests_total{pod="nginx-1"} 1+1x100
				http_requests_total{pod="nginx-2"} 1+1x100`

	tstorage := teststorage.LoadedStorage(t, load)
	defer tstorage.Close()
	minT := tstorage.Head().Meta().MinTime
	maxT := tstorage.Head().Meta().MaxTime

	query, err := ng.NewInstantQuery(ctx, tstorage, nil, "http_requests_total", time.Unix(0, 0))
	testutil.Ok(t, err)
	queryResults := query.Exec(context.Background())
	testutil.Ok(t, queryResults.Err)
	explainableQuery := query.(engine.ExplainableQuery)
	analyzeOutput := explainableQuery.Analyze()
	require.Greater(t, analyzeOutput.PeakSamples(), int64(0))
	require.Greater(t, analyzeOutput.TotalSamples(), int64(0))

	rangeQry, err := ng.NewRangeQuery(
		ctx,
		tstorage,
		promql.NewPrometheusQueryOpts(false, 0, nil),
		"sum(rate(http_requests_total[10m])) by (pod)", // Increase range to 60 minutes
		time.Unix(minT, 0),
		time.Unix(maxT, 0),
		60*time.Second,
	)
	testutil.Ok(t, err)
	queryResults = rangeQry.Exec(context.Background())
	testutil.Ok(t, queryResults.Err)

	explainableQuery = rangeQry.(engine.ExplainableQuery)
	analyzeOutput = explainableQuery.Analyze()
	require.Greater(t, analyzeOutput.PeakSamples(), int64(0))
	require.Greater(t, analyzeOutput.TotalSamples(), int64(0))
	result := renderAnalysisTree(analyzeOutput, 0)
	expected := `[duplicateLabelCheck]: max_series: 2 total_samples: 0 peak_samples: 0
|---[concurrent(buff=2)]: max_series: 2 total_samples: 0 peak_samples: 0
|   |---[aggregate] sum by ([pod]): max_series: 2 total_samples: 0 peak_samples: 0
|   |   |---[duplicateLabelCheck]: max_series: 2 total_samples: 0 peak_samples: 0
|   |   |   |---[coalesce]: max_series: 2 total_samples: 0 peak_samples: 0
|   |   |   |   |---[concurrent(buff=2)]: max_series: 1 total_samples: 0 peak_samples: 0
|   |   |   |   |   |---[matrixSelector] rate({[__name__="http_requests_total"]}[10m0s] 0 mod 2): max_series: 1 total_samples: 1010 peak_samples: 200
|   |   |   |   |---[concurrent(buff=2)]: max_series: 1 total_samples: 0 peak_samples: 0
|   |   |   |   |   |---[matrixSelector] rate({[__name__="http_requests_total"]}[10m0s] 1 mod 2): max_series: 1 total_samples: 1010 peak_samples: 200
`
	require.EqualValues(t, expected, result)
}

func TestAnalyzeNoop(t *testing.T) {
	ng := engine.New(engine.Opts{
		MaxSamples: 1000,
		Timeout:    time.Minute,
		LogicalOptimizers: []logicalplan.Optimizer{
			logicalplan.DistributedExecutionOptimizer{Endpoints: api.NewStaticEndpoints(nil)},
		},
		EnableAnalysis: true,
	})
	qry, err := ng.NewInstantQuery(
		t.Context(),
		storage.QueryableFunc(func(_, _ int64) (storage.Querier, error) {
			return storage.NoopQuerier(), nil
		}),
		promql.NewPrometheusQueryOpts(false, 0, nil),
		"up",
		time.Unix(0, 0),
	)
	require.NoError(t, err)
	defer qry.Close()

	result := qry.Exec(t.Context())
	require.NoError(t, result.Err)
	require.Empty(t, result.Value)

	analysis := qry.(engine.ExplainableQuery).Analyze()
	require.NotNil(t, analysis)
	require.Equal(t, "[noop]", analysis.OperatorTelemetry.String())
	require.Zero(t, analysis.TotalSamples())
	require.Zero(t, analysis.PeakSamples())
}

func renderAnalysisTree(node *engine.AnalyzeOutputNode, level int) string {
	var result strings.Builder

	totalSamples := int64(0)
	seriesCount := node.OperatorTelemetry.MaxSeriesCount()
	samples := node.OperatorTelemetry.Samples()
	if samples != nil {
		totalSamples = samples.TotalSamples
	}

	peakSamples := int64(0)
	if samples != nil {
		peakSamples = int64(samples.PeakSamples)
	}

	if level > 0 {
		result.WriteString(strings.Repeat("|   ", level-1) + "|---")
	}

	result.WriteString(fmt.Sprintf("%s: max_series: %d total_samples: %d peak_samples: %d\n", node.OperatorTelemetry.String(), seriesCount, totalSamples, peakSamples))
	for _, child := range node.Children {
		result.WriteString(renderAnalysisTree(child, level+1))
	}

	return result.String()
}

func TestAnalyzPeak(t *testing.T) {
	t.Parallel()
	ng := engine.New(engine.Opts{Timeout: 1 * time.Hour, EnableAnalysis: true, DecodingConcurrency: 2})
	ctx := context.Background()
	load := `load 30s
				http_requests_total{pod="nginx-1"} 1+1x100
				http_requests_total{pod="nginx-2"} 1+1x100`

	tstorage := teststorage.LoadedStorage(t, load)
	defer tstorage.Close()
	minT := tstorage.Head().Meta().MinTime
	maxT := tstorage.Head().Meta().MaxTime

	query, err := ng.NewInstantQuery(ctx, tstorage, nil, "http_requests_total", time.Unix(0, 0))
	testutil.Ok(t, err)
	queryResults := query.Exec(context.Background())
	testutil.Ok(t, queryResults.Err)
	explainableQuery := query.(engine.ExplainableQuery)
	analyzeOutput := explainableQuery.Analyze()
	require.Greater(t, analyzeOutput.PeakSamples(), int64(0))
	require.Greater(t, analyzeOutput.TotalSamples(), int64(0))

	rangeQry, err := ng.NewRangeQuery(
		ctx,
		tstorage,
		promql.NewPrometheusQueryOpts(false, 0, nil),
		"sum(rate(http_requests_total[10m])) by (pod)",
		time.Unix(minT, 0),
		time.Unix(maxT, 0),
		60*time.Second,
	)
	testutil.Ok(t, err)
	queryResults = rangeQry.Exec(context.Background())
	testutil.Ok(t, queryResults.Err)

	explainableQuery = rangeQry.(engine.ExplainableQuery)
	analyzeOutput = explainableQuery.Analyze()

	t.Logf("value of peak = %v", analyzeOutput.PeakSamples())
	require.Equal(t, int64(200), analyzeOutput.PeakSamples())

	result := renderAnalysisTree(analyzeOutput, 0)
	expected := `[duplicateLabelCheck]: max_series: 2 total_samples: 0 peak_samples: 0
|---[concurrent(buff=2)]: max_series: 2 total_samples: 0 peak_samples: 0
|   |---[aggregate] sum by ([pod]): max_series: 2 total_samples: 0 peak_samples: 0
|   |   |---[duplicateLabelCheck]: max_series: 2 total_samples: 0 peak_samples: 0
|   |   |   |---[coalesce]: max_series: 2 total_samples: 0 peak_samples: 0
|   |   |   |   |---[concurrent(buff=2)]: max_series: 1 total_samples: 0 peak_samples: 0
|   |   |   |   |   |---[matrixSelector] rate({[__name__="http_requests_total"]}[10m0s] 0 mod 2): max_series: 1 total_samples: 1010 peak_samples: 200
|   |   |   |   |---[concurrent(buff=2)]: max_series: 1 total_samples: 0 peak_samples: 0
|   |   |   |   |   |---[matrixSelector] rate({[__name__="http_requests_total"]}[10m0s] 1 mod 2): max_series: 1 total_samples: 1010 peak_samples: 200
`
	require.EqualValues(t, expected, result)
}

func TestQueryStatsRepeatedCalls(t *testing.T) {
	t.Parallel()

	storage := teststorage.LoadedStorage(t, `load 15s
	    http_requests_total{pod="nginx-1"} 1+2x1000`)
	defer storage.Close()

	for _, query := range []string{
		`sum(rate(http_requests_total[1m]))`,
		`sum_over_time(http_requests_total[5m:1m] @ 1800)`,
	} {
		t.Run(query, func(t *testing.T) {
			ctx := context.Background()
			ng := engine.New(engine.Opts{
				Timeout:            time.Minute,
				MaxSamples:         math.MaxInt64,
				EnablePerStepStats: true,
				EnableAnalysis:     true,
			})
			qry, err := ng.NewRangeQuery(ctx, storage, nil, query, time.Unix(0, 0), time.Unix(600, 0), time.Minute)
			testutil.Ok(t, err)
			testutil.Ok(t, qry.Exec(ctx).Err)

			first := qry.Stats().Samples
			firstPerStep := slices.Clone(first.TotalSamplesPerStep)
			firstTotal := first.TotalSamples

			for range 2 {
				again := qry.Stats().Samples
				testutil.Equals(t, firstTotal, again.TotalSamples)
				testutil.Equals(t, firstPerStep, again.TotalSamplesPerStep)
			}

			// Analyze followed by Stats must not change the numbers either.
			if analyzable, ok := qry.(engine.ExplainableQuery); ok {
				_ = analyzable.Analyze()
				testutil.Equals(t, firstPerStep, qry.Stats().Samples.TotalSamplesPerStep)
			}
		})
	}
}

func TestQueryStatsStepInvariantTotalWithoutPerStepStats(t *testing.T) {
	t.Parallel()

	storage := teststorage.LoadedStorage(t, `load 15s
	    http_requests_total{pod="nginx-1"} 1+2x1000`)
	defer storage.Close()

	query := `sum_over_time(http_requests_total[5m:1m] @ 1800)`
	totals := make(map[bool]int64)
	for _, perStep := range []bool{true, false} {
		ctx := context.Background()
		ng := engine.New(engine.Opts{
			Timeout:            time.Minute,
			MaxSamples:         math.MaxInt64,
			EnablePerStepStats: perStep,
			EnableAnalysis:     true,
		})
		qry, err := ng.NewRangeQuery(ctx, storage, nil, query, time.Unix(0, 0), time.Unix(600, 0), time.Minute)
		testutil.Ok(t, err)
		testutil.Ok(t, qry.Exec(ctx).Err)
		totals[perStep] = qry.Stats().Samples.TotalSamples
	}

	testutil.Assert(t, totals[true] > 0, "expected samples to be counted")
	testutil.Equals(t, totals[true], totals[false])

	// An instant query counts the invariant samples once.
	ng := engine.New(engine.Opts{Timeout: time.Minute, MaxSamples: math.MaxInt64, EnableAnalysis: true})
	qry, err := ng.NewInstantQuery(context.Background(), storage, nil, query, time.Unix(600, 0))
	testutil.Ok(t, err)
	testutil.Ok(t, qry.Exec(context.Background()).Err)
	testutil.Equals(t, int64(5), qry.Stats().Samples.TotalSamples)
}

// stepInvariantTotals returns the total samples of every step invariant node in the tree, in tree order.
func stepInvariantTotals(node *engine.AnalyzeOutputNode) []int64 {
	var totals []int64
	if node.OperatorTelemetry.String() == "[stepInvariant]" {
		totals = append(totals, node.TotalSamples())
	}
	for _, child := range node.Children {
		totals = append(totals, stepInvariantTotals(child)...)
	}
	return totals
}

func analyzeRangeQuery(t *testing.T, storage storage.Queryable, query string, perStep bool) *engine.AnalyzeOutputNode {
	t.Helper()

	ctx := context.Background()
	ng := engine.New(engine.Opts{
		Timeout:            time.Minute,
		MaxSamples:         math.MaxInt64,
		EnablePerStepStats: perStep,
		EnableAnalysis:     true,
	})
	qry, err := ng.NewRangeQuery(ctx, storage, nil, query, time.Unix(0, 0), time.Unix(600, 0), time.Minute)
	testutil.Ok(t, err)
	testutil.Ok(t, qry.Exec(ctx).Err)
	return qry.(engine.ExplainableQuery).Analyze()
}

func TestAnalyzeStepInvariantInsideSubqueryUsesOwnStepCount(t *testing.T) {
	t.Parallel()

	storage := teststorage.LoadedStorage(t, `load 15s
	    http_requests_total{pod="nginx-1"} 1+2x1000`)
	defer storage.Close()

	// The subquery is evaluated over -5m..10m at a 1m resolution, which is 16 steps,
	// while the outer range query has 11 steps.
	for _, perStep := range []bool{true, false} {
		node := analyzeRangeQuery(t, storage, `max_over_time((http_requests_total @ 100)[5m:1m])`, perStep)
		testutil.Equals(t, []int64{16}, stepInvariantTotals(node))
	}
}

func TestAnalyzeStepInvariantOutsideSubqueryUsesQuerySteps(t *testing.T) {
	t.Parallel()

	storage := teststorage.LoadedStorage(t, `load 15s
	    http_requests_total{pod="nginx-1"} 1+2x1000`)
	defer storage.Close()

	// One step invariant node sits inside a subquery (16 steps) and one outside of it (11 steps).
	query := `max_over_time(sum(http_requests_total @ 100)[5m:1m]) + sum(http_requests_total @ 50)`
	for _, perStep := range []bool{true, false} {
		node := analyzeRangeQuery(t, storage, query, perStep)
		testutil.Equals(t, []int64{16, 11}, stepInvariantTotals(node))
	}
}

type testStringer string

func (s testStringer) String() string { return string(s) }

func TestAnalyzePerStepWithLongerChildDoesNotPanic(t *testing.T) {
	t.Parallel()

	newNode := func(name string, steps int, children ...*engine.AnalyzeOutputNode) *engine.AnalyzeOutputNode {
		opts := &query.Options{
			Start:              time.Unix(0, 0),
			End:                time.Unix(int64(steps-1)*60, 0),
			Step:               time.Minute,
			EnablePerStepStats: true,
			EnableAnalysis:     true,
		}
		tm := telemetry.NewTrackedTelemetry(testStringer(name), opts, &logicalplan.VectorSelector{})
		return &engine.AnalyzeOutputNode{OperatorTelemetry: tm, Children: children}
	}

	// The child was created with more steps than its parent, so its per-step slice is longer.
	child := newNode("child", 5)
	for i := range child.OperatorTelemetry.Samples().TotalSamplesPerStep {
		child.OperatorTelemetry.Samples().TotalSamplesPerStep[i] = 1
	}
	parent := newNode("parent", 2, child)
	testutil.Equals(t, 5, len(child.OperatorTelemetry.Samples().TotalSamplesPerStep))
	testutil.Equals(t, 2, len(parent.OperatorTelemetry.Samples().TotalSamplesPerStep))

	// Only the steps the parent has are aggregated.
	testutil.Equals(t, []int64{1, 1}, parent.TotalSamplesPerStep())
}
