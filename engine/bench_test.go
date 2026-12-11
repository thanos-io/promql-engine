// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package engine_test

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanos-io/promql-engine/engine"
	"github.com/thanos-io/promql-engine/internal/teststorage"
	"github.com/thanos-io/promql-engine/logicalplan"

	"github.com/efficientgo/core/testutil"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
)

func BenchmarkChunkDecoding(b *testing.B) {
	storage := setupStorage(b, 1000, 3, 720)
	defer storage.Close()

	ctx := context.Background()
	start := time.Unix(0, 0)
	end := start.Add(6 * time.Hour)
	step := time.Second * 30

	querier, err := storage.Querier(start.UnixMilli(), end.UnixMilli())
	testutil.Ok(b, err)

	matcher, err := labels.NewMatcher(labels.MatchEqual, labels.MetricName, "http_requests_total")
	testutil.Ok(b, err)

	b.Run("iterate by series", func(b *testing.B) {
		b.ResetTimer()
		for b.Loop() {
			numIterations := 0

			ss := querier.Select(ctx, false, nil, matcher)
			series := make([]chunkenc.Iterator, 0)
			for ss.Next() {
				series = append(series, ss.At().Iterator(nil))
			}
			for i := range series {
				for ts := start.UnixMilli(); ts <= end.UnixMilli(); ts += step.Milliseconds() {
					numIterations++
					if val := series[i].Seek(ts); val == chunkenc.ValNone {
						break
					}
				}
			}
		}
	})
	b.Run("iterate by time", func(b *testing.B) {
		b.ResetTimer()
		for b.Loop() {
			numIterations := 0
			ss := querier.Select(ctx, false, nil, matcher)
			series := make([]chunkenc.Iterator, 0)
			for ss.Next() {
				series = append(series, ss.At().Iterator(nil))
			}
			stepCount := 10
			ts := start.UnixMilli()
			for ts <= end.UnixMilli() {
				for i := range series {
					seriesTs := ts
					for currStep := 0; currStep < stepCount && seriesTs <= end.UnixMilli(); currStep++ {
						numIterations++
						if valType := series[i].Seek(seriesTs); valType == chunkenc.ValNone {
							break
						}
						seriesTs += step.Milliseconds()
					}
				}
				ts += step.Milliseconds() * int64(stepCount)
			}
		}
	})
}

func BenchmarkSingleQuery(b *testing.B) {

	memProfileRate := runtime.MemProfileRate
	runtime.MemProfileRate = 0

	test := setupStorage(b, 5000, 3, 720)
	defer test.Close()

	start := time.Unix(0, 0)
	end := start.Add(6 * time.Hour)
	step := time.Second * 30

	query := "sum(rate(http_requests_total[2m]))"
	opts := engine.Opts{
		Timeout:           100 * time.Second,
		SelectorBatchSize: 256,
	}
	b.ReportAllocs()

	runtime.MemProfileRate = memProfileRate
	for b.Loop() {
		result := executeRangeQuery(b, query, test, start, end, step, opts)
		testutil.Ok(b, result.Err)
	}
}

func BenchmarkRangeQuery(b *testing.B) {
	samplesPerHour := 60 * 2
	sixHourDataset := setupStorage(b, 1000, 3, 6*samplesPerHour)
	defer sixHourDataset.Close()

	/*
		largeSixHourDataset := setupStorage(b, 10000, 10, 6*samplesPerHour)
		defer largeSixHourDataset.Close()

		sevenDaysAndTwoHoursDataset := setupStorage(b, 1000, 3, (7*24+2)*samplesPerHour)
		defer sevenDaysAndTwoHoursDataset.Close()
	*/

	start := time.Unix(0, 0)
	end := start.Add(2 * time.Hour)
	step := time.Second * 30

	cases := []struct {
		name    string
		query   string
		step    time.Duration
		storage *teststorage.TestStorage
	}{
		{
			name:    "vector selector",
			query:   `http_requests_total`,
			storage: sixHourDataset,
		},
		{
			name:    "sum",
			query:   `sum(http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "sum by pod",
			query:   `sum by (pod) (http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "topk",
			query:   `topk(2, http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "bottomk",
			query:   `bottomk(2, http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "limitk",
			query:   `limitk(2, http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "limit_ratio",
			query:   `limit_ratio(0.2, http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "rate",
			query:   `rate(http_requests_total[1m])`,
			storage: sixHourDataset,
		},
		{
			name:    "rate with longer window",
			query:   `rate(http_requests_total[10m])`,
			storage: sixHourDataset,
			step:    5 * time.Minute,
		},
		{
			name:    "subquery",
			query:   `sum_over_time(rate(http_requests_total[1m])[10m:1m])`,
			storage: sixHourDataset,
		},
		/*
			{
				name:    "rate with large range selection",
				query:   "rate(http_requests_total[7d])",
				storage: sevenDaysAndTwoHoursDataset,
			},
			{
				name:    "rate with large number of series, 1m range",
				query:   "rate(http_requests_total[1m])",
				storage: largeSixHourDataset,
			},
			{
				name:    "rate with large number of series, 5m range",
				query:   "rate(http_requests_total[5m])",
				storage: largeSixHourDataset,
			},
		*/
		{
			name:    "sum rate",
			query:   `sum(rate(http_requests_total[1m]))`,
			storage: sixHourDataset,
		},
		{
			name:    "sum by rate",
			query:   `sum by (pod) (rate(http_requests_total[1m]))`,
			storage: sixHourDataset,
		},
		{
			name:    "quantile with variable parameter",
			query:   `quantile by (pod) (scalar(min(http_requests_total)), http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "binary operation with one to one",
			query:   `http_requests_total{container="c1"} / ignoring (container) http_responses_total`,
			storage: sixHourDataset,
		},
		{
			name:    "binary operation with many to one",
			query:   `http_requests_total / on (pod) group_left () http_responses_total`,
			storage: sixHourDataset,
		},
		{
			name:    "binary operation with vector and scalar",
			query:   `http_requests_total * 10`,
			storage: sixHourDataset,
		},
		{
			name:    "unary negation",
			query:   `-http_requests_total`,
			storage: sixHourDataset,
		},
		{
			name:    "vector and scalar comparison",
			query:   `http_requests_total > 10`,
			storage: sixHourDataset,
		},
		{
			name:    "positive offset vector",
			query:   `http_requests_total offset 5m`,
			storage: sixHourDataset,
		},
		{
			name:    "at modifier ",
			query:   `http_requests_total @ 600.000`,
			storage: sixHourDataset,
		},
		{
			name:    "at modifier with positive offset vector",
			query:   `http_requests_total @ 600.000 offset 5m`,
			storage: sixHourDataset,
		},
		{
			name:    "clamp",
			query:   `clamp(http_requests_total, 5, 10)`,
			storage: sixHourDataset,
		},
		{
			name:    "clamp_min",
			query:   `clamp_min(http_requests_total, 10)`,
			storage: sixHourDataset,
		},
		{
			name:    "complex func query",
			query:   `clamp(1 - http_requests_total, 10 - 5, 10)`,
			storage: sixHourDataset,
		},
		{
			name:    "func within func query",
			query:   `clamp(irate(http_requests_total[30s]), 10 - 5, 10)`,
			storage: sixHourDataset,
		},
		{
			name:    "aggr within func query",
			query:   `clamp(rate(http_requests_total[30s]), 10 - 5, 10)`,
			storage: sixHourDataset,
		},
		{
			name:    "histogram_quantile",
			query:   `histogram_quantile(0.9, http_response_seconds_bucket)`,
			storage: sixHourDataset,
		},
		{
			name:    "sort",
			query:   `sort(http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "sort_desc",
			query:   `sort_desc(http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "absent and exists",
			query:   `absent(http_requests_total)`,
			storage: sixHourDataset,
		},
		{
			name:    "absent and doesnt exist",
			query:   `absent(nonexistent)`,
			storage: sixHourDataset,
		},
		{
			name:    "double exponential smoothing",
			query:   `double_exponential_smoothing(http_requests_total[1m], 0.1, 0.1)`,
			storage: sixHourDataset,
		},
		// over_time functions
		{
			name:    "count_over_time_5m",
			query:   `count_over_time(http_requests_total[5m])`,
			storage: sixHourDataset,
		},
		{
			name:    "count_over_time_1h",
			query:   `count_over_time(http_requests_total[1h])`,
			storage: sixHourDataset,
		},
		{
			name:    "count_over_time_6h",
			query:   `count_over_time(http_requests_total[6h])`,
			storage: sixHourDataset,
		},
		{
			name:    "sum_over_time_5m",
			query:   `sum_over_time(http_requests_total[5m])`,
			storage: sixHourDataset,
		},
		{
			name:    "sum_over_time_1h",
			query:   `sum_over_time(http_requests_total[1h])`,
			storage: sixHourDataset,
		},
		{
			name:    "sum_over_time_6h",
			query:   `sum_over_time(http_requests_total[6h])`,
			storage: sixHourDataset,
		},

		{
			name:    "avg_over_time_5m",
			query:   `avg_over_time(http_requests_total[5m])`,
			storage: sixHourDataset,
		},
		{
			name:    "avg_over_time_1h",
			query:   `avg_over_time(http_requests_total[1h])`,
			storage: sixHourDataset,
		},
		{
			name:    "avg_over_time_6h",
			query:   `avg_over_time(http_requests_total[6h])`,
			storage: sixHourDataset,
		},
		{
			name:    "min_over_time_5m",
			query:   `min_over_time(http_requests_total[5m])`,
			storage: sixHourDataset,
		},
		{
			name:    "min_over_time_1h",
			query:   `min_over_time(http_requests_total[1h])`,
			storage: sixHourDataset,
		},
		{
			name:    "min_over_time_6h",
			query:   `min_over_time(http_requests_total[6h])`,
			storage: sixHourDataset,
		},
		{
			name:    "max_over_time_5m",
			query:   `max_over_time(http_requests_total[5m])`,
			storage: sixHourDataset,
		},
		{
			name:    "max_over_time_1h",
			query:   `max_over_time(http_requests_total[1h])`,
			storage: sixHourDataset,
		},
		{
			name:    "max_over_time_6h",
			query:   `max_over_time(http_requests_total[6h])`,
			storage: sixHourDataset,
		},
		{
			name:    "stddev_over_time_5m",
			query:   `stddev_over_time(http_requests_total[5m])`,
			storage: sixHourDataset,
		},
		{
			name:    "stddev_over_time_1h",
			query:   `stddev_over_time(http_requests_total[1h])`,
			storage: sixHourDataset,
		},
		{
			name:    "stddev_over_time_6h",
			query:   `stddev_over_time(http_requests_total[6h])`,
			storage: sixHourDataset,
		},
		{
			name:    "stdvar_over_time",
			query:   `stdvar_over_time(http_requests_total[5m])`,
			storage: sixHourDataset,
		},
		{
			name:    "last_over_time",
			query:   `last_over_time(http_requests_total[5m])`,
			storage: sixHourDataset,
		},
		{
			name:    "present_over_time",
			query:   `present_over_time(http_requests_total[5m])`,
			storage: sixHourDataset,
		},
	}

	opts := engine.Opts{
		Logger:            nil,
		Reg:               nil,
		MaxSamples:        50000000,
		Timeout:           100 * time.Second,
		SelectorBatchSize: 256,
	}

	for _, tc := range cases {
		testStep := step
		if tc.step != 0 {
			testStep = tc.step
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.Run("old_engine", func(b *testing.B) {

				promEngine := promql.NewEngine(prometheusEngineOpts(opts))

				b.ResetTimer()
				b.ReportAllocs()
				for b.Loop() {
					qry, err := promEngine.NewRangeQuery(context.Background(), tc.storage, nil, tc.query, start, end, testStep)
					testutil.Ok(b, err)

					oldResult := qry.Exec(context.Background())
					testutil.Ok(b, oldResult.Err)
				}
			})
			b.Run("new_engine", func(b *testing.B) {
				b.ResetTimer()
				b.ReportAllocs()

				for b.Loop() {
					newResult := executeRangeQuery(b, tc.query, tc.storage, start, end, testStep, opts)
					testutil.Ok(b, newResult.Err)
				}
			})
		})
	}
}

func BenchmarkJoinQueries(b *testing.B) {
	samplesPerHour := 60 * 2
	sixHourDataset := setupStorage(b, 1000, 3, 6*samplesPerHour)
	defer sixHourDataset.Close()

	start := time.Unix(0, 0)
	end := start.Add(2 * time.Hour)
	step := time.Second * 30
	instantTime := start.Add(6 * time.Hour)

	cases := []struct {
		name  string
		query string
	}{
		// Vector selector joins (no aggregation, no range function)
		{name: "vs two-way", query: `http_requests_total * http_responses_total`},
		{name: "vs three-way chain", query: `http_requests_total * http_responses_total * http_requests_total`},
		{name: "vs four-way chain", query: `http_requests_total * http_responses_total * http_requests_total * http_responses_total`},

		// Matrix selector / rate joins
		{name: "ms two-way rate", query: `sum(rate(http_requests_total[5m])) / sum(rate(http_responses_total[5m]))`},
		{name: "ms three-way rate chain", query: `
  sum(rate(http_requests_total[5m])) / sum(rate(http_responses_total[5m]))
+
  sum(rate(http_requests_total[5m]))`},
		{name: "ms four-way rate balanced", query: `
  (sum(rate(http_requests_total[5m])) + sum(rate(http_responses_total[5m])))
/
  (sum(rate(http_requests_total[5m])) - sum(rate(http_responses_total[5m])))`},

		// Aggregation joins
		{name: "agg two-way sum_over_sum", query: `sum(http_requests_total) / sum(http_responses_total)`},
		{name: "agg three-way chain", query: `sum(http_requests_total) / sum(http_responses_total) + sum(http_requests_total)`},
		{name: "agg four-way balanced", query: `
  (sum by (pod) (http_requests_total) + sum by (pod) (http_responses_total))
/
  (sum by (pod) (http_requests_total) - sum by (pod) (http_responses_total))`},

		// Set operations
		{name: "unless", query: `http_requests_total unless on (pod) http_responses_total`},
	}

	baseOpts := engine.Opts{
		EngineOpts: promql.EngineOpts{
			Logger:               nil,
			Reg:                  nil,
			MaxSamples:           50000000,
			Timeout:              100 * time.Second,
			EnableAtModifier:     true,
			EnableNegativeOffset: true,
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			// Range query benchmarks
			b.Run("range/mode=default", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					newResult := executeRangeQuery(b, tc.query, sixHourDataset, start, end, step, baseOpts)
					testutil.Ok(b, newResult.Err)
				}
			})
			b.Run("range/mode=materialized", func(b *testing.B) {
				matOpts := baseOpts
				matOpts.EnableMaterialization = true
				b.ReportAllocs()
				for b.Loop() {
					newResult := executeRangeQuery(b, tc.query, sixHourDataset, start, end, step, matOpts)
					testutil.Ok(b, newResult.Err)
				}
			})
			// Instant queries do not materialize, so there is one mode to measure.
			b.Run("instant", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					ng := engine.New(baseOpts)
					qry, err := ng.NewInstantQuery(context.Background(), sixHourDataset, nil, tc.query, instantTime)
					testutil.Ok(b, err)
					res := qry.Exec(context.Background())
					testutil.Ok(b, res.Err)
				}
			})
		})
	}
}

func BenchmarkNativeHistograms(b *testing.B) {
	storage := teststorage.New(b)
	defer storage.Close()

	app := storage.Appender(context.TODO())
	testutil.Ok(b, generateNativeHistogramSeries(app, 3000, false))
	testutil.Ok(b, app.Commit())

	start := time.Unix(0, 0)
	end := start.Add(2 * time.Hour)
	step := time.Second * 30

	cases := []struct {
		name  string
		query string
		step  time.Duration
	}{
		{
			name:  "selector",
			query: `native_histogram_series`,
		},
		{
			name:  "sum",
			query: `sum(native_histogram_series)`,
		},
		{
			name:  "rate",
			query: `rate(native_histogram_series[1m])`,
		},
		{
			name:  "rate with longer window",
			query: `rate(native_histogram_series[10m])`,
			step:  5 * time.Minute,
		},
		{
			name:  "sum rate",
			query: `sum(rate(native_histogram_series[1m]))`,
		},
		{
			name:  "histogram_sum",
			query: `histogram_sum(native_histogram_series)`,
		},
		{
			name:  "histogram_count with rate",
			query: `histogram_count(rate(native_histogram_series[1m]))`,
		},
		{
			name:  "histogram_count",
			query: `histogram_count(native_histogram_series)`,
		},
		{
			name:  "histogram_count with sum and rate",
			query: `histogram_count(sum(rate(native_histogram_series[1m])))`,
		},
		{
			name:  "histogram_avg",
			query: `histogram_avg(native_histogram_series)`,
		},
		{
			name:  "histogram_avg with sum and rate",
			query: `histogram_avg(sum(rate(native_histogram_series[1m])))`,
		},
		{
			name:  "histogram_quantile",
			query: `histogram_quantile(0.9, sum(native_histogram_series))`,
		},
		{
			name:  "histogram scalar binop",
			query: `sum(native_histogram_series * 60)`,
		},
		{
			name:  "histogram_stdvar",
			query: `histogram_stdvar(native_histogram_series)`,
		},
		{
			name:  "histogram_stddev",
			query: `histogram_stddev(native_histogram_series)`,
		},
	}

	opts := engine.Opts{
		Logger:     nil,
		Reg:        nil,
		MaxSamples: 50000000,
		Timeout:    100 * time.Second,
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			testStep := step
			if tc.step != 0 {
				testStep = tc.step
			}
			b.Run("old_engine", func(b *testing.B) {
				engine := promql.NewEngine(prometheusEngineOpts(opts))

				b.ResetTimer()
				b.ReportAllocs()
				for b.Loop() {
					qry, err := engine.NewRangeQuery(context.Background(), storage, nil, tc.query, start, end, testStep)
					testutil.Ok(b, err)

					oldResult := qry.Exec(context.Background())
					testutil.Ok(b, oldResult.Err)
				}
			})
			b.Run("new_engine", func(b *testing.B) {
				b.ResetTimer()
				b.ReportAllocs()

				for b.Loop() {
					ng := engine.New(opts)

					qry, err := ng.NewRangeQuery(context.Background(), storage, nil, tc.query, start, end, testStep)
					testutil.Ok(b, err)

					newResult := qry.Exec(context.Background())
					testutil.Ok(b, newResult.Err)
				}
			})
		})
	}
}

func BenchmarkInstantQuery(b *testing.B) {
	storage := setupStorage(b, 1000, 3, 720)
	defer storage.Close()

	// 6 hour dataset at 30s intervals for long range queries
	sixHourStorage := setupStorage(b, 1000, 3, 6*60*2)
	defer sixHourStorage.Close()

	queryTime := time.Unix(50, 0)
	sixHourQueryTime := time.Unix(6*60*60, 0) // End of 6h dataset

	cases := []struct {
		name  string
		query string
	}{
		{
			name:  "vector selector",
			query: `http_requests_total`,
		},
		{
			name:  "count",
			query: `count(http_requests_total)`,
		},
		{
			name:  "count_values",
			query: `count_values("val", http_requests_total)`,
		},
		{
			name:  "round",
			query: `round(http_requests_total)`,
		},
		{
			name:  "round with argument",
			query: `round(http_requests_total, 0.5)`,
		},
		{
			name:  "avg",
			query: `avg(http_requests_total)`,
		},
		{
			name:  "sum",
			query: `sum(http_requests_total)`,
		},
		{
			name:  "sum by pod",
			query: `sum by (pod) (http_requests_total)`,
		},
		{
			name:  "rate",
			query: `rate(http_requests_total[1m])`,
		},
		{
			name:  "rate with long window",
			query: `rate(http_requests_total[1h])`,
		},
		{
			name:  "sum rate",
			query: `sum(rate(http_requests_total[1m]))`,
		},
		{
			name:  "sum by rate",
			query: `sum by (pod) (rate(http_requests_total[1m]))`,
		},
		{
			name:  "binary operation with many to one",
			query: `http_requests_total / on (pod) group_left () http_responses_total`,
		},
		{
			name:  "unary negation",
			query: `-http_requests_total`,
		},
		{
			name:  "vector and scalar comparison",
			query: `http_requests_total > 10`,
		},
		{
			name:  "sort",
			query: `sort(http_requests_total)`,
		},
		{
			name:  "sort_desc",
			query: `sort_desc(http_requests_total)`,
		},
		{
			name:  "subquery sum_over_time",
			query: `sum_over_time(count(http_requests_total)[1h:10s])`,
		},
		{
			name:  "double exponential smoothing",
			query: `double_exponential_smoothing(http_requests_total[1m], 0.1, 0.1)`,
		},
	}

	// Long range instant query cases - these benefit from OverTimeBuffer
	longRangeCases := []struct {
		name  string
		query string
	}{
		{
			name:  "count_over_time 6h",
			query: `count_over_time(http_requests_total[6h])`,
		},
		{
			name:  "sum_over_time 6h",
			query: `sum_over_time(http_requests_total[6h])`,
		},
		{
			name:  "avg_over_time 6h",
			query: `avg_over_time(http_requests_total[6h])`,
		},
		{
			name:  "min_over_time 6h",
			query: `min_over_time(http_requests_total[6h])`,
		},
		{
			name:  "max_over_time 6h",
			query: `max_over_time(http_requests_total[6h])`,
		},
		{
			name:  "stddev_over_time 6h",
			query: `stddev_over_time(http_requests_total[6h])`,
		},
		{
			name:  "stdvar_over_time 6h",
			query: `stdvar_over_time(http_requests_total[6h])`,
		},
		{
			name:  "present_over_time 6h",
			query: `present_over_time(http_requests_total[6h])`,
		},
		{
			name:  "last_over_time 6h",
			query: `last_over_time(http_requests_total[6h])`,
		},
	}

	for _, tc := range longRangeCases {
		b.Run(tc.name, func(b *testing.B) {
			b.Run("new_engine", func(b *testing.B) {
				ng := engine.New(engine.Opts{
					Timeout:           100 * time.Second,
					SelectorBatchSize: 256,
				})
				b.ResetTimer()
				b.ReportAllocs()

				for b.Loop() {
					qry, err := ng.NewInstantQuery(context.Background(), sixHourStorage, nil, tc.query, sixHourQueryTime)
					testutil.Ok(b, err)

					res := qry.Exec(context.Background())
					testutil.Ok(b, res.Err)
				}
			})
		})
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.Run("old_engine", func(b *testing.B) {
				opts := engine.Opts{
					Logger:     nil,
					Reg:        nil,
					MaxSamples: 50000000,
					Timeout:    100 * time.Second,
				}
				engine := promql.NewEngine(prometheusEngineOpts(opts))

				b.ResetTimer()
				b.ReportAllocs()
				for b.Loop() {
					qry, err := engine.NewInstantQuery(context.Background(), storage, nil, tc.query, queryTime)
					testutil.Ok(b, err)

					res := qry.Exec(context.Background())
					testutil.Ok(b, res.Err)
				}
			})
			b.Run("new_engine", func(b *testing.B) {
				ng := engine.New(engine.Opts{
					Timeout:           100 * time.Second,
					SelectorBatchSize: 256,
				})
				b.ResetTimer()
				b.ReportAllocs()

				for b.Loop() {
					qry, err := ng.NewInstantQuery(context.Background(), storage, nil, tc.query, queryTime)
					testutil.Ok(b, err)

					res := qry.Exec(context.Background())
					testutil.Ok(b, res.Err)
				}
			})
		})
	}
}

// BenchmarkVectorBinaryWideSeries covers the vector-to-vector binary operator at 20 labels per series.
func BenchmarkVectorBinaryWideSeries(b *testing.B) {
	const (
		numPods       = 1000
		numContainers = 3
		numLabels     = 20
		numSteps      = 720
	)
	storage := teststorage.LoadedStorage(b, synthesizeWideLoad(numPods, numContainers, numLabels, numSteps))
	defer storage.Close()

	queryTime := time.Unix(50, 0)
	start := time.Unix(0, 0)
	end := start.Add(2 * time.Hour)
	step := time.Second * 30

	cases := []struct {
		name  string
		query string
	}{
		{
			name:  "one to one on",
			query: `http_requests_total / on (pod, container) http_requests_total`,
		},
		{
			name:  "one to one ignoring",
			query: `http_requests_total / ignoring (nonexistent) http_requests_total`,
		},
		{
			name:  "many to one group_left",
			query: `http_requests_total / on (pod) group_left () http_responses_total`,
		},
		{
			name:  "many to one group_left with include",
			query: `http_requests_total / on (pod) group_left (owner) http_responses_total`,
		},
		{
			name:  "many to one group_left missing include",
			query: `http_requests_total / on (pod) group_left (nonexistent) http_responses_total`,
		},
		{
			name:  "comparison with bool",
			query: `http_requests_total > bool on (pod, container) http_requests_total`,
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.Run("instant", func(b *testing.B) {
				ng := engine.New(engine.Opts{
					Timeout:           100 * time.Second,
					SelectorBatchSize: 256,
				})
				b.ResetTimer()
				b.ReportAllocs()

				for b.Loop() {
					qry, err := ng.NewInstantQuery(context.Background(), storage, nil, tc.query, queryTime)
					testutil.Ok(b, err)

					res := qry.Exec(context.Background())
					testutil.Ok(b, res.Err)
				}
			})
			b.Run("range", func(b *testing.B) {
				ng := engine.New(engine.Opts{
					Timeout:           100 * time.Second,
					SelectorBatchSize: 256,
				})
				b.ResetTimer()
				b.ReportAllocs()

				for b.Loop() {
					qry, err := ng.NewRangeQuery(context.Background(), storage, nil, tc.query, start, end, step)
					testutil.Ok(b, err)

					res := qry.Exec(context.Background())
					testutil.Ok(b, res.Err)
				}
			})
		})
	}
}

func BenchmarkMergeSelectorsOptimizer(b *testing.B) {
	db := createRequestsMetricBlock(b, 10000, 9900)
	defer db.Close()
	queryable := teststorage.WrapQueryable(db)

	start := time.Unix(0, 0)
	end := start.Add(6 * time.Hour)
	step := time.Second * 30

	query := `sum(http_requests_total{code="200"}) / sum(http_requests_total)`
	b.Run("withoutOptimizers", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		for b.Loop() {
			opts := engine.Opts{
				LogicalOptimizers: logicalplan.NoOptimizers,
				Timeout:           100 * time.Second,
			}
			ng := engine.New(opts)
			ctx := context.Background()
			qry, err := ng.NewRangeQuery(ctx, queryable, nil, query, start, end, step)
			testutil.Ok(b, err)

			res := qry.Exec(ctx)
			testutil.Ok(b, res.Err)
		}
	})
	b.Run("withOptimizers", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		for b.Loop() {
			ng := engine.New(engine.Opts{Timeout: 100 * time.Second})
			ctx := context.Background()
			qry, err := ng.NewRangeQuery(ctx, queryable, nil, query, start, end, step)
			testutil.Ok(b, err)

			res := qry.Exec(ctx)
			testutil.Ok(b, res.Err)
		}
	})

}

func executeRangeQuery(b *testing.B, q string, storage *teststorage.TestStorage, start time.Time, end time.Time, step time.Duration, opts engine.Opts) *promql.Result {
	return executeRangeQueryWithOpts(b, q, storage, start, end, step, opts)
}

func executeRangeQueryWithOpts(b *testing.B, q string, storage *teststorage.TestStorage, start time.Time, end time.Time, step time.Duration, opts engine.Opts) *promql.Result {
	ng := engine.New(opts)
	ctx := context.Background()
	qry, err := ng.NewRangeQuery(ctx, storage, nil, q, start, end, step)
	testutil.Ok(b, err)

	return qry.Exec(ctx)
}

// nolint: unparam
func setupStorage(b *testing.B, numLabelsA int, numLabelsB int, numSteps int) *teststorage.TestStorage {
	load := synthesizeLoad(numLabelsA, numLabelsB, numSteps)
	return teststorage.LoadedStorage(b, load)
}

// synthesizeWideLoad is synthesizeLoad with numLabels labels per series, counting __name__.
func synthesizeWideLoad(numPods, numContainers, numLabels, numSteps int) string {
	var sb strings.Builder
	sb.WriteString("load 30s\n")
	for i := range numPods {
		for j := range numContainers {
			sb.WriteString(fmt.Sprintf(`http_requests_total{pod="p%d", container="c%d"`, i, j))
			for k := range numLabels - 3 {
				sb.WriteString(fmt.Sprintf(`, label_%02d="value_%d_%d_%d"`, k, i, j, k))
			}
			sb.WriteString(fmt.Sprintf(`} %d+%dx%d%s`, i, j, numSteps, "\n"))
		}
		sb.WriteString(fmt.Sprintf(`http_responses_total{pod="p%d", owner="team%d"} %dx%d%s`, i, i%10, i, numSteps, "\n"))
	}

	return sb.String()
}

func createRequestsMetricBlock(b *testing.B, numRequests int, numSuccess int) *tsdb.DB {
	dir := b.TempDir()

	db, err := tsdb.Open(dir, nil, nil, tsdb.DefaultOptions(), nil)
	testutil.Ok(b, err)
	appender := db.Appender(context.Background())

	sixHours := int64(6 * 60 * 2)

	for i := range numRequests {
		for t := int64(0); t < sixHours; t += 30 {
			code := "200"
			if numSuccess < i {
				code = "500"
			}
			lbls := labels.FromStrings(labels.MetricName, "http_requests_total", "code", code, "pod", strconv.Itoa(i))
			_, err = appender.Append(0, lbls, t, 1)
			testutil.Ok(b, err)
		}
	}

	testutil.Ok(b, appender.Commit())

	return db
}

func synthesizeLoad(numPods, numContainers, numSteps int) string {
	var sb strings.Builder
	sb.WriteString("load 30s\n")
	for i := range numPods {
		for j := range numContainers {
			sb.WriteString(fmt.Sprintf(`http_requests_total{pod="p%d", container="c%d"} %d+%dx%d%s`, i, j, i, j, numSteps, "\n"))
		}
		sb.WriteString(fmt.Sprintf(`http_responses_total{pod="p%d"} %dx%d%s`, i, i, numSteps, "\n"))
	}

	for i := range numPods {
		for j := range 10 {
			sb.WriteString(fmt.Sprintf(`http_response_seconds_bucket{pod="p%d", le="%d"} %d+%dx%d%s`, i, j, i, j, numSteps, "\n"))
		}
		sb.WriteString(fmt.Sprintf(`http_response_seconds_bucket{pod="p%d", le="+Inf"} %d+%dx%d%s`, i, i, i, numSteps, "\n"))
	}

	return sb.String()
}
