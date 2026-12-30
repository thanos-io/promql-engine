// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package engine_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"runtime"
	"runtime/pprof"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thanos-io/promql-engine/api"
	"github.com/thanos-io/promql-engine/engine"
	"github.com/thanos-io/promql-engine/execution/model"
	"github.com/thanos-io/promql-engine/extlabels"
	"github.com/thanos-io/promql-engine/internal/teststorage"
	"github.com/thanos-io/promql-engine/logicalplan"
	"github.com/thanos-io/promql-engine/query"
	"github.com/thanos-io/promql-engine/storage/prometheus"
	"github.com/thanos-io/promql-engine/warnings"

	"github.com/efficientgo/core/errors"
	"github.com/efficientgo/core/testutil"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/stats"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"golang.org/x/exp/maps"
)

// prometheusEngineOpts configures the reference engine for comparison tests.
func prometheusEngineOpts(opts engine.Opts) promql.EngineOpts {
	return promql.EngineOpts{
		Parser: parser.NewParser(parser.Options{
			EnableExperimentalFunctions: opts.EnableExperimentalFunctions,
			EnableUnquotedUTF8Names:     opts.EnableUnquotedUTF8Names,
		}),
		Logger:                   opts.Logger,
		Reg:                      opts.Reg,
		MaxSamples:               opts.MaxSamples,
		Timeout:                  opts.Timeout,
		ActiveQueryTracker:       opts.ActiveQueryTracker,
		LookbackDelta:            opts.LookbackDelta,
		NoStepSubqueryIntervalFn: opts.NoStepSubqueryIntervalFn,
		EnablePerStepStats:       opts.EnablePerStepStats,
		// These features are always supported by our engine, not configurable.
		EnableAtModifier:     true,
		EnableNegativeOffset: true,
	}
}

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m,
		// https://github.com/census-instrumentation/opencensus-go/blob/d7677d6af5953e0506ac4c08f349c62b917a443a/stats/view/worker.go#L34
		goleak.IgnoreTopFunction("go.opencensus.io/stats/view.(*worker).start"),
	)
}

type skipTest struct {
	skipTests []string
	promqltest.TBRun
}

func (s *skipTest) Run(name string, t func(*testing.T)) bool {
	if slices.Contains(s.skipTests, name) {
		return s.TBRun.Run(name, func(t *testing.T) {
			t.Skip("unsupported feature; see TestPromqlAcceptance skip list")
		})
	}

	return s.TBRun.Run(name, t)
}

func TestPromqlAcceptance(t *testing.T) {
	engine := engine.New(engine.Opts{
		EnableExperimentalFunctions: true,
		EnableUnquotedUTF8Names:     true,
		Logger:                      promslog.NewNopLogger(),
		MaxSamples:                  5e10,
		Timeout:                     1 * time.Hour,
		NoStepSubqueryIntervalFn:    func(rangeMillis int64) int64 { return 30 * time.Second.Milliseconds() },
	})

	st := &skipTest{
		skipTests: []string{
			"testdata/name_label_dropping.test", // feature unsupported
			"testdata/extended_vectors.test",    // run by TestExtendedVectorsAcceptance without range vector results
			"testdata/fill-modifier.test",       // experimental binary fill modifiers unsupported
			"testdata/start_timestamps.test",    // experimental start-timestamp evaluation unsupported
			"testdata/info.test",                // info() function unsupported
			"testdata/literals.test",            // string literal expressions as query results unsupported
			"testdata/range_queries.test",       // matrix selector as instant query result unsupported

			// Temporary whole-file exclusions: the upstream runner has no per-evaluation
			// skip hook. These also exclude supported cases in the same files.
			// TODO: Restore those cases once selective skipping is available.
			"testdata/limit.test",             // exact warning source positions intentionally not propagated
			"testdata/at_modifier.test",       // dynamic scalar argument to quantile_over_time over a matrix selector unsupported
			"testdata/functions.test",         // experimental integral, min_of, and max_of unsupported
			"testdata/histograms.test",        // experimental histogram_quantiles unsupported
			"testdata/native_histograms.test", // experimental histogram_quantiles unsupported
		}, // TODO(sungjin1212): change to test whole cases
		TBRun: t,
	}

	promqltest.RunBuiltinTestsWithStorage(st, engine, func(t testing.TB) storage.Storage {
		return teststorage.New(t)
	})
}

func TestVectorSelectorWithGaps(t *testing.T) {
	t.Parallel()
	opts := engine.Opts{
		Timeout:    1 * time.Hour,
		MaxSamples: 1e10,
	}

	series := storage.MockSeries(
		nil,
		[]int64{240, 270, 300, 600, 630, 660},
		[]float64{1, 2, 3, 4, 5, 6},
		[]string{labels.MetricName, "foo"},
	)

	query := "foo"
	start := time.Unix(0, 0)
	end := time.Unix(1000, 0)

	ctx := context.Background()
	newEngine := engine.New(opts)
	q1, err := newEngine.NewRangeQuery(ctx, storageWithSeries(series), nil, query, start, end, 30*time.Second)
	testutil.Ok(t, err)
	defer q1.Close()

	newResult := q1.Exec(ctx)
	testutil.Ok(t, newResult.Err)

	oldEngine := promql.NewEngine(prometheusEngineOpts(opts))
	q2, err := oldEngine.NewRangeQuery(ctx, storageWithSeries(series), nil, query, start, end, 30*time.Second)
	testutil.Ok(t, err)
	defer q2.Close()

	oldResult := q2.Exec(context.Background())
	testutil.Ok(t, oldResult.Err)

	testutil.WithGoCmp(comparer).Equals(t, oldResult, newResult, queryExplanation(q1))
}

type queryableCloseChecker struct {
	closed bool

	storage.Queryable
}

func (q *queryableCloseChecker) Querier(mint, maxt int64) (storage.Querier, error) {
	qr, err := q.Queryable.Querier(mint, maxt)
	if err != nil {
		return nil, err
	}
	return &querierCloseChecker{Querier: qr, closed: &q.closed}, nil
}

type querierCloseChecker struct {
	storage.Querier

	closed *bool
}

func (q *querierCloseChecker) Close() error {
	*q.closed = true
	return q.Querier.Close()
}

func TestRelabelChainDuplicateLabels(t *testing.T) {
	t.Parallel()
	store := teststorage.LoadedStorage(t, `load 1m
		f1{job="api"} 2 2 2
		f2{job="api"} 4 4 4
	`)
	defer store.Close()

	ng := engine.New(engine.Opts{Timeout: time.Minute, LogicalOptimizers: logicalplan.AllOptimizers})
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		expr string
	}{
		{name: "collides at the inner call", expr: `sum(label_replace(label_replace({__name__=~"f1|f2"}, "__name__", "", "__name__", ".*"), "x", "1", "job", ".*"))`},
		{name: "collides at the outer call", expr: `sum(label_replace(label_replace({__name__=~"f1|f2"}, "x", "1", "job", ".*"), "__name__", "", "__name__", ".*"))`},
		{name: "colliding input", expr: `sum(label_replace(label_replace(-{__name__=~"f1|f2"}, "x", "1", "job", ".*"), "y", "2", "x", ".*"))`},
		{name: "mixed chain collides", expr: `sum(label_join(label_replace({__name__=~"f1|f2"}, "__name__", "", "__name__", ".*"), "x", "-", "job"))`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instant, err := ng.NewInstantQuery(ctx, store, nil, tc.expr, time.Unix(60, 0))
			testutil.Ok(t, err)
			defer instant.Close()
			testutil.Assert(t, errors.Is(instant.Exec(ctx).Err, extlabels.ErrDuplicateLabelSet))

			rng, err := ng.NewRangeQuery(ctx, store, nil, tc.expr, time.Unix(0, 0), time.Unix(120, 0), time.Minute)
			testutil.Ok(t, err)
			defer rng.Close()
			testutil.Assert(t, errors.Is(rng.Exec(ctx).Err, extlabels.ErrDuplicateLabelSet))
		})
	}
}

// TestQuerierClosedAfterQueryClosed tests that the querier is only closed
// after the query is closed.
func TestDuplicateLabels(t *testing.T) {
	t.Parallel()
	store := teststorage.LoadedStorage(t, `load 1m
		a{job="api"} 2 stale _
		b{job="api"} _ 4 stale
		ha{job="api"} {{schema:0 count:1 sum:2 buckets:[1]}} stale _
		hb{job="api"} _ {{schema:0 count:1 sum:4 buckets:[1]}} stale
		f1{job="api"} 2 2 2
		f2{job="api"} 4 4 4
		h1{job="api"} {{schema:0 count:1 sum:2 buckets:[1]}} {{schema:0 count:1 sum:2 buckets:[1]}} {{schema:0 count:1 sum:2 buckets:[1]}}
		h2{job="api"} {{schema:0 count:1 sum:4 buckets:[1]}} {{schema:0 count:1 sum:4 buckets:[1]}} {{schema:0 count:1 sum:4 buckets:[1]}}
		m{job="a"} 1 2 3
		m{job="b"} 4 5 6
	`)
	defer store.Close()

	for _, tc := range []struct {
		name     string
		expr     string
		internal bool
	}{
		{name: "disjoint floats", expr: `-{__name__=~"a|b"}`},
		{name: "disjoint histograms", expr: `-{__name__=~"ha|hb"}`},
		{name: "disjoint mixed samples", expr: `-{__name__=~"a|hb"}`},
		{name: "float collision", expr: `-{__name__=~"f1|f2"}`},
		{name: "histogram collision", expr: `-{__name__=~"h1|h2"}`},
		{name: "mixed collision", expr: `-{__name__=~"f1|h1"}`},
		{name: "unary subquery", expr: `sum_over_time((-{__name__=~"a|b"})[2m:1m])`, internal: true},
		{name: "relabel subquery", expr: `sum_over_time(label_replace({__name__=~"a|b"}, "__name__", "", "__name__", ".*")[2m:1m])`, internal: true},
		{name: "aggregation over aliasing subquery", expr: `sum(sum_over_time((-{__name__=~"a|b"})[2m:1m]))`, internal: true},
		{name: "subquery needs complete steps even with distinct labels", expr: `sum(sum_over_time(m[2m:1m]))`, internal: true},
		{name: "aggregation inside subquery can batch", expr: `sum(sum_over_time(sum(m)[2m:1m]))`, internal: true},
		{name: "aggregation must not hide float collision", expr: `sum(-{__name__=~"f1|f2"})`, internal: true},
		{name: "aggregation must not hide histogram collision", expr: `sum(-{__name__=~"h1|h2"})`, internal: true},
		{name: "aggregation must not hide mixed collision", expr: `sum(-{__name__=~"f1|h1"})`, internal: true},
	} {
		for _, batchSize := range []int64{0, 1, 2} {
			for _, concurrency := range []int{1, 2} {
				for _, disableInternalChecks := range []bool{false, true} {
					// Disabling internal checks deliberately weakens intermediate
					// validation, but must not change validation at the query root.
					if tc.internal && disableInternalChecks {
						continue
					}
					t.Run(fmt.Sprintf("%s/batch=%d/concurrency=%d/disableInternalChecks=%t", tc.name, batchSize, concurrency, disableInternalChecks), func(t *testing.T) {
						opts := engine.Opts{
							Timeout:                     time.Minute,
							MaxSamples:                  100000,
							SelectorBatchSize:           batchSize,
							DecodingConcurrency:         concurrency,
							DisableDuplicateLabelChecks: disableInternalChecks,
						}
						eng := engine.New(opts)
						reference := promql.NewEngine(prometheusEngineOpts(opts))
						ctx := context.Background()
						for _, rangeQuery := range []bool{false, true} {
							t.Run(fmt.Sprintf("range=%t", rangeQuery), func(t *testing.T) {
								var actual, expected promql.Query
								var err error
								if rangeQuery {
									actual, err = eng.NewRangeQuery(ctx, store, nil, tc.expr, time.Unix(0, 0), time.Unix(120, 0), time.Minute)
									testutil.Ok(t, err)
									expected, err = reference.NewRangeQuery(ctx, store, nil, tc.expr, time.Unix(0, 0), time.Unix(120, 0), time.Minute)
								} else {
									actual, err = eng.NewInstantQuery(ctx, store, nil, tc.expr, time.Unix(60, 0))
									testutil.Ok(t, err)
									expected, err = reference.NewInstantQuery(ctx, store, nil, tc.expr, time.Unix(60, 0))
								}
								testutil.Ok(t, err)
								defer actual.Close()
								defer expected.Close()
								testutil.WithGoCmp(comparer).Equals(t, expected.Exec(ctx), actual.Exec(ctx), queryExplanation(actual))
							})
						}
					})
				}
			}
		}
	}
}

func TestQuerierClosedAfterQueryClosed(t *testing.T) {
	t.Parallel()
	opts := engine.Opts{
		Timeout:    1 * time.Hour,
		MaxSamples: 1e10,
	}

	load := `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 41.00+0.20x40
			    http_requests_total{pod="nginx-2", route="/"} 51+21.71x40`

	storage := teststorage.LoadedStorage(t, load)
	defer storage.Close()

	optimizers := logicalplan.AllOptimizers
	newEngineOpts := opts
	newEngineOpts.LogicalOptimizers = optimizers
	// Set to 1 to make sure batching is tested.
	newEngineOpts.SelectorBatchSize = 1
	newEngine := engine.New(newEngineOpts)
	ctx := context.Background()
	qr := &queryableCloseChecker{
		Queryable: storage,
	}
	q1, err := newEngine.NewInstantQuery(ctx, qr, nil, "sum(http_requests_total)", time.Unix(0, 0))
	testutil.Ok(t, err)
	_ = q1.Exec(ctx)

	require.Equal(t, false, qr.closed)
	q1.Close()

	require.Equal(t, true, qr.closed)
}

func TestQueriesAgainstOldEngine(t *testing.T) {
	t.Parallel()
	start := time.Unix(0, 0)
	end := time.Unix(1800, 0)
	step := time.Second * 30
	opts := engine.Opts{
		EnableExperimentalFunctions: true,
		Timeout:                     1 * time.Hour,
		MaxSamples:                  1e10,
	}

	cases := []struct {
		load          string
		name          string
		query         string
		start         time.Time
		end           time.Time
		step          time.Duration
		expectSuccess bool
	}{
		{
			name: "fuzz parser crash",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 46.00+13.00x40
			    http_requests_total{pod="nginx-2", route="/"}  2+5.25x40`,
			query: `
avg(
    {__name__="http_requests_total",route!="/"} offset -4m43s
  ^
    {__name__="http_requests_total",route!="/"}
)`,
		},
		{
			name: "fuzz",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 46.00+13.00x40
			    http_requests_total{pod="nginx-2", route="/"}  2+5.25x40`,
			query: `sum(quantile by (route) (-0.5044968945760265, {__name__="http_requests_total",route="/"}))`,
		},
		{
			name: "fuzz -0",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 46.00+1.00x40
			    http_requests_total{pod="nginx-2", route="/"} -6+4.20x40`,
			query: `count_values without (pod, route) ("value", -1 * http_requests_total * 0)`,
		},
		{
			name: "predict_linear fuzz",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 48.00+9.17x40
			    http_requests_total{pod="nginx-2", route="/"} -108+173.00x40`,
			query: `predict_linear(http_requests_total{route="/"}[1h:1m] offset 1m, 60)`,
		},
		{
			name: "duplicate label fuzz",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 41.00+0.20x40
			    http_requests_total{pod="nginx-2", route="/"} 51+21.71x40`,
			query: `
-avg by (__name__) (
  (-group({__name__="http_requests_total"} @ 54.013) or {__name__="http_requests_total"} offset 1m32s)
)`,
		},
		{
			name: "timestamp fuzz 1",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 0.20+9.00x40
			    http_requests_total{pod="nginx-2", route="/"}  6+60.00x40`,
			query: `timestamp(last_over_time(http_requests_total{route="/"}[1h]))`,
		},
		{
			name: "timestamp fuzz 2",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 8.00+9.17x40
			    http_requests_total{pod="nginx-2", route="/"} -12+103.00x40`,
			query: `
timestamp(
  http_requests_total{pod="nginx-1"} >= bool (http_requests_total < 2 * http_requests_total)
)`,
		},
		{
			name: "timestamp with multiple parenthesis",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 8.00+9.17x40
			    http_requests_total{pod="nginx-2", route="/"} -12+103.00x40`,
			query: `timestamp((http_requests_total))`,
		},
		{
			name: "timestamp of sort with @ modifier and offset",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 1.00+1.00x15
			    http_requests_total{pod="nginx-2", route="/"} 1+2.00x21`,
			query: `timestamp(sort_desc(http_requests_total @ 300.000 offset 1m))`,
		},
		{
			name: "timestamp of sort_by_label with @ start()",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 1.00+1.00x15
			    http_requests_total{pod="nginx-2", route="/"} 1+2.00x21`,
			query: `timestamp(sort_by_label(http_requests_total @ start(), "pod"))`,
		},
		{
			name: "subqueries in binary expression",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 1.00+0.20x40
			    http_requests_total{pod="nginx-2", route="/"} -44+2.00x40`,
			query: `
  absent_over_time(http_requests_total @ end()[1h:1m])
or
  avg_over_time(http_requests_total @ end()[1h:1m])`,
		},

		{
			name:  "nested unary negation",
			query: `1 / (-(2 * 2))`,
		},
		{
			name: "stddev with large values",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 1e+181
			    http_requests_total{pod="nginx-2", route="/"} 1e+80`,
			query: `stddev(http_requests_total)`,
		},
		{
			name: "stddev with NaN 1",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} NaN
			    http_requests_total{pod="nginx-2", route="/"} 1`,
			query: `stddev by (route) (http_requests_total)`,
		},
		{
			name: "stddev with NaN 2",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} NaN
			    http_requests_total{pod="nginx-2", route="/"} 1`,
			query: `stddev by (pod) (http_requests_total)`,
		},
		{
			name: "aggregate without",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1.1x1
			    http_requests_total{pod="nginx-2"} 2+2.3x1`,
			start: time.Unix(0, 0),
			end:   time.Unix(60, 0),
			step:  30 * time.Second,
			query: `avg without (pod) (http_requests_total)`,
		},
		{
			name: "avg fuzz",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} NaN NaN NaN NaN NaN 0.000053234+0.000003x10 NaN NaN
			    http_requests_total{pod="nginx-2", route="/"} NaN NaN NaN NaN NaN 0.00004123412+0.000004x10 NaN NaN`,
			query: `avg(stdvar_over_time(http_requests_total[2m:1m]))`,
			start: time.Unix(0, 0),
			end:   time.Unix(300, 0),
		},
		{
			name: "func with scalar arg that selects storage, checks whether same series handled correctly",
			load: `load 30s
			    thanos_cache_redis_hits_total{name="caching-bucket",service="thanos-store"} 1+1x30`,
			query: `
  clamp_min(thanos_cache_redis_hits_total, scalar(max by (service) (thanos_cache_redis_hits_total)))
+
  clamp_min(thanos_cache_redis_hits_total, scalar(max by (service) (thanos_cache_redis_hits_total)))`,
		},
		{
			name: "sum + rate divided by itself",
			load: `load 30s
			    thanos_cache_redis_hits_total{name="caching-bucket",service="thanos-store"} 1+1x30`,
			query: `
  (sum by (service) (rate(thanos_cache_redis_hits_total{name="caching-bucket"}[2m])))
/
  (sum by (service) (rate(thanos_cache_redis_hits_total{name="caching-bucket"}[2m])))`,
		},
		{
			name: "stddev_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `stddev_over_time(http_requests_total[30s])`,
		},
		{
			name: "stdvar_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `stdvar_over_time(http_requests_total[30s])`,
		},
		{
			name: "quantile_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `quantile_over_time(0.9, http_requests_total[1m])`,
		},
		{
			name: "quantile_over_time with subquery",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 41.00+0.20x40
			    http_requests_total{pod="nginx-2"} 51+21.71x40`,
			query: `quantile_over_time(0.5, http_requests_total{pod="nginx-1"}[5m:1m])`,
			start: start,
			end:   end,
		},
		{
			name: "quantile_over_time with subquery and non-constant param",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 41.00+0.20x40
			    http_requests_total{pod="nginx-2"} 51+21.71x40
			    param_series 0+0.01x40`,
			query: `quantile_over_time(scalar(param_series), http_requests_total{pod="nginx-1"}[5m:1m])`,
			start: start,
			end:   end,
		},
		{
			name: "predict_linear with subquery and non-constant param",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 41.00+0.20x40
			    http_requests_total{pod="nginx-2"} 51+21.71x40
			    param_series 1+1x40`,
			query: `predict_linear(http_requests_total{pod="nginx-1"}[5m:1m], scalar(param_series))`,
			start: start,
			end:   end,
		},
		{
			name: "predict_linear with subquery and non-existing param series",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 41.00+0.20x40
			    http_requests_total{pod="nginx-2"} 51+21.71x40`,
			query: `predict_linear(http_requests_total{pod="nginx-1"}[5m:1m], scalar(non_existent))`,
			start: start,
			end:   end,
		},
		{
			name: "changes",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `changes(http_requests_total[30s])`,
		},
		{
			name: "deriv",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `deriv(http_requests_total[30s])`,
		},
		{
			name: "abs",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -5+1x15
			    http_requests_total{pod="nginx-2"} -5+2x18`,
			query: `abs(http_requests_total)`,
		},
		{
			name: "ceil",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -5.5+1x15
			    http_requests_total{pod="nginx-2"} -5.5+2x18`,
			query: `ceil(http_requests_total)`,
		},
		{
			name: "exp",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -5.5+1x15
			    http_requests_total{pod="nginx-2"} -5.5+2x18`,
			query: `exp(http_requests_total)`,
		},
		{
			name: "floor",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -5.5+1x15
			    http_requests_total{pod="nginx-2"} -5.5+2x18`,
			query: `floor(http_requests_total)`,
		},
		{
			name: "floor with a filter",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 1
			    http_requests_total{pod="nginx-2", route="/"} 2`,
			query: `floor(http_requests_total{pod="nginx-2"}) / http_requests_total`,
		},
		{
			name: "sqrt",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `sqrt(http_requests_total)`,
		},
		{
			name: "ln",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `ln(http_requests_total)`,
		},
		{
			name: "log2",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `log2(http_requests_total)`,
		},
		{
			name: "log10",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `log10(http_requests_total)`,
		},
		{
			name: "sin",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `sin(http_requests_total)`,
		},
		{
			name: "cos",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `cos(http_requests_total)`,
		},
		{
			name: "tan",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `tan(http_requests_total)`,
		},
		{
			name: "asin",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 0
			    http_requests_total{pod="nginx-2"} 1`,
			query: `asin(http_requests_total)`,
		},
		{
			name: "acos",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 0
			    http_requests_total{pod="nginx-2"} 1`,
			query: `acos(http_requests_total)`,
		},
		{
			name: "atan",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 0
			    http_requests_total{pod="nginx-2"} 1`,
			query: `atan(http_requests_total)`,
		},
		{
			name: "sinh",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 0
			    http_requests_total{pod="nginx-2"} 1`,
			query: `sinh(http_requests_total)`,
		},
		{
			name: "cosh",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 0
			    http_requests_total{pod="nginx-2"} 1`,
			query: `cosh(http_requests_total)`,
		},
		{
			name: "tanh",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `tanh(http_requests_total)`,
		},
		{
			name: "asinh",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `asinh(http_requests_total)`,
		},
		{
			name: "acosh",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `acosh(http_requests_total)`,
		},
		{
			name: "atanh",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 0
			    http_requests_total{pod="nginx-2"} 1`,
			query: `atanh(http_requests_total)`,
		},
		{
			name: "rad",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `rad(http_requests_total)`,
		},
		{
			name: "deg",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 5.5+1x15
			    http_requests_total{pod="nginx-2"} 5.5+2x18`,
			query: `deg(http_requests_total)`,
		},
		{
			name:  "pi",
			load:  ``,
			query: `pi()`,
		},
		{
			name: "sum",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `sum(http_requests_total)`,
		},
		{
			name: "sum_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `sum_over_time(http_requests_total[30s])`,
		},
		{
			name: "count",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `count(http_requests_total)`,
		},
		{
			name: "count_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `count_over_time(http_requests_total[30s])`,
		},
		{
			name: "average",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `avg(http_requests_total)`,
		},
		{
			name: "avg_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `avg_over_time(http_requests_total[30s])`,
		},
		{
			name: "avg_over_time histogram overflow",
			load: `load 30s
			    metric {{schema:0 count:1 sum:1 buckets:[1]}} {{schema:0 count:1 sum:1e308 buckets:[1]}}x2 {{schema:0 count:1 sum:1 buckets:[1]}}x4`,
			query:         `avg_over_time(metric[2m])`,
			end:           time.Unix(240, 0),
			expectSuccess: true,
		},
		{
			name: "abs",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -10+1x15
			    http_requests_total{pod="nginx-2"} -10+2x18`,
			query: `abs(http_requests_total)`,
		},
		{
			name: "max",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `max(http_requests_total)`,
		},
		{
			name: "max with only 1 sample",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -1
			    http_requests_total{pod="nginx-2"} 1`,
			query: `max by (pod) (http_requests_total)`,
		},
		{
			name: "max_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `max_over_time(http_requests_total[30s])`,
		},
		{
			name: "min",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `min(http_requests_total)`,
		},
		{
			name: "min with only 1 sample",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -1
			    http_requests_total{pod="nginx-2"} 1`,
			query: `min by (pod) (http_requests_total)`,
		},
		{
			name: "min_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `min_over_time(http_requests_total[30s])`,
		},
		{
			name: "count_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `count_over_time(http_requests_total[30s])`,
		},
		{
			name: "sum by pod",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-3"} 1+2x20
			    http_requests_total{pod="nginx-4"} 1+2x50`,
			query: `sum by (pod) (http_requests_total)`,
		},
		{
			name: "multi label grouping by",
			load: `load 30s
			    http_requests_total{pod="nginx-1", ns="a"} 1+1x15
			    http_requests_total{pod="nginx-2", ns="a"} 1+1x15`,
			query: `avg by (pod, ns) (avg_over_time(http_requests_total[2m]))`,
		},
		{
			name: "multi label grouping without",
			load: `load 30s
			    http_requests_total{pod="nginx-1", ns="a"} 1+1x15
			    http_requests_total{pod="nginx-2", ns="a"} 1+1x15`,
			query: `avg without (pod, ns) (avg_over_time(http_requests_total[2m]))`,
		},
		{
			name: "query in the future",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `sum by (pod) (http_requests_total)`,
			start: time.Unix(400, 0),
			end:   time.Unix(3000, 0),
		},
		{
			name: "count_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1
			    http_requests_total{pod="nginx-1"} 1+1x30
			    http_requests_total{pod="nginx-2"} 1+2x600`,
			query: `count_over_time(http_requests_total[10m])`,
			start: time.Unix(60, 0),
			end:   time.Unix(600, 0),
		},
		{
			name: "rate",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `rate(http_requests_total[1m])`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "rate with counter reset and step larger than window",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 0+1x3 0+1x2 0+1x3`,
			query: `rate(http_requests_total[1m])`,
			start: time.Unix(0, 0),
			end:   time.Unix(200, 0),
			step:  90 * time.Second,
		},
		{
			name: "rate with counter reset and step equal to window",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 5 1 6 4`,
			query: `rate(http_requests_total[1m])`,
			start: time.Unix(-60, 0),
			end:   time.Unix(120, 0),
			step:  60 * time.Second,
		},
		{
			name: "native histogram rate with counter reset and step equal to window",
			load: `load 30s
			    some_metric {{schema:0 sum:1 count:1 buckets:[1]}} {{schema:0 sum:0 count:0 buckets:[1]}} {{schema:0 sum:5 count:4 buckets:[1 2 1]}} {{schema:0 sum:1 count:1 buckets:[1]}}`,
			query: `rate(some_metric[1m])`,
			start: time.Unix(-60, 0),
			end:   time.Unix(120, 0),
			step:  60 * time.Second,
		},
		{
			name: "sum rate",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x4`,
			query: `sum(rate(http_requests_total[1m]))`,
		},
		{
			name: "sum rate with stale series",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x40
			    http_requests_total{pod="nginx-2"} 1+2x50
			    http_requests_total{pod="nginx-4"} 1+2x50
			    http_requests_total{pod="nginx-5"} 1+2x50
			    http_requests_total{pod="nginx-6"} 1+2x50`,
			query: `sum(rate(http_requests_total[1m]))`,
			start: time.Unix(421, 0),
			end:   time.Unix(3230, 0),
			step:  28 * time.Second,
		},
		{
			name: "delta",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `delta(http_requests_total[1m])`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "increase",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `increase(http_requests_total[1m])`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "irate",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `irate(http_requests_total[1m])`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "idelta",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `idelta(http_requests_total[1m])`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name:  "number literal",
			load:  "",
			query: `34`,
		},
		{
			name:  "vector",
			load:  "",
			query: `vector(24)`,
		},
		{
			name: "binary operation atan2",
			load: `load 30s
			    foo{} 10
			    bar{} 2`,
			query: `foo atan2 bar`,
		},
		{
			name: "binary operation atan2 with NaN",
			load: `load 30s
			    foo{} 10
			    bar{} NaN`,
			query: `foo atan2 bar`,
		},
		{
			name: "binary operation with one-to-one matching",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x1
			    foo{method="get", code="404"} 2+1x2
			    foo{method="put", code="501"} 3+1x3
			    foo{method="put", code="500"} 1+1x4
			    foo{method="post", code="500"} 4+1x4
			    foo{method="post", code="404"} 5+1x5
			    bar{method="get"} 1+1x1
			    bar{method="del"} 2+1x2
			    bar{method="post"} 3+1x3`,
			query: `foo{code="500"} + ignoring (code) bar`,
			start: time.Unix(0, 0),
			end:   time.Unix(600, 0),
		},
		{
			// Example from https://prometheus.io/docs/prometheus/latest/querying/operators/#many-to-one-and-one-to-many-vector-matches
			name: "binary operation with group_left",
			load: `load 30s
			    foo{method="get", code="500", path="/"} 1+1.1x30
			    foo{method="get", code="404", path="/"} 1+2.2x20
			    foo{method="put", code="501", path="/"} 4+3.4x60
			    foo{method="post", code="500", path="/"} 1+5.1x40
			    foo{method="post", code="404", path="/"} 2+3.7x40
			    bar{method="get", path="/a"} 3+7.4x10
			    bar{method="del", path="/b"} 8+6.1x30
			    bar{method="post", path="/c"} 1+2.1x40`,
			query: `foo * ignoring (path, code) group_left () bar`,
			start: time.Unix(0, 0),
			end:   time.Unix(600, 0),
		},
		{
			// Example from https://prometheus.io/docs/prometheus/latest/querying/operators/#many-to-one-and-one-to-many-vector-matches
			name: "binary operation with group_right",
			load: `load 30s
			    foo{method="get", code="500"} 1+1.1x30
			    foo{method="get", code="404"} 1+2.2x20
			    foo{method="put", code="501"} 4+3.4x60
			    foo{method="post", code="500"} 1+5.1x40
			    foo{method="post", code="404"} 2+3.7x40
			    bar{method="get", path="/a"} 3+7.4x10
			    bar{method="del", path="/b"} 8+6.1x30
			    bar{method="post", path="/c"} 1+2.1x40`,
			query: `bar * ignoring (code, path) group_right () foo`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "binary operation with group_left and included labels",
			load: `load 30s
			    foo{method="get", code="500"} 1+1.1x30
			    foo{method="get", code="404"} 1+2.2x20
			    foo{method="put", code="501"} 4+3.4x60
			    foo{method="post", code="500"} 1+5.1x40
			    foo{method="post", code="404"} 2+3.7x40
			    bar{method="get", path="/a"} 3+7.4x10
			    bar{method="del", path="/b"} 8+6.1x30
			    bar{method="post", path="/c"} 1+2.1x40`,
			query: `foo * ignoring (code, path) group_left (path) bar`,
			start: time.Unix(0, 0),
			end:   time.Unix(600, 0),
		},
		{
			name: "bool comparison with group_left including __name__",
			load: `load 30s
			    foo{pod="a", code="500"} 1+1.1x30
			    foo{pod="a", code="404"} 1+2.2x20
			    foo{pod="b", code="500"} 4+3.4x60
			    bar{pod="a"} 3+7.4x10
			    bar{pod="b"} 8+6.1x30`,
			query: `foo > bool on (pod) group_left (__name__) bar`,
			start: time.Unix(0, 0),
			end:   time.Unix(600, 0),
		},
		{
			name: "binary operation with group_right and included labels",
			load: `load 30s
			    foo{method="get", code="500"} 1+1.1x30
			    foo{method="get", code="404"} 1+2.2x20
			    foo{method="put", code="501"} 4+3.4x60
			    foo{method="post", code="500"} 1+5.1x40
			    foo{method="post", code="404"} 2+3.7x40
			    bar{method="get", path="/a"} 3+7.4x10
			    bar{method="del", path="/b"} 8+6.1x30
			    bar{method="post", path="/c"} 1+2.1x40`,
			query: `bar * ignoring (code, path) group_right (path) foo`,
			start: time.Unix(0, 0),
			end:   time.Unix(600, 0),
		},
		{
			name: "binary operation with vector and scalar on the right",
			load: `load 30s
			    foo{method="get", code="500"} 1+1.1x30
			    foo{method="get", code="404"} 1+2.2x20`,
			query: `sum(foo) * 2`,
		},
		{
			name: "binary operation with vector and scalar on the left",
			load: `load 30s
			    foo{method="get", code="500"} 1+1.1x30
			    foo{method="get", code="404"} 1+2.2x20`,
			query: `2 * sum(foo)`,
		},
		{
			name: "complex binary operation",
			load: `load 30s
			    foo{method="get", code="500"} 1+1.1x30
			    foo{method="get", code="404"} 1+2.2x20`,
			query: `1 - (100 * sum(foo{method="get"}) / sum(foo))`,
		},
		{
			name: "binary operation with many-to-many matching",
			load: `load 30s
			    foo{code="200", method="get"} 1+1x20
			    foo{code="200", method="post"} 1+1x20
			    bar{code="200", method="get"} 1+1x20
			    bar{code="200", method="post"} 1+1x20`,
			query: `foo + on (code) bar`,
		},
		{
			name: "binary operation with many-to-many matching lhs high card",
			load: `load 30s
			    foo{code="200", method="get"} 1+1x20
			    foo{code="200", method="post"} 1+1x20
			    bar{code="200", method="get"} 1+1x20
			    bar{code="200", method="post"} 1+1x20`,
			query: `foo + on (code) group_left () bar`,
		},
		{
			name: "binary operation with many-to-many matching rhs high card",
			load: `load 30s
			    foo{code="200", method="get"} 1+1x20
			    foo{code="200", method="post"} 1+1x20
			    bar{code="200", method="get"} 1+1x20
			    bar{code="200", method="post"} 1+1x20`,
			query: `foo + on (code) group_right () bar`,
		},
		{
			name: "vector binary op ==",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) == sum by (method) (bar)`,
		},
		{
			name: "vector binary op !=",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) != sum by (method) (bar)`,
		},
		{
			name: "vector binary op >",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) > sum by (method) (bar)`,
		},
		{
			name: "vector binary op with name <",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="500"} 1+1.1x30`,
			query: `foo < bar`,
		},
		{
			name: "vector binary op with name < scalar",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="500"} 1+1.1x30`,
			query: `foo < 10`,
		},
		{
			name: "vector binary op with name < scalar and bool modifier",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="500"} 1+1.1x30`,
			query: `foo < bool 10`,
		},
		{
			name: "vector binary op > scalar",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `sum by (method) (foo) > 10`,
		},
		{
			name: "vector binary op > scalar and bool modifier",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `sum by (method) (foo) > bool 10`,
		},
		{
			name: "scalar < vector binary op",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `10 < sum by (method) (foo)`,
		},
		{
			name: "vector binary op <",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) < sum by (method) (bar)`,
		},
		{
			name: "vector binary op >=",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) >= sum by (method) (bar)`,
		},
		{
			name: "vector binary op <=",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) <= sum by (method) (bar)`,
		},
		{
			name: "vector binary op ^",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) ^ sum by (method) (bar)`,
		},
		{
			name: "vector binary op %",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `sum by (method) (foo) % sum by (method) (bar)`,
		},
		{
			name: "vector/vector binary op",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `(1 + rate(http_requests_total[30s])) > bool rate(http_requests_total[30s])`,
		},
		{
			name: "vector/scalar binary op with a complicated expression on LHS",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `rate(http_requests_total[30s]) > bool 0`,
		},
		{
			name: "vector/scalar binary op with a complicated expression on RHS",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `0 < bool rate(http_requests_total[30s])`,
		},
		{
			name:  "scalar binary op == true",
			load:  ``,
			query: `1 == bool 1`,
		},
		{
			name:  "scalar binary op == false",
			load:  ``,
			query: `1 != bool 2`,
		},
		{
			name:  "scalar binary op !=",
			load:  ``,
			query: `1 != bool 1`,
		},
		{
			name:  "scalar binary op >",
			load:  ``,
			query: `1 > bool 0`,
		},
		{
			name:  "scalar binary op <",
			load:  ``,
			query: `1 < bool 2`,
		},
		{
			name:  "scalar binary op >=",
			load:  ``,
			query: `1 >= bool 0`,
		},
		{
			name:  "scalar binary op <=",
			load:  ``,
			query: `1 <= bool 2`,
		},
		{
			name:  "scalar binary op % 0",
			load:  ``,
			query: `2 % 2`,
		},
		{
			name:  "scalar binary op % 1",
			load:  ``,
			query: `1 % 2`,
		},
		{
			name:  "scalar binary op ^",
			load:  ``,
			query: `2 ^ 2`,
		},
		{
			name:  "empty series",
			load:  "",
			query: `http_requests_total`,
		},
		{
			name:  "time function",
			load:  "",
			query: `time()`,
		},
		{
			name:  "time function in binary expression",
			load:  "",
			query: `time() - 10`,
		},
		{
			name:  "empty series with func",
			load:  "",
			query: `sum(http_requests_total)`,
		},
		{
			name: "empty result",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total{pod="nginx-3"}`,
		},
		{
			name: "last_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `last_over_time(http_requests_total[30s])`,
		},
		{
			name: "group",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 2+1x15
			    http_requests_total{pod="nginx-2"} 2+2x18`,
			query: `group(http_requests_total)`,
		},
		{
			name: "group by ",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 2+1x15
			    http_requests_total{pod="nginx-2"} 2+2x18`,
			query: `group by (pod) (http_requests_total)`,
		},
		{
			// Issue https://github.com/thanos-io/promql-engine/issues/326.
			name: "group by with NaN values",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 1.00+1.00x4
			    http_requests_total{pod="nginx-2", route="/"}  1+2.00x4`,
			query: `group by (pod, route) (atanh(-{__name__="http_requests_total"} offset -3m4s))`,
		},
		{
			name: "resets",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 100-1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `resets(http_requests_total[5m])`,
		},
		{
			name: "present_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `present_over_time(http_requests_total[30s])`,
		},
		{
			name: "complex binary with aggregation",
			load: `load 30s
			    grpc_server_handled_total{pod="nginx-1", grpc_method="Series", grpc_code="105"} 1+1x15
			    grpc_server_handled_total{pod="nginx-2", grpc_method="Series", grpc_code="105"} 1+1x15
			    grpc_server_handled_total{pod="nginx-3", grpc_method="Series", grpc_code="105"} 1+1x15
			    prometheus_tsdb_head_samples_appended_total{pod="nginx-1", tenant="tenant-1"} 1+2x18
			    prometheus_tsdb_head_samples_appended_total{pod="nginx-2", tenant="tenant-2"} 1+2x18
			    prometheus_tsdb_head_samples_appended_total{pod="nginx-3", tenant="tenant-3"} 1+2x18`,
			query: `
sum by (grpc_method, grpc_code) (
    sum by (pod, grpc_method, grpc_code) (
      rate(grpc_server_handled_total{grpc_method="Series",pod=~".+"}[1m])
    )
  + on (pod) group_left ()
    max by (pod) (prometheus_tsdb_head_samples_appended_total{pod=~".+"})
)`,
		},
		{
			name:  "unary sub operation for scalar",
			load:  ``,
			query: `-(1 + 5)`,
		},
		{
			name: "unary sub operation for vector",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `-http_requests_total`,
		},
		{
			name: "unary add operation for vector",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `+http_requests_total`,
		},
		{
			name: "vector positive offset",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total offset 30s`,
			start: time.Unix(600, 0),
			end:   time.Unix(1200, 0),
		},
		{
			name: "vector negative offset",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total offset -30s`,
			start: time.Unix(600, 0),
			end:   time.Unix(1200, 0),
		},
		{
			name: "matrix negative offset with sum_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x25
			    http_requests_total{pod="nginx-2"} 1+2x28`,
			query: `sum_over_time(http_requests_total[5m] offset 5m)`,
			start: time.Unix(600, 0),
			end:   time.Unix(6000, 0),
		},
		{
			name: "matrix negative offset with count_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `count_over_time(http_requests_total[5m] offset -2m)`,
			start: time.Unix(600, 0),
			end:   time.Unix(6000, 0),
		},
		{
			name: "@ vector time 10s",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 10.000`,
		},
		{
			name: "@ vector time 120s",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 120.000`,
		},
		{
			name: "@ vector time 360s",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 360.000`,
		},
		{
			name: "@ vector start",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ start()`,
		},
		{
			name: "@ vector end",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ end()`,
		},
		{
			name: "count_over_time @ start",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `count_over_time(http_requests_total[5m] @ start())`,
		},
		{
			name: "sum_over_time @ end",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `sum_over_time(http_requests_total[5m] @ start())`,
		},
		{
			name: "avg_over_time @ 180s",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `avg_over_time(http_requests_total[4m] @ 180.000)`,
		},
		{
			name: "@ vector 240s offset 2m",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 240.000 offset 2m`,
		},
		{
			name: "avg_over_time @ 120s offset -2m",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 120.000 offset -2m`,
		},
		{
			name: "sum_over_time @ 180s offset 2m",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `sum_over_time(http_requests_total[5m] @ 180.000 offset 2m)`,
		},
		{
			name: "binop with @ end() modifier inside query range",
			load: `load 30s
			    http_requests_total 2+3x100
			    http_responses_total 2+4x100`,
			query: `max(http_requests_total @ end()) / max(http_responses_total)`,
			end:   time.Unix(600, 0),
		},
		{
			name: "binop with @ end() modifier outside of query range",
			load: `load 30s
			    http_requests_total 2+3x100
			    http_responses_total 2+4x100`,
			query: `max(http_requests_total @ end()) / max(http_responses_total)`,
			end:   time.Unix(60000, 0),
		},
		{
			name: "days_in_month with input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `days_in_month(http_requests_total)`,
		},
		{
			name: "days_in_month without input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `days_in_month()`,
		},
		{
			name: "day_of_month with input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `day_of_month(http_requests_total)`,
		},
		{
			name: "day_of_month without input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `day_of_month()`,
		},
		{
			name: "day_of_week with input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `days_in_month(http_requests_total)`,
		},
		{
			name: "day_of_week without input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `days_in_month()`,
		},
		{
			name: "day_of_year with input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `day_of_year(http_requests_total)`,
		},
		{
			name: "day_of_year without input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `day_of_year()`,
		},
		{
			name: "hour with input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `hour(http_requests_total)`,
		},
		{
			name: "hour without input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `hour()`,
		},
		{
			name: "minute with input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `minute(http_requests_total)`,
		},
		{
			name: "minute without input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `minute()`,
		},
		{
			name: "month with input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `month(http_requests_total)`,
		},
		{
			name: "month without input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `month()`,
		},
		{
			name: "year with input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `year(http_requests_total)`,
		},
		{
			name: "year without input",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `year()`,
		},
		{
			name: "selector merge",
			load: `load 30s
			    http_requests_total{pod="nginx-1", ns="nginx"} 1+1x15
			    http_requests_total{pod="nginx-2", ns="nginx"} 1+2x18
			    http_requests_total{pod="nginx-3", ns="nginx"} 1+2x21`,
			query: `
  http_requests_total{ns="nginx",pod=~"nginx-1"}
/ on () group_left ()
  sum(http_requests_total{ns="nginx"})`,
		},
		{
			name: "selector merge with different ranges",
			load: `load 30s
			    http_requests_total{pod="nginx-1", ns="nginx"} 2+2x16
			    http_requests_total{pod="nginx-2", ns="nginx"} 2+4x18
			    http_requests_total{pod="nginx-3", ns="nginx"} 2+6x20`,
			query: `
  rate(http_requests_total{ns="nginx",pod=~"nginx-1"}[2m])
+ on () group_left ()
  sum(http_requests_total{ns="nginx"})`,
		},
		{
			name: "binop with positive matcher using regex, only one side has data",
			load: `load 30s
			    metric{} 1+2x5
			    metric{} 1+2x20`,
			query: `sum(rate(metric{err=~".+"}[5m])) / sum(rate(metric[5m]))`,
		},
		{
			name: "binop with positive matcher using regex, both sides have data",
			load: `load 30s
			    metric{} 1+2x5
			    metric{err="FooBarKey"} 1+2x20`,
			query: `sum(rate(metric{err=~".+"}[5m])) / sum(rate(metric[5m]))`,
		},
		{
			name: "binop with negative matcher using regex, only one side has data",
			load: `load 30s
			    metric{} 1+2x5
			    metric{} 1+2x20`,
			query: `sum(rate(metric{err!~".+"}[5m])) / sum(rate(metric[5m]))`,
		},
		{
			name: "binop with negative matcher using regex, both sides have data",
			load: `load 30s
			    metric{} 1+2x5
			    metric{err="FooBarKey"} 1+2x20`,
			query: `sum(rate(metric{err!~".+"}[5m])) / sum(rate(metric[5m]))`,
		},
		{
			name: "scalar func with NaN",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} NaN`,
			query: `scalar(http_requests_total)`,
		},
		{
			name: "scalar func with aggr",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `scalar(max(http_requests_total))`,
		},
		{
			name: "scalar func with aggr and number on right",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `scalar(max(http_requests_total)) + 10`,
		},
		{
			name: "scalar func with aggr and number on left",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `10 + scalar(max(http_requests_total))`,
		},
		{
			name: "quantile with param series",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50
			    param_series 0+0.1x50`,
			query: `quantile(scalar(param_series), rate(http_requests_total[1m]))`,
		},
		{
			name: "quantile with param series that evaluates to NaN",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50
			    param_series NaN+0x50`,
			query: `quantile(scalar(param_series), rate(http_requests_total[1m]))`,
		},
		{
			name: "quantile with non-existing param series",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `quantile(scalar(non_existent), rate(http_requests_total[1m]))`,
		},
		{
			name: "clamp",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp(http_requests_total, 5, 10)`,
		},
		{
			name: "clamp_min",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp_min(http_requests_total, 10)`,
		},
		{
			name: "complex func query",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp(1 - http_requests_total, 10 - 5, 10)`,
		},
		{
			name: "func within func query",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp(irate(http_requests_total[30s]), 10 - 5, 10)`,
		},
		{
			name: "aggr within func query",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp(rate(http_requests_total[30s]), 10 - 5, 10)`,
		},
		{
			name: "func with scalar arg that selects storage",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp_min(http_requests_total, scalar(max(http_requests_total)))`,
		},
		{
			name: "func with scalar arg that selects storage + number",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp_min(http_requests_total, scalar(max(http_requests_total)) + 10)`,
		},
		{
			name: "histogram quantile",
			load: `load 30s
			    http_requests_total{pod="nginx-1", le="1"} 1+3x10
			    http_requests_total{pod="nginx-2", le="1"} 2+3x10
			    http_requests_total{pod="nginx-1", le="2"} 1+2x10
			    http_requests_total{pod="nginx-2", le="2"} 2+2x10
			    http_requests_total{pod="nginx-2", le="5"} 3+2x10
			    http_requests_total{pod="nginx-1", le="+Inf"} 1+1x10
			    http_requests_total{pod="nginx-2", le="+Inf"} 4+1x10`,
			query: `histogram_quantile(0.9, http_requests_total)`,
		},
		{
			name: "histogram quantile on malformed data",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+3x10
			    http_requests_total{pod="nginx-2"} 2+3x10`,
			query: `histogram_quantile(0.9, http_requests_total)`,
		},
		{
			name: "histogram quantile on partially malformed data",
			load: `load 30s
			    http_requests_total{pod="nginx-1", le="1"} 1+3x10
			    http_requests_total{pod="nginx-2", le="2"} 2+3x10
			    http_requests_total{pod="nginx-3"} 3+3x10
			    http_requests_total{pod="nginx-4"} 4+3x10`,
			query: `histogram_quantile(0.9, http_requests_total)`,
		},
		{
			name: "histogram quantile on malformed, interleaved data",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+3x10
			    http_requests_total{pod="nginx-2"} 2+3x10
			    http_requests_total{pod="nginx-3", le="0.05"} 2+3x10
			    http_requests_total{pod="nginx-4", le="0.1"} 2+3x10`,
			query: `histogram_quantile(0.9, http_requests_total)`,
		},
		{
			name: "histogram quantile on malformed, interleaved data 2",
			load: `load 30s
			    http_requests_total{pod="nginx-1", le="0.01"} 1+3x10
			    http_requests_total{pod="nginx-2", le="0.02"} 2+3x10
			    http_requests_total{pod="nginx-3"} 2+3x10
			    http_requests_total{pod="nginx-4"} 2+3x10`,
			query: `histogram_quantile(0.9, http_requests_total)`,
		},
		{
			name: "histogram quantile on malformed, interleaved data 3",
			load: `load 30s
			    http_requests_total{pod="nginx-1", le="0.01"} 1+3x10
			    http_requests_total{pod="nginx-2"} 2+3x10
			    http_requests_total{pod="nginx-3"} 2+3x10
			    http_requests_total{pod="nginx-4", le="0.03"} 2+3x10`,
			query: `histogram_quantile(0.9, http_requests_total)`,
		},
		{
			name: "histogram quantile on malformed, interleaved data 4",
			load: `load 30s
			    http_requests_total{pod="nginx-1", le="0.01"} 1+3x10
			    http_requests_total{pod="nginx-2"} 2+3x10
			    http_requests_total{pod="nginx-2", le="0.05"} 2+3x10
			    http_requests_total{pod="nginx-2", le="0.2"} 2+3x10
			    http_requests_total{pod="nginx-3"} 2+3x10
			    http_requests_total{pod="nginx-4", le="0.03"} 2+3x10`,
			query: `histogram_quantile(0.9, http_requests_total)`,
		},
		{
			name: "histogram quantile with sum",
			load: `load 30s
			    http_requests_total{pod="nginx-1", le="1"} 1+3x10
			    http_requests_total{pod="nginx-2", le="1"} 2+3x10
			    http_requests_total{pod="nginx-1", le="2"} 1+2x10
			    http_requests_total{pod="nginx-2", le="2"} 2+2x10
			    http_requests_total{pod="nginx-2", le="5"} 3+2x10
			    http_requests_total{pod="nginx-1", le="+Inf"} 1+1x10
			    http_requests_total{pod="nginx-2", le="+Inf"} 4+1x10`,
			query: `histogram_quantile(0.9, sum by (pod, le) (rate(http_requests_total[2m])))`,
		},
		{
			name: "histogram quantile with scalar operator",
			load: `load 30s
			    quantile{pod="nginx-1", le="1"} 1+1x2
			    http_requests_total{pod="nginx-1", le="1"} 1+3x10
			    http_requests_total{pod="nginx-2", le="1"} 2+3x10
			    http_requests_total{pod="nginx-1", le="2"} 1+2x10
			    http_requests_total{pod="nginx-2", le="2"} 2+2x10
			    http_requests_total{pod="nginx-2", le="5"} 3+2x10
			    http_requests_total{pod="nginx-1", le="+Inf"} 1+1x10
			    http_requests_total{pod="nginx-2", le="+Inf"} 4+1x10`,
			query: `histogram_quantile(scalar(max(quantile)), http_requests_total)`,
		},
		{
			name: "topk",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `topk(2, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "topk with float64 parameter",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `topk(3.5, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "topk with float64 parameter that gets truncated to 0",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `topk(0.5, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "topk with float64 parameter that does not fit int64",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `
topk(
  1000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000,
  http_requests_total
)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "topk with NaN",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `topk(NaN, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name:  "topk with NaN and no matching series",
			query: `topk(NaN, not_there)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "topk with NaN comparison",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} NaN
			    http_requests_total{pod="nginx-2", route="/"}  NaN`,
			query: `topk by (route) (1, http_requests_total)`,
		},
		{
			name: "nested topk error that should not be skipped",
			load: `load 30s
			    X 1+1x50`,
			query: `topk(0, topk(NaN, X))`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "topk wrapped by another aggregate",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `max(topk by (series) (2, http_requests_total))`,
			end:   time.Unix(3000, 0),
		},
		{
			name: "topk on empty result",
			load: `load 30s
			    metric_a 1+1x2`,
			query: `topk(2, histogram_quantile(0.1, metric_b))`,
		},
		{
			name: "topk by",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `topk by (series) (2, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "topk with simple expression",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `topk by (series) (2 - 1, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "topk with expression",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `topk by (series) (scalar(min(http_requests_total)), http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(500, 0),
			step:  2 * time.Second,
		},
		{
			name: "topk with expression as argument not returning any value",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `topk by (series) (scalar(min(non_existent_metric)), http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(500, 0),
			step:  2 * time.Second,
		},
		{
			name: "bottomK",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `bottomk(2, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "bottomK by",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `bottomk by (series) (2, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "limitK",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x50
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `limitk(2, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "limitK with negative value as param",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50`,
			query: `limitk(-2, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "limitK by (series)",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x50
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `limitk(2, http_requests_total) by (pod)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "limitK with returning all samples",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x50
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `count(limitk(100, http_requests_total) by (pod))`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "limitK but a sample might not present at last few timestamps",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x50
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x40
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `limitk(2, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "limit_ratio",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x50
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `limit_ratio(0.65, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "limit_ratio by (series)",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+2.1x50
			    http_requests_total{pod="nginx-5", series="1"} 2+1.3x40
			    http_requests_total{pod="nginx-3", series="2"} 5+3.4x50
			    http_requests_total{pod="nginx-7", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 2.5+2.3x50`,
			query: `limit_ratio(0.3, http_requests_total) by (series)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "limit_ratio with ratio exceeding ratio limit", // in limit_ratio exceeded ratio limit should be capped to -1 or 1 (whichever is relatively closer)
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+2.1x50
			    http_requests_total{pod="nginx-6", series="1"} 2+1.3x40
			    http_requests_total{pod="nginx-4", series="2"} 5+3.4x30
			    http_requests_total{pod="nginx-9", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-2", series="2"} 2.5+2.3x50`,
			query: `limit_ratio(23456, http_requests_total) and limit_ratio(-4567, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "limit_ratio with NaN value as ratio param",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+2.1x50
			    http_requests_total{pod="nginx-5", series="1"} 2+1.3x40
			    http_requests_total{pod="nginx-3", series="2"} 5+3.4x50
			    http_requests_total{pod="nginx-7", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 2.5+2.3x50`,
			query: `limit_ratio(NaN, http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "combined kaggregates",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+2.1x50
			    http_requests_total{pod="nginx-5", series="1"} 2+1.3x50
			    http_requests_total{pod="nginx-3", series="2"} 5+3.4x50
			    http_requests_total{pod="nginx-7", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-4", series="4"} 2.5+2.3x50`,
			query: `limitk(5, topk(3, limit_ratio(0.8, http_requests_total)) or bottomk(3, limit_ratio(-0.2, http_requests_total)))`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "sgn",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} -10+1x50`,
			query: `sgn(http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(3000, 0),
			step:  2 * time.Second,
		},
		{
			name: "sort_desc",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="2"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="2"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `sort_desc(http_requests_total)`,
		},
		{
			name: "count by __name__ label",
			load: `load 30s
			    foo 1+1x5
			    bar 2+2x5`,
			query: `count by (__name__) ({__name__=~".+"})`,
		},
		{
			name: "scalar with bool",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-3", series="3"} 6+0.8x60
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `scalar(avg_over_time({__name__="http_requests_total"}[3m])) > bool 0.9464749352949011`,
		},
		{
			name: "repro https://github.com/thanos-io/promql-engine/issues/239",
			load: `load 30s
			    storage_used{storage_index="1010"} 65x20
			    storage_used{storage_index="1011"} 125x20
			    storage_used{storage_index="1012"} 0x20
			    storage_used{storage_index="20"} 2290380x20
			    storage_used{storage_index="30"} 397304x20
			    storage_used{storage_index="40"} 5590832x20
			    storage_used{storage_index="41"} 65559832x20
			    storage_used{storage_index="42"} 3516400x20
			    storage_info{storage_info="Config", storage_index="40"} 1x20
			    storage_info{storage_info="Log", storage_index="41"} 1x20
			    storage_info{storage_info="Mem", storage_index="20"} 1x20
			    storage_info{storage_info="Root", storage_index="42"} 1x20
			    storage_info{storage_info="Swap", storage_index="30"} 1x20`,
			query: `
avg by (storage_info) (
    storage_used
  * on (instance, storage_index) group_left (storage_info)
    (sum by (instance, storage_index, storage_info) (storage_info))
)`,
		},
		{
			name: "absent with partial data in range",
			load: `load 30s
			    existent{job="myjob"} 1 1 1`,
			query: `absent(existent{job="myjob"})`,
		},
		{
			name:  "absent with no data in range",
			load:  `load 30s`,
			query: `absent(nonexistent{job="myjob"})`,
		},
		{
			name:  "absent_over_time with no data in range",
			query: `absent_over_time(non_existent[10m])`,
		},
		{
			name: "absent_over_time with data in range",
			load: `load 30s
			    X{a="b"}  1x10`,
			query: `absent_over_time(X{a="b"}[10m])`,
		},
		{
			name: "absent_over_time - present but out of range",
			load: `load 30s
			    X{a="b"}  1x10`,
			query: `absent_over_time(X{a="b"}[1m])`,
			start: time.Unix(600, 0),
		},
		{
			name: "absent_over_time - absent because of label",
			load: `load 30s
			    X{a="b"}  1x10`,
			query: `absent_over_time(X{a!="b"}[1m])`,
		},
		{
			name: "subquery in binary expression",
			load: `load 60s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40`,
			query: `http_requests_total * (sum_over_time(http_requests_total[5m:1m]) > 0)`,
		},
		{
			name: "sum_over_time subquery with outer step larger than inner step",
			load: `load 60s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40`,
			query: `sum_over_time(sum_over_time(http_requests_total[2m])[5m:1m])`,
		},
		{
			name: "sum_over_time subquery with outer step equal to inner step",
			load: `load 60s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40`,
			query: `sum_over_time(sum_over_time(http_requests_total[2m])[5m:30s])`,
		},
		{
			name: "sum_over_time subquery with outer step smaller than inner step",
			load: `load 60s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40`,
			query: `sum_over_time(sum_over_time(http_requests_total[2m])[5m:15s])`,
		},
		{
			name: "sum_over_time subquery with aggregation",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2x50`,
			query: `sum_over_time(sum by (pod) (http_requests_total)[5m:1m])`,
		},
		{
			name: "pinned subquery with dynamic quantile",
			load: `load 30s
			    metric 1+1x40`,
			query:         `quantile_over_time((time() % 120) / 120, metric[2m1s:30s] @ 120.000)`,
			start:         time.Unix(120, 0),
			end:           time.Unix(1200, 0),
			step:          30 * time.Second,
			expectSuccess: true,
		},
		{
			name: "pinned subquery with dynamic quantile and offset",
			load: `load 30s
			    metric 1+1x40`,
			query:         `quantile_over_time((time() % 120) / 120, metric[2m1s:30s] @ 120.000 offset 30s)`,
			start:         time.Unix(120, 0),
			end:           time.Unix(1200, 0),
			step:          30 * time.Second,
			expectSuccess: true,
		},
		{
			name: "pinned subquery with dynamic predict_linear",
			load: `load 30s
			    metric 1+1x40`,
			query:         `predict_linear(metric[2m1s:30s] @ 120.000, time())`,
			start:         time.Unix(120, 0),
			end:           time.Unix(1200, 0),
			step:          30 * time.Second,
			expectSuccess: true,
		},
		{
			name: "pinned subquery with dynamic predict_linear and offset",
			load: `load 30s
			    metric 1+1x40`,
			query:         `predict_linear(metric[2m1s:30s] @ 120.000 offset 30s, time())`,
			start:         time.Unix(120, 0),
			end:           time.Unix(1200, 0),
			step:          30 * time.Second,
			expectSuccess: true,
		},
		{
			name: "rate subquery with outer @ modifier",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2x50`,
			query: `rate(http_requests_total[20s:10s] @ 100.000)`,
		},
		{
			name: "rate subquery with offset",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+2x40`,
			query: `rate(http_requests_total[20s:10s] offset 20s)`,
		},
		{
			name: "fuzz absent_over_time empty matcher",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 41.00+0.20x40
			    http_requests_total{pod="nginx-2", route="/"}  1+2.41x40`,
			query: `absent_over_time({__name__="http_requests_total",route=""}[4m])`,
			start: time.UnixMilli(170000),
			end:   time.UnixMilli(170000),
		},
		{
			name: "predict_linear",
			load: `load 1m
			    native_histogram {{sum:100 count:100}} {{sum:103 count:103}} {{sum:106 count:106}} {{sum:109 count:109}} {{sum:112 count:112}} {{sum:3 count:3 counter_reset_hint:reset}} {{sum:6 count:6}}+{{sum:3 count:3}}x5`,
			query: `increase(native_histogram[10m:3m])`,
			start: time.UnixMilli(10 * 60 * 1000),
		},
		{
			name: "utf-8 label",
			load: `load 10s
			    http_requests_total{"label:name"="labelvalue"} 1+2x40`,
			query: `rate(http_requests_total{"label:name"="labelvalue"}[20s:10s] offset 20s)`,
		},
		{
			name: "native histogram sum compact",
			load: `load 2m
			    http_request_duration_seconds{pod="nginx-1"} {{schema:0 count:3 sum:14.00 buckets:[1 2]}}+{{schema:0 count:4 buckets:[1 2 1]}}x20
			    http_request_duration_seconds{pod="nginx-2"} {{schema:0 count:2 sum:14.00 buckets:[2]}}+{{schema:0 count:6 buckets:[2 2 2]}}x20`,
			query: `--sum by (pod) ({__name__="http_request_duration_seconds"})`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(0),
			step:  0,
		},
		{
			name: "native histogram scalar compact",
			load: `load 2m
			    http_request_duration_seconds{pod="nginx-1"} {{schema:0 count:3 sum:14.00 buckets:[1 2]}}+{{schema:0 count:20 buckets:[1 2 17]}}x20
			    http_request_duration_seconds{pod="nginx-2"} {{schema:0 count:2 sum:14.00 buckets:[2]}}+{{schema:0 count:38 buckets:[2 2 34]}}x20`,
			query: `({__name__="http_request_duration_seconds"} offset -2s * pi())`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(300000),
			step:  15 * time.Second,
		},
		{
			name: "native histogram nested binary#1",
			load: `load 2m
			    http_request_duration_seconds{pod="nginx-1"} {{schema:0 count:3 sum:14.00 buckets:[1 2]}}+{{schema:0 count:4 buckets:[1 2 1]}}x20
			    http_request_duration_seconds{pod="nginx-2"} {{schema:0 count:2 sum:14.00 buckets:[2]}}+{{schema:0 count:6 buckets:[2 2 2]}}x20
			    http_request_duration_seconds{pod="nginx-3"} {{schema:0 count:2 sum:14.00 buckets:[2]}}+{{schema:0 count:6 buckets:[2 2 2]}}x20`,
			query: `
  avg(http_request_duration_seconds)
or
  (http_request_duration_seconds + http_request_duration_seconds{pod!="nginx-1"})`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(60),
			step:  15 * time.Second,
		},
		{
			name: "native histogram nested binary#2",
			load: `load 2m
			    http_request_duration_seconds{pod="nginx-1"} {{schema:0 count:3 sum:14.00 buckets:[1 2]}}+{{schema:0 count:4 buckets:[1 2 1]}}x20
			    http_request_duration_seconds{pod="nginx-2"} {{schema:0 count:2 sum:14.00 buckets:[2]}}+{{schema:0 count:6 buckets:[2 2 2]}}x20
			    http_request_duration_seconds{pod="nginx-3"} {{schema:0 count:2 sum:14.00 buckets:[2]}}+{{schema:0 count:6 buckets:[2 2 2]}}x20`,
			query: `
  count(http_request_duration_seconds offset -3m3s)
*
  -(
      group by (pod) (http_request_duration_seconds)
    or
      avg by (__name__) (http_request_duration_seconds{pod=~"ngi.*"} @ end())
  )`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(124000),
			step:  15 * time.Second,
		},
		{
			name: "fuzz native histogram approx float comparison",
			load: `load 2m
			    http_request_duration_seconds{pod="nginx-1"} {{schema:0 count:30 sum:14.00 buckets:[27 2 1]}}+{{schema:0 count:30 buckets:[27 2 1]}}x20
			    http_request_duration_seconds{pod="nginx-2"} {{schema:-2 count:58 sum:4368.00 buckets:[54 2 2]}}+{{schema:-2 count:58 buckets:[54 2 2]}}x30`,
			query: `
-(
    -{__name__="http_request_duration_seconds"}
  /
    histogram_stdvar({__name__="http_request_duration_seconds"})
)`,
			start: time.UnixMilli(83000),
			end:   time.UnixMilli(160000),
			step:  time.Minute + 16*time.Second,
		},
		{
			// The matching low-card series for the pod changes its included (ns)
			// label across the query window. Each output label set must become
			// its own series, matching Prometheus, rather than collapsing onto a
			// single representative series.
			name: "group_left with included label changing across the window",
			load: `load 30s
			    metric_a{pod="x"} 1 1 1 1 1
			    metric_b{pod="x", ns="a"} 1 1 _ _ _
			    metric_b{pod="x", ns="b"} _ _ 1 1 1`,
			query: `metric_a * on (pod) group_left (ns) metric_b`,
			start: time.Unix(0, 0),
			end:   time.Unix(120, 0),
			step:  30 * time.Second,
		},
		{
			name: "native histogram timestamp",
			load: `load 2m
			    http_request_duration_seconds{pod="nginx-1"} {{schema:0 count:3 sum:14.00 buckets:[1 2]}}+{{schema:0 count:4 buckets:[1 2 1]}}x20
			    http_request_duration_seconds{pod="nginx-2"} 1x1 {{schema:0 count:2 sum:14.00 buckets:[2]}}+{{schema:0 count:6 buckets:[2 2 2]}}x10`,
			query: `--timestamp(-{__name__="http_request_duration_seconds"} offset 8s)`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(300000),
			step:  15 * time.Second,
		},
		{
			name: "timestamp with sub-second steps",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x10
			    http_request_duration_seconds{pod="nginx-2"} {{schema:0 count:3 sum:14.00 buckets:[1 2]}}x10`,
			query:         `timestamp(-{__name__=~"http_request.*"})`,
			expectSuccess: true,
			start:         time.UnixMilli(60500),
			end:           time.UnixMilli(120500),
			step:          1500 * time.Millisecond,
		},
		{
			name: "bitwise operators",
			load: `load 30s
			    device_status{instance="a", device="0"} 0+5x40
			    device_status{instance="b", device="0"} 1.5+1x40
			    alarm_mask{instance="a"} 64x40
			    alarm_mask{instance="b"} -4x40`,
			query: `
  (device_status bitand on (instance) group_left () alarm_mask) + (device_status bitor 3)
-
  (device_status bitxor 7)`,
		},
		{
			name: "matcher propagation ignores type and unit labels",
			load: `load 30s
			    a{__type__="counter", p="1"} 5+1x40
			    b{__type__="gauge", p="1"} 3+1x40`,
			query: `a{__type__="counter"} bitand b`,
		},
		{
			name: "matcher propagation keeps repeated label matchers",
			load: `load 30s
			    a{__type__="gauge", p="x"} 2x40
			    b{__type__="counter", p="x"} 3x40`,
			query: `a{__type__="gauge",p!="x",p="x"} + b{__type__="counter"}`,
		},
		{
			name: "matcher propagation keeps duplicate match groups of the other side",
			load: `load 30s
			    a{__type__="gauge", p="1"} 2x40
			    b{__type__="counter", p="1"} 3x40
			    b{__type__="counter", __unit__="bytes", p="2"} 3x40
			    b{__type__="counter", __unit__="seconds", p="2"} 3x40`,
			query: `a{__type__="gauge",p="1"} + b{__type__="counter"}`,
		},
		{
			name: "matcher propagation keeps type with on",
			load: `load 30s
			    a{__type__="counter", p="1"} 5+1x40
			    b{__type__="counter", p="1"} 3+1x40
			    b{__type__="gauge", p="2"} 3+1x40`,
			query: `a{__type__="counter"} / on (__type__) b`,
		},
		{
			name: "absent drops type and unit labels",
			load: `load 30s
			    m{job="x"} 1x40`,
			query: `absent(missing{__type__="counter",__unit__="bytes",job="api"})`,
		},
		{
			name: "absent_over_time drops type and unit labels",
			load: `load 30s
			    m{job="x"} 1x40`,
			query: `absent_over_time(missing{__type__="counter",__unit__="bytes",job="api"}[1m])`,
		},
		{
			name: "bitwise constants in function arguments",
			load: `load 30s
			    m{p="1"} 1+1x40
			    m{p="2"} 3+2x40`,
			query: `
  quantile_over_time((3 bitxor 2) / 2, m[2m]) + predict_linear(m[2m], 2 bitor 1)
+
  quantile_over_time(5 bitand 1, m[2m])`,
		},
		{
			name: "atan2 constant in function arguments",
			load: `load 30s
			    m{p="1"} 1+1x40`,
			query: `quantile_over_time(0 atan2 1, m[2m])`,
		},
		{
			name: "group_left rejects matches that differ only by type",
			load: `load 30s
			    u{__type__="counter", p="1"} 1x40
			    u{__type__="gauge", p="1"} 1x40
			    b{p="1"} 3x40`,
			query: `u bitand ignoring () group_left () b`,
		},
		{
			name: "grouped matches skip incompatible histogram pairs before the uniqueness check",
			load: `load 30s
			    u{__type__="gauge", p="1"} 2x40
			    u{__type__="histogram", p="1"} {{schema:0 count:1 sum:2 buckets:[1]}}x40
			    b{p="1"} 3x40`,
			query: `
  (u + ignoring () group_left () b) + (b - ignoring () group_right () u)
+
  (u == bool ignoring () group_left () b)`,
		},
		{
			name: "one-to-one matches skip incompatible histogram pairs before the uniqueness check",
			load: `load 30s
			    u{__type__="gauge", p="1"} 2x40
			    u{__type__="histogram", p="1"} {{schema:0 count:1 sum:2 buckets:[1]}}x40
			    b{p="1"} 3x40`,
			query: `u + b`,
		},
		{
			name: "group_left with included labels that repeat result labels",
			load: `load 30s
			    a{__type__="counter"} 1 stale
			    a{__type__="gauge"} 2 2
			    r{__type__="counter", q="x"} 3 stale
			    r{__type__="gauge", q="a"} 4 stale
			    r{__type__="gauge", q="x"} _ {{schema:0 count:1 sum:2 buckets:[1]}}`,
			query: `a + on (__type__) group_left (q) r`,
		},
		{
			name: "group_left keeps unique matches",
			load: `load 30s
			    u{__type__="counter", p="1", q="a"} 1x40
			    u{__type__="gauge", p="1", q="b"} 1x40
			    b{p="1"} 3x40`,
			query: `u + on (p) group_left () b`,
		},
		{
			name: "count_values without drops a metadata value label",
			load: `load 30s
			    m{p="1"} 5x40
			    m{p="2"} 10x40
			    m{p="3"} 15x40`,
			query: `count_values without (p) ("__type__", m)`,
		},
		{
			name: "count_values without drops a listed value label",
			load: `load 30s
			    m{p="1", q="a"} 5x40
			    m{p="2", q="a"} 10x40`,
			query: `count_values without (p) ("p", m)`,
		},
		{
			name: "ignoring matching drops type and unit labels",
			load: `load 30s
			    http_requests_total{__type__="counter", __unit__="requests", pod="nginx-1", env="prod"} 1+1x40
			    http_requests_capacity{__type__="gauge", pod="nginx-1", env="dev"} 100+1x40`,
			query: `http_requests_total / ignoring (env) http_requests_capacity`,
		},
		{
			name: "default matching ignores type and unit labels",
			load: `load 30s
			    http_requests_total{__type__="counter", pod="nginx-1"} 1+1x40
			    http_requests_capacity{__type__="gauge", pod="nginx-1"} 100+1x40`,
			query: `http_requests_total / http_requests_capacity`,
		},
		{
			name: "without grouping drops type and unit labels",
			load: `load 30s
			    http_requests_total{__type__="counter", __unit__="requests", pod="nginx-1"} 1+1x40
			    http_requests_total{__type__="gauge", pod="nginx-1"} 2+2x40
			    http_requests_total{pod="nginx-2"} 3+3x40`,
			query: `sum without (pod) (http_requests_total)`,
		},
		{
			name: "count_values without drops type and unit labels",
			load: `load 30s
			    http_requests_total{__type__="counter", __unit__="requests", pod="nginx-1"} 1x40
			    http_requests_total{__type__="gauge", pod="nginx-2"} 1x40`,
			query: `count_values without (pod) ("value", http_requests_total)`,
		},
		{
			name: "topk without keeps input labels",
			load: `load 30s
			    http_requests_total{__type__="counter", pod="nginx-1"} 1+1x40
			    http_requests_total{__type__="gauge", pod="nginx-2"} 2+2x40`,
			query: `topk without (pod) (1, http_requests_total)`,
		},
	}

	disableOptimizerOpts := []bool{true, false}
	lookbackDeltas := []time.Duration{0, 30 * time.Second, time.Minute, 5 * time.Minute, 10 * time.Minute}
	for _, lookbackDelta := range lookbackDeltas {
		// The subtests run in parallel, after the loop: each needs its own copy.
		opts := opts
		opts.LookbackDelta = lookbackDelta
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				storage := teststorage.LoadedStorage(t, tc.load)
				defer storage.Close()

				if tc.start.Equal(time.Time{}) {
					tc.start = start
				}
				if tc.end.Equal(time.Time{}) {
					tc.end = end
				}
				if tc.step == 0 {
					tc.step = step
				}
				for _, disableOptimizers := range disableOptimizerOpts {
					t.Run(fmt.Sprintf("disableOptimizers=%v", disableOptimizers), func(t *testing.T) {
						optimizers := logicalplan.AllOptimizers
						if disableOptimizers {
							optimizers = logicalplan.NoOptimizers
						}
						newEngineOpts := opts
						newEngineOpts.LogicalOptimizers = optimizers
						// Set to 1 to make sure batching is tested.
						newEngineOpts.SelectorBatchSize = 1
						newEngine := engine.New(newEngineOpts)
						ctx := context.Background()
						q1, err := newEngine.NewRangeQuery(ctx, storage, nil, tc.query, tc.start, tc.end, tc.step)
						testutil.Ok(t, err)
						defer q1.Close()
						newResult := q1.Exec(ctx)

						oldEngine := promql.NewEngine(prometheusEngineOpts(opts))
						q2, err := oldEngine.NewRangeQuery(ctx, storage, nil, tc.query, tc.start, tc.end, tc.step)
						testutil.Ok(t, err)
						defer q2.Close()
						oldResult := q2.Exec(ctx)

						if tc.expectSuccess {
							testutil.Ok(t, oldResult.Err)
							testutil.Ok(t, newResult.Err)
						}
						testutil.WithGoCmp(comparer).Equals(t, oldResult, newResult, queryExplanation(q1))
					})
				}
			})
		}
	}
}

// mergeWithSampleDedup merges samples from series with the same labels,
// removing samples with identical timestamps.
func mergeWithSampleDedup(series []*mockSeries) []storage.Series {
	index := make(map[uint64]*mockSeries)
	for _, s := range series {
		hash := s.Labels().Hash()
		existing, ok := index[hash]
		if !ok {
			// Make a copy to avoid modifying the original series
			// when merging samples.
			index[hash] = &mockSeries{
				labels:     s.labels,
				timestamps: s.timestamps,
				values:     s.values,
			}
			continue
		}
		existing.timestamps = append(existing.timestamps, s.timestamps...)
		existing.values = append(existing.values, s.values...)
	}

	for _, s := range index {
		sort.Sort(byTimestamps(*s))
		// Remove exact timestamp duplicates.
		i := 1
		for i < len(s.timestamps) {
			if s.timestamps[i] == s.timestamps[i-1] {
				s.timestamps = slices.Delete(s.timestamps, i, i+1)
				s.values = slices.Delete(s.values, i, i+1)
			} else {
				i++
			}
		}
	}

	sset := make([]storage.Series, 0, len(index))
	for _, s := range index {
		sset = append(sset, s)
	}
	return sset
}

func TestWarnings(t *testing.T) {
	querier := &storage.MockQueryable{
		MockQuerier: &storage.MockQuerier{
			SelectMockFunction: func(sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
				return newWarningsSeriesSet(annotations.New().Add(errors.New("test warning")))
			},
		},
	}

	var (
		start = time.UnixMilli(0)
		end   = time.UnixMilli(600)
		step  = 30 * time.Second
	)

	cases := []struct {
		name          string
		query         string
		expectedWarns annotations.Annotations
	}{
		{
			name:  "single select call",
			query: `http_requests_total`,
			expectedWarns: annotations.New().Add(
				errors.New("test warning"),
			),
		},
		{
			name:  "multiple select calls",
			query: `sum(http_requests_total) / sum(http_responses_total)`,
			expectedWarns: annotations.New().Add(
				errors.New("test warning"),
			),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			newEngine := engine.New(engine.Opts{Timeout: 1 * time.Hour})
			q1, err := newEngine.NewRangeQuery(context.Background(), querier, nil, tc.query, start, end, step)
			testutil.Ok(t, err)

			res := q1.Exec(context.Background())
			testutil.Ok(t, res.Err)
			testutil.WithGoCmp(cmp.Comparer(func(err1, err2 error) bool {
				return err1.Error() == err2.Error()
			})).Equals(t, tc.expectedWarns, res.Warnings)
		})
	}
}

type scannersWithWarns struct {
	warn         error
	promScanners *prometheus.Scanners
}

func newScannersWithWarns(warn error, qOpts *query.Options, lplan logicalplan.Plan) (*scannersWithWarns, error) {
	scanners, err := prometheus.NewPrometheusScanners(&storage.MockQueryable{
		MockQuerier: storage.NoopQuerier(),
	}, qOpts, lplan)
	if err != nil {
		return nil, err
	}
	return &scannersWithWarns{
		warn:         warn,
		promScanners: scanners,
	}, nil
}

func (s *scannersWithWarns) Close() error { return nil }

func (s scannersWithWarns) NewVectorSelector(ctx context.Context, opts *query.Options, hints storage.SelectHints, selector logicalplan.VectorSelector) (model.VectorOperator, error) {
	warnings.AddToContext(s.warn, ctx)
	return s.promScanners.NewVectorSelector(ctx, opts, hints, selector)
}

func (s scannersWithWarns) NewMatrixSelector(ctx context.Context, opts *query.Options, hints storage.SelectHints, selector logicalplan.MatrixSelector, call logicalplan.FunctionCall) (model.VectorOperator, error) {
	warnings.AddToContext(s.warn, ctx)
	return s.promScanners.NewMatrixSelector(ctx, opts, hints, selector, call)
}

func TestWarningsPlanCreation(t *testing.T) {
	var (
		opts         = engine.Opts{Timeout: 1 * time.Hour}
		expectedWarn = errors.New("test warning")
	)

	scnrs, err := newScannersWithWarns(expectedWarn, &query.Options{}, nil)
	testutil.Ok(t, err)
	newEngine := engine.NewWithScanners(opts, scnrs)
	q1, err := newEngine.NewRangeQuery(context.Background(), nil, nil, "http_requests_total", time.UnixMilli(0), time.UnixMilli(600), 30*time.Second)
	testutil.Ok(t, err)

	res := q1.Exec(context.Background())
	testutil.Ok(t, res.Err)
	testutil.WithGoCmp(cmp.Comparer(func(err1, err2 error) bool {
		return err1.Error() == err2.Error()
	})).Equals(t, annotations.New().Add(expectedWarn), res.Warnings)

}

// TestBinaryMatchingErrorMessages checks that binary matching errors have the
// same messages as in Prometheus, which TestQueriesAgainstOldEngine does not
// compare.
func TestBinaryMatchingErrorMessages(t *testing.T) {
	t.Parallel()
	load := `load 30s
	    a{p="1"} 1
	    u{__type__="counter", p="1"} 1
	    u{__type__="gauge", p="1"} 1
	    b{p="1"} 3
	    x{__type__="counter", __unit__="bytes"} 1
	    y{__type__="gauge", __unit__="bytes"} 1
	    z{__type__="counter", __unit__="seconds"} 1
	    r{__type__="counter"} 2
	    r{__type__="gauge"} 3`
	cases := []string{
		`a + u`,
		`u bitand ignoring() group_left b`,
		// The duplicate result of the counter match group is not the last
		// result given by its labels: the one of the gauge group comes between.
		`{__name__=~"x|y|z"} + on(__type__) group_left r`,
		// The check comes before filtering the comparison.
		`b < ignoring() group_right(__type__) u`,
	}
	storage := teststorage.LoadedStorage(t, load)
	defer storage.Close()
	opts := engine.Opts{Timeout: time.Hour, MaxSamples: 1e10}
	for _, query := range cases {
		t.Run(query, func(t *testing.T) {
			ctx := context.Background()
			oldQ, err := promql.NewEngine(prometheusEngineOpts(opts)).NewInstantQuery(ctx, storage, nil, query, time.Unix(0, 0))
			testutil.Ok(t, err)
			defer oldQ.Close()
			oldResult := oldQ.Exec(ctx)
			testutil.NotOk(t, oldResult.Err)

			newQ, err := engine.New(opts).NewInstantQuery(ctx, storage, nil, query, time.Unix(0, 0))
			testutil.Ok(t, err)
			defer newQ.Close()
			newResult := newQ.Exec(ctx)
			testutil.NotOk(t, newResult.Err)
			testutil.Equals(t, oldResult.Err.Error(), newResult.Err.Error())
		})
	}
}

// TestVectorMatching compares vector matching with Prometheus, error messages
// included, over a range and at each of its steps.
func TestVectorMatching(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		load  string
		query string
		start time.Time
	}{
		{
			name: "a float of the low card side after a histogram",
			load: `load 30s
			    a 2 2 2
			    b {{schema:0 sum:4 count:2 buckets:[2]}} 3 {{schema:0 sum:4 count:2 buckets:[2]}}`,
			query: `a + b`,
		},
		{
			name: "a float of the low card side after a histogram, multiplied",
			load: `load 30s
			    a 2 2 2
			    b {{schema:0 sum:4 count:2 buckets:[2]}} 3 {{schema:0 sum:4 count:2 buckets:[2]}}`,
			query: `a * b`,
		},
		{
			name: "a float of the low card side after a histogram, with included labels",
			load: `load 30s
			    a{p="1"} 2 2
			    b{q="x"} {{schema:0 sum:4 count:2 buckets:[2]}} stale
			    b{q="y"} _ 3`,
			query: `a * on () group_left (q) b`,
		},
		{
			name: "group_right with a float and a histogram",
			load: `load 30s
			    a 2
			    h {{schema:0 sum:4 count:2 buckets:[2]}}`,
			query: `(a * on () group_right () h) or (h / on () group_right () a)`,
		},
		{
			name: "group_right with histograms",
			load: `load 30s
			    h {{schema:0 sum:4 count:2 buckets:[2]}}
			    g {{schema:0 sum:2 count:1 buckets:[1]}}`,
			query: `h - on () group_right () g`,
		},
		{
			name: "group_right skips incompatible pairs before the uniqueness check",
			load: `load 30s
			    a 2
			    b{__type__="gauge"} 3
			    b{__type__="histogram"} {{schema:0 sum:4 count:2 buckets:[2]}}`,
			query: `a / on () group_right () b`,
		},
		{
			name: "group_left match groups that give the same labels",
			load: `load 30s
			    a{__type__="counter"} 1
			    a{__type__="gauge"} 2
			    b{__type__="counter"} 3
			    b{__type__="gauge"} 4`,
			query: `a + on (__type__) group_left () b`,
		},
		{
			name: "aggregated match groups that give the same labels",
			load: `load 30s
			    a{__type__="counter"} 1
			    a{__type__="gauge"} 2
			    b{__type__="counter"} 3
			    b{__type__="gauge"} 4`,
			query: `sum(a + on (__type__) group_left () b)`,
		},
		{
			name: "one-to-one match groups that give the same labels",
			load: `load 30s
			    a{__type__="counter"} 1
			    a{__type__="gauge"} 2
			    b{__type__="counter"} 3
			    b{__type__="gauge"} 4`,
			query: `a + on (__type__) b`,
		},
		{
			name: "match groups that give the same labels at different steps",
			load: `load 30s
			    a{__type__="counter"} 1 _ _ _ _ _ _ _ _ _ _ _ _
			    a{__type__="gauge"} _ _ _ _ _ _ _ _ _ _ _ _ 2
			    b{__type__="counter"} 3x12
			    b{__type__="gauge"} 4x12`,
			query: `a + on (__type__) group_left () b`,
		},
		{
			name: "match groups that give the same labels, filtered by a comparison",
			load: `load 30s
			    a{__type__="counter"} 1
			    a{__type__="gauge"} 5
			    b{__type__="counter"} 3
			    b{__type__="gauge"} 4`,
			query: `a > on (__type__) group_left () b`,
		},
		{
			name: "match groups that give the same labels, with bool",
			load: `load 30s
			    a{__type__="counter"} 1
			    a{__type__="gauge"} 5
			    b{__type__="counter"} 3
			    b{__type__="gauge"} 4`,
			query: `a > bool on (__type__) group_left () b`,
		},
		{
			name: "a uniqueness error comes before a duplicate of another match group",
			load: `load 30s
			    x{__type__="counter", __unit__="bytes"} 1
			    y{__type__="gauge", __unit__="bytes"} 1
			    z{__type__="counter", __unit__="seconds"} 1
			    r{__type__="counter"} 2
			    r{__type__="gauge"} 3`,
			query: `{__name__=~"x|y|z"} + on (__type__) group_left () r`,
		},
		{
			name: "group_left with included labels that repeat result labels",
			load: `load 30s
			    a{__type__="counter"} 1 stale
			    a{__type__="gauge"} 2 2
			    r{__type__="counter", q="x"} 3 stale
			    r{__type__="gauge", q="a"} 4 stale
			    r{__type__="gauge", q="x"} _ 5`,
			query: `a + on (__type__) group_left (q) r`,
		},
		{
			name: "group_left with included labels that overwrite the high card side",
			load: `load 30s
			    a{q="1"} 1 _
			    a{q="2"} _ 2
			    b{q="x"} 3 3
			    b{q="y"} 4 4`,
			query: `a + on () group_left (q) b`,
		},
		{
			name: "group_left with included labels that overwrite the high card side at the same step",
			load: `load 30s
			    a{q="1"} 1
			    a{q="2"} 2
			    b{q="x"} 3`,
			query: `a + on () group_left (q) b`,
		},
		{
			name:  "an empty side at timestamp -1ms",
			load:  `load 30s`,
			query: `vector(1) + missing`,
			start: time.UnixMilli(-1),
		},
		{
			name:  "one-to-one at timestamp -1ms",
			load:  `load 30s`,
			query: `(vector(1) + vector(2)) or (vector(1) + on () group_left () vector(3))`,
			start: time.UnixMilli(-1),
		},
	}
	opts := engine.Opts{Timeout: time.Hour, MaxSamples: 1e10, EnableAnalysis: true}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			storage := teststorage.LoadedStorage(t, tc.load)
			defer storage.Close()
			start := tc.start
			if start.IsZero() {
				start = time.Unix(0, 0)
			}
			end := start.Add(6 * time.Minute)
			step := 30 * time.Second
			check := func(t *testing.T, oldQ, newQ promql.Query) {
				t.Helper()
				ctx := context.Background()
				oldResult, newResult := oldQ.Exec(ctx), newQ.Exec(ctx)
				if oldResult.Err != nil || newResult.Err != nil {
					testutil.NotOk(t, oldResult.Err)
					testutil.NotOk(t, newResult.Err, "Prometheus failed with: %v", oldResult.Err)
					testutil.Equals(t, oldResult.Err.Error(), newResult.Err.Error())
					return
				}
				testutil.WithGoCmp(comparer).Equals(t, oldResult, newResult, queryExplanation(newQ))
			}
			ctx := context.Background()
			t.Run("range", func(t *testing.T) {
				oldQ, err := promql.NewEngine(prometheusEngineOpts(opts)).NewRangeQuery(ctx, storage, nil, tc.query, start, end, step)
				testutil.Ok(t, err)
				defer oldQ.Close()
				newQ, err := engine.New(opts).NewRangeQuery(ctx, storage, nil, tc.query, start, end, step)
				testutil.Ok(t, err)
				defer newQ.Close()
				check(t, oldQ, newQ)
			})
			for ts := start; !ts.After(end); ts = ts.Add(step) {
				t.Run(fmt.Sprintf("instant at %d", ts.UnixMilli()), func(t *testing.T) {
					oldQ, err := promql.NewEngine(prometheusEngineOpts(opts)).NewInstantQuery(ctx, storage, nil, tc.query, ts)
					testutil.Ok(t, err)
					defer oldQ.Close()
					newQ, err := engine.New(opts).NewInstantQuery(ctx, storage, nil, tc.query, ts)
					testutil.Ok(t, err)
					defer newQ.Close()
					check(t, oldQ, newQ)
				})
			}
		})
	}
}

// TestVectorMatchingCounterResetCollisions compares with Prometheus the
// histograms whose counter reset hints conflict, which Prometheus drops before
// checking that matches are unique. Storage recomputes hints, so the series
// come from memory.
func TestVectorMatchingCounterResetCollisions(t *testing.T) {
	t.Parallel()
	histogramSeries := func(hint histogram.CounterResetHint, lbls ...string) storage.Series {
		h := &histogram.FloatHistogram{
			Count:            1,
			ZeroCount:        1,
			ZeroThreshold:    0.001,
			CounterResetHint: hint,
		}
		return promql.NewStorageSeries(promql.Series{
			Metric:     labels.FromStrings(lbls...),
			Histograms: []promql.HPoint{{T: 0, H: h}},
		})
	}
	series := []storage.Series{
		histogramSeries(histogram.CounterReset, labels.MetricName, "a"),
		histogramSeries(histogram.NotCounterReset, labels.MetricName, "b"),
		histogramSeries(histogram.CounterReset, labels.MetricName, "g", "p", "1"),
		histogramSeries(histogram.UnknownCounterReset, labels.MetricName, "g", "p", "1", "__unit__", "bytes"),
	}
	queryable := storage.QueryableFunc(func(mint, maxt int64) (storage.Querier, error) {
		return &storage.MockQuerier{SelectMockFunction: func(_ bool, _ *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
			var selected []storage.Series
		next:
			for _, s := range series {
				for _, m := range matchers {
					if !m.Matches(s.Labels().Get(m.Name)) {
						continue next
					}
				}
				selected = append(selected, s)
			}
			return newTestSeriesSet(selected...)
		}}, nil
	})
	opts := engine.Opts{Timeout: time.Hour, MaxSamples: 1e10}
	for _, query := range []string{
		`a + b`,
		`a - b`,
		`g + ignoring(p) group_left b`,
		`g - ignoring(p) b`,
	} {
		t.Run(query, func(t *testing.T) {
			ctx := context.Background()
			oldQ, err := promql.NewEngine(prometheusEngineOpts(opts)).NewInstantQuery(ctx, queryable, nil, query, time.Unix(0, 0))
			testutil.Ok(t, err)
			defer oldQ.Close()
			oldResult := oldQ.Exec(ctx)

			newQ, err := engine.New(opts).NewInstantQuery(ctx, queryable, nil, query, time.Unix(0, 0))
			testutil.Ok(t, err)
			defer newQ.Close()
			newResult := newQ.Exec(ctx)
			testutil.Ok(t, oldResult.Err)
			testutil.Ok(t, newResult.Err)
			testutil.WithGoCmp(comparer).Equals(t, oldResult, newResult, queryExplanation(newQ))
		})
	}
}

// TestCountValuesBatching checks count_values when selector batching returns
// the samples of one step over several step vectors: a single decoding
// goroutine with batches of one series makes sure it does.
func TestCountValuesBatching(t *testing.T) {
	t.Parallel()
	load := `load 30s
	    m{p="1", q="a"} 5 6 7
	    m{p="2", q="a"} 10 6 7
	    m{p="3", q="b"} 5 6 {{schema:0 count:1 sum:2 buckets:[1]}}`
	storage := teststorage.LoadedStorage(t, load)
	defer storage.Close()
	opts := engine.Opts{Timeout: time.Hour, MaxSamples: 1e10, SelectorBatchSize: 1, DecodingConcurrency: 1}
	for _, query := range []string{
		`count_values("v", m)`,
		`count_values by(q) ("v", m)`,
		`count_values without(p) ("v", m)`,
		`count_values without(p) ("p", m)`,
		`count_values without(p) ("__type__", m)`,
	} {
		t.Run(query, func(t *testing.T) {
			ctx := context.Background()
			oldQ, err := promql.NewEngine(prometheusEngineOpts(opts)).NewRangeQuery(ctx, storage, nil, query, time.Unix(0, 0), time.Unix(60, 0), 30*time.Second)
			testutil.Ok(t, err)
			defer oldQ.Close()

			newQ, err := engine.New(opts).NewRangeQuery(ctx, storage, nil, query, time.Unix(0, 0), time.Unix(60, 0), 30*time.Second)
			testutil.Ok(t, err)
			defer newQ.Close()
			testutil.WithGoCmp(comparer).Equals(t, oldQ.Exec(ctx), newQ.Exec(ctx), queryExplanation(newQ))
		})
	}
}

func TestEdgeCases(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name   string
		series []storage.Series
		query  string
		start  time.Time
		end    time.Time
	}{
		{
			name: "binop edge case",
			series: []storage.Series{
				newMockSeries(
					[]string{labels.MetricName, "foo"},
					[]int64{0, 30, 60, 1200, 1500, 1800},
					[]float64{1, 2, 3, 4, 5, 6},
				),
				newMockSeries(
					[]string{labels.MetricName, "bar", "id", "1"},
					[]int64{0, 30},
					[]float64{1, 2},
				),
				newMockSeries(
					[]string{labels.MetricName, "bar", "id", "2"},
					[]int64{1200, 1500},
					[]float64{3, 4},
				),
			},
			query: `foo * on () group_left () bar`,
			start: time.Unix(0, 0),
			end:   time.Unix(30000, 0),
		},
		{
			name: "absent with gaps in series",
			series: []storage.Series{
				newMockSeries(
					[]string{labels.MetricName, "foo"},
					[]int64{30, 300, 3000, 6000, 12000, 18000},
					[]float64{1, 2, 3, 4, 5, 6},
				),
			},
			query: `absent(foo)`,
			start: time.Unix(0, 0),
			end:   time.Unix(30000, 0),
		},
	}

	opts := engine.Opts{
		Timeout:    1 * time.Hour,
		MaxSamples: 1e10,
	}
	step := time.Second * 30
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			oldEngine := promql.NewEngine(prometheusEngineOpts(opts))
			q1, err := oldEngine.NewRangeQuery(ctx, storageWithSeries(tc.series...), nil, tc.query, tc.start, tc.end, step)
			testutil.Ok(t, err)

			newEngine := engine.New(opts)
			q2, err := newEngine.NewRangeQuery(ctx, storageWithSeries(tc.series...), nil, tc.query, tc.start, tc.end, step)
			testutil.Ok(t, err)

			oldResult := q1.Exec(ctx)
			newResult := q2.Exec(ctx)

			testutil.WithGoCmp(comparer).Equals(t, oldResult, newResult, queryExplanation(q1))
		})
	}
}

func TestXFunctionsRangeQuery(t *testing.T) {
	opts := engine.Opts{
		Timeout:    1 * time.Hour,
		MaxSamples: 1e10,
	}

	cases := []struct {
		name      string
		load      string
		query     string
		startTime time.Time
		endTime   time.Time
		step      time.Duration

		expected promql.Matrix
	}{
		{
			name: "gaps between steps",
			load: `load 10s
			    http_requests 1 5 10 20 _ 40`,
			query: "xincrease(http_requests[10s])",

			startTime: time.Unix(0, 0),
			endTime:   time.Unix(60, 0),
			step:      20 * time.Second,

			expected: promql.Matrix{
				promql.Series{
					Metric: labels.New(),
					Floats: []promql.FPoint{
						{T: 00_000, F: 1},
						{T: 20_000, F: 5},
						{T: 40_000, F: 0},
						{T: 60_000, F: 0},
					},
				},
			},
		},
		{
			name: "back to back steps",
			load: `load 10s
			    http_requests 1 5 10 20 _ 40`,
			query: "xincrease(http_requests[10s])",

			startTime: time.Unix(0, 0),
			endTime:   time.Unix(60, 0),
			step:      10 * time.Second,

			expected: promql.Matrix{
				promql.Series{
					Metric: labels.New(),
					Floats: []promql.FPoint{
						{T: 00_000, F: 1},
						{T: 10_000, F: 4},
						{T: 20_000, F: 5},
						{T: 30_000, F: 10},
						{T: 40_000, F: 0},
						{T: 50_000, F: 20},
						{T: 60_000, F: 0},
					},
				},
			},
		},
		{
			name: "overlapping steps",
			load: `load 10s
			    http_requests 1 5 10 20 _ 40`,
			query: "xincrease(http_requests[20s])",

			startTime: time.Unix(0, 0),
			endTime:   time.Unix(60, 0),
			step:      10 * time.Second,

			expected: promql.Matrix{
				promql.Series{
					Metric: labels.New(),
					Floats: []promql.FPoint{
						{T: 00_000, F: 1},
						{T: 10_000, F: 4},
						{T: 20_000, F: 9},
						{T: 30_000, F: 15},
						{T: 40_000, F: 10},
						{T: 50_000, F: 20},
						{T: 60_000, F: 20},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storage := teststorage.LoadedStorage(t, tc.load)
			defer storage.Close()

			ctx := context.Background()
			newEngineOpts := opts
			newEngineOpts.LogicalOptimizers = logicalplan.AllOptimizers
			newEngineOpts.EnableXFunctions = true
			newEngine := engine.New(newEngineOpts)
			query, err := newEngine.NewRangeQuery(ctx, storage, nil, tc.query, tc.startTime, tc.endTime, tc.step)
			testutil.Ok(t, err)
			defer query.Close()

			engineResult := query.Exec(ctx)
			testutil.Ok(t, engineResult.Err)

			gotMatrix, err := engineResult.Matrix()
			require.NoError(t, err)

			for i := range tc.expected {
				testutil.WithGoCmp(comparer).Equals(t, tc.expected[i].Floats, gotMatrix[i].Floats, queryExplanation(query))
			}
		})
	}
}

// TestXFunctionsNativeHistogramsRangeQuery exercises multi-step range queries
// with concrete numeric assertions for back-to-back and gapped windows.
func TestXFunctionsNativeHistogramsRangeQuery(t *testing.T) {
	lStorage := teststorage.New(t)
	defer lStorage.Close()

	app := lStorage.Appender(context.TODO())
	// Sums: t=0->20, 30->40, 60->60, 90->80, 120->100, 150->120.
	for i, sec := range []int64{0, 30, 60, 90, 120, 150} {
		_, err := app.AppendHistogram(0, labels.FromStrings(labels.MetricName, "h"), time.Unix(sec, 0).UnixMilli(), nil, newXTestHistogram(float64(i+1)))
		testutil.Ok(t, err)
	}
	testutil.Ok(t, app.Commit())

	newEngine := newXTestEngine(0)
	ctx := context.Background()

	sumPoints := func(t *testing.T, query string, start, end, step int64) []promql.FPoint {
		t.Helper()
		q, err := newEngine.NewRangeQuery(ctx, lStorage, nil, query, time.Unix(start, 0), time.Unix(end, 0), time.Duration(step)*time.Second)
		testutil.Ok(t, err)
		defer q.Close()
		res := q.Exec(ctx)
		testutil.Ok(t, res.Err)
		m, err := res.Matrix()
		testutil.Ok(t, err)
		if len(m) == 0 {
			return nil
		}
		testutil.Equals(t, 0, len(m[0].Histograms), "histogram_sum must yield floats")
		return m[0].Floats
	}

	tests := []struct {
		name     string
		query    string
		start    int64
		end      int64
		step     int64
		expected []promql.FPoint
	}{
		{
			name:  "back-to-back xincrease tiles the range",
			query: "histogram_sum(xincrease(h[30s]))",
			start: 30,
			end:   150,
			step:  30,
			expected: []promql.FPoint{
				{T: 30_000, F: 20}, {T: 60_000, F: 20}, {T: 90_000, F: 20},
				{T: 120_000, F: 20}, {T: 150_000, F: 20},
			},
		},
		{
			// step 60 > range 30, so mint at t=120 is 90 and the sample at
			// 90 is prefetched as lastSample. The increase must be 100-80=20
			// (baseline 90s), not 100-60=40 (stale 60s baseline).
			name:  "gapped xincrease keeps the boundary baseline",
			query: "histogram_sum(xincrease(h[30s]))",
			start: 60,
			end:   180,
			step:  60,
			expected: []promql.FPoint{
				{T: 60_000, F: 20}, {T: 120_000, F: 20},
			},
		},
		{
			name:  "back-to-back xrate equals xincrease over range seconds",
			query: "histogram_sum(xrate(h[30s]))",
			start: 30,
			end:   150,
			step:  30,
			expected: []promql.FPoint{
				{T: 30_000, F: 20.0 / 30.0}, {T: 60_000, F: 20.0 / 30.0}, {T: 90_000, F: 20.0 / 30.0},
				{T: 120_000, F: 20.0 / 30.0}, {T: 150_000, F: 20.0 / 30.0},
			},
		},
		{
			name:  "back-to-back xdelta returns histogram deltas",
			query: "histogram_sum(xdelta(h[30s]))",
			start: 30,
			end:   150,
			step:  30,
			expected: []promql.FPoint{
				{T: 30_000, F: 20}, {T: 60_000, F: 20}, {T: 90_000, F: 20},
				{T: 120_000, F: 20}, {T: 150_000, F: 20},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := sumPoints(t, test.query, test.start, test.end, test.step)
			testutil.WithGoCmp(cmpopts.EquateApprox(0, 1e-9)).Equals(t, test.expected, got)
		})
	}
}

func TestXFunctionBaselineSelection(t *testing.T) {
	type sample struct {
		t int64
		v float64
	}
	tests := []struct {
		name        string
		histogram   bool
		samples     []sample
		query       string
		start       int64
		end         int64
		step        int64
		extLookback time.Duration
		expected    []promql.FPoint
	}{
		{
			// With overlapping windows, the prefetched sample at 10.001s is
			// in-window and must not overwrite the retained sample at 10s.
			name:    "overlapping float window does not clobber retained sample",
			samples: []sample{{0, 100}, {10_000, 200}, {10_001, 0}, {20_000, 10}},
			query:   "xincrease(m[20s])",
			start:   10_000,
			end:     20_000,
			step:    10_000,
			expected: []promql.FPoint{
				{T: 10_000, F: 100},
				{T: 20_000, F: 110},
			},
		},
		{
			// At 95s the 55s range starts at 40s. The sample at 30s is the
			// baseline, so the increase spans 30s through 90s.
			name:      "native histogram uses pre-range baseline",
			histogram: true,
			samples:   []sample{{0, 1}, {30_000, 2}, {60_000, 3}, {90_000, 4}},
			query:     "histogram_sum(xincrease(m[55s]))",
			start:     95_000,
			end:       95_000,
			step:      1_000,
			expected:  []promql.FPoint{{T: 95_000, F: 40}},
		},
		{
			// At the 2h step, the samples at 10s and 20s are older than
			// the one-hour extended lookback. The lone in-window float
			// sample produces zero increase without using a stale baseline.
			name:        "stale float baseline is rejected",
			samples:     []sample{{10_000, 100}, {20_000, 200}, {7_200_000, 500}},
			query:       "xincrease(m[10s])",
			end:         7_200_000,
			step:        7_200_000,
			extLookback: time.Hour,
			expected:    []promql.FPoint{{T: 7_200_000, F: 0}},
		},
		{
			// A lone in-window histogram cannot produce an increase, and
			// the stale histograms must not be resurrected as its baseline.
			name:        "stale native histogram baseline is rejected",
			histogram:   true,
			samples:     []sample{{10_000, 5}, {20_000, 10}, {7_200_000, 25}},
			query:       "histogram_sum(xincrease(m[10s]))",
			end:         7_200_000,
			step:        7_200_000,
			extLookback: time.Hour,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lStorage := teststorage.New(t)
			defer lStorage.Close()

			app := lStorage.Appender(context.TODO())
			for _, s := range test.samples {
				var err error
				if test.histogram {
					_, err = app.AppendHistogram(0, labels.FromStrings(labels.MetricName, "m"), s.t, nil, newXTestHistogram(s.v))
				} else {
					_, err = app.Append(0, labels.FromStrings(labels.MetricName, "m"), s.t, s.v)
				}
				testutil.Ok(t, err)
			}
			testutil.Ok(t, app.Commit())

			ctx := context.Background()
			newEngine := newXTestEngine(test.extLookback)
			q, err := newEngine.NewRangeQuery(ctx, lStorage, nil, test.query, time.UnixMilli(test.start), time.UnixMilli(test.end), time.Duration(test.step)*time.Millisecond)
			testutil.Ok(t, err)
			defer q.Close()
			res := q.Exec(ctx)
			testutil.Ok(t, res.Err)
			matrix, err := res.Matrix()
			testutil.Ok(t, err)

			var got []promql.FPoint
			for _, series := range matrix {
				got = append(got, series.Floats...)
			}
			testutil.Equals(t, test.expected, got)
		})
	}
}

// TestXFunctionsFloatToHistogramTransition verifies end-to-end that a range
// spanning a float-to-native-histogram migration produces no bogus sample.
func TestXFunctionsFloatToHistogramTransition(t *testing.T) {
	lStorage := teststorage.New(t)
	defer lStorage.Close()

	app := lStorage.Appender(context.TODO())
	for _, sec := range []int64{10, 40} {
		_, err := app.Append(0, labels.FromStrings(labels.MetricName, "h"), time.Unix(sec, 0).UnixMilli(), float64(sec))
		testutil.Ok(t, err)
	}
	for i, sec := range []int64{70, 100} {
		_, err := app.AppendHistogram(0, labels.FromStrings(labels.MetricName, "h"), time.Unix(sec, 0).UnixMilli(), nil, newXTestHistogram(float64(i+1)))
		testutil.Ok(t, err)
	}
	testutil.Ok(t, app.Commit())

	newEngine := newXTestEngine(0)
	ctx := context.Background()

	// The range [105s] at 105s spans both the float samples (10s, 40s) and the
	// histogram samples (70s, 100s), so the buffer holds a mix of both types.
	for _, fn := range []string{"xincrease", "xrate", "xdelta"} {
		q, err := newEngine.NewInstantQuery(ctx, lStorage, nil, fn+"(h[105s])", time.Unix(105, 0))
		testutil.Ok(t, err)
		res := q.Exec(ctx)
		testutil.Ok(t, res.Err)
		vec, err := res.Vector()
		testutil.Ok(t, err)
		q.Close()

		require.Empty(t, vec, "%s must not emit a sample for a mixed float/histogram range", fn)
	}
}

func newXTestEngine(extLookback time.Duration) *engine.Engine {
	return engine.New(engine.Opts{
		Timeout:           time.Hour,
		MaxSamples:        1e10,
		LogicalOptimizers: logicalplan.AllOptimizers,
		EnableXFunctions:  true,
		ExtLookbackDelta:  extLookback,
	})
}

func newXTestHistogram(mult float64) *histogram.FloatHistogram {
	return &histogram.FloatHistogram{
		Schema:          0,
		ZeroThreshold:   0.001,
		ZeroCount:       mult,
		Count:           10 * mult,
		Sum:             20 * mult,
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
		PositiveBuckets: []float64{4 * mult, 5 * mult},
	}
}

func TestXFunctions(t *testing.T) {
	defaultQueryTime := time.Unix(50, 0)
	opts := engine.Opts{
		Timeout:    1 * time.Hour,
		MaxSamples: 1e10,
	}

	defaultLoad := `load 5s
	http_requests{path="/foo"}	0+10x10
	http_requests{path="/bar"}	0+10x5 0+10x4`

	xDeltaLoad := `load 5m
	http_requests{path="/foo"}	0 50 300 150 200
	http_requests{path="/bar"}	200 150 300 50 0`

	cases := []struct {
		name       string
		load       string
		query      string
		queryTime  time.Time
		expected   []promql.Sample
		rangeQuery bool
		startTime  time.Time
		endTime    time.Time
	}{
		// Tests for xIncrease
		{
			name:  "eval instant at 50s xincrease, with 50s lookback",
			load:  defaultLoad,
			query: "xincrease(http_requests[50s])",
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 100, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 90, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:  "eval instant at 50s xincrease, with 5s lookback",
			load:  defaultLoad,
			query: "xincrease(http_requests[5s])",
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 10, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 10, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:  "eval instant at 50s xincrease, with 10s lookback",
			load:  defaultLoad,
			query: "xincrease(http_requests[10s])",
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 20, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 20, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:  "eval instant at 50s xincrease, with 3s lookback",
			load:  defaultLoad,
			query: "xincrease(http_requests[3s])",
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 10, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 10, labels.FromStrings("path", "/bar")),
			},
		},
		// Additional tests
		{
			name:      "eval instant at 17s xincrease, with 5s lookback",
			load:      defaultLoad,
			query:     "xincrease(http_requests[5s])",
			queryTime: time.Unix(17, 0),
			expected: []promql.Sample{
				createSample(17000, 10, labels.FromStrings("path", "/foo")),
				createSample(17000, 10, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 17s xincrease, with 10s lookback",
			load:      defaultLoad,
			query:     "xincrease(http_requests[10s])",
			queryTime: time.Unix(17, 0),
			expected: []promql.Sample{
				createSample(17000, 20, labels.FromStrings("path", "/foo")),
				createSample(17000, 20, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:  "eval instant at 50s xrate, with 50s lookback",
			load:  defaultLoad,
			query: "xrate(http_requests[50s])",
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 2, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 1.8, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:  "eval instant at 50s xrate, with 100s lookback",
			load:  defaultLoad,
			query: "xrate(http_requests[100s])",
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 1, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 0.9, labels.FromStrings("path", "/bar")),
			},
		},
		// Test zero series injection.
		{
			name: "eval instant xincrease with only one point",
			load: `load 5m
			    http_requests{path="/foo"}	stale stale stale 5`,
			query:     "xincrease(http_requests[1h15m])",
			queryTime: time.Unix(1*60*60+15*60, 0),
			expected: []promql.Sample{
				createSample(time.Unix(1*60*60+15*60, 0).UnixMilli(), 5, labels.FromStrings("path", "/foo")),
			},
		},
		{
			name:  "eval instant at 50s xrate, with 5s lookback",
			load:  defaultLoad,
			query: "xrate(http_requests[5s])",
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 2, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 2, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:  "eval instant at 50s xrate, with 3s lookback",
			load:  defaultLoad,
			query: "xrate(http_requests[3s])",
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 2, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 2, labels.FromStrings("path", "/bar")),
			},
		},
		// # Test for increase()/xincrease with counter reset.
		// # When the counter is reset, it always starts at 0.
		// # So the sequence 3 2 (decreasing counter = reset) is interpreted the same as 3 0 1 2.
		// # Prometheus assumes it missed the intermediate values 0 and 1.
		{
			name: "eval instant at 30m increase(http_requests[30m])",
			load: `load 5m
			    http_requests{path="/foo"}	0 1 2 3 2 3 4`,
			query:     `increase(http_requests[30m])`,
			queryTime: time.Unix(1800, 0),
			expected: []promql.Sample{
				createSample(1800000, 7, labels.FromStrings("path", "/foo")),
			},
		},
		{
			name: "eval instant at 30m xincrease(http_requests[30m])",
			load: `load 5m
			    http_requests{path="/foo"}	0 1 2 3 2 3 4`,
			query:     "xincrease(http_requests[30m])",
			queryTime: time.Unix(1800, 0),
			expected: []promql.Sample{
				createSample(1800000, 7, labels.FromStrings("path", "/foo")),
			},
		},
		// Tests for xDelta
		{
			name:      "eval instant at 20m xdelta(http_requests[20m]), with 20m lookback",
			load:      xDeltaLoad,
			query:     "xdelta(http_requests[20m])",
			queryTime: time.Unix(1200, 0),
			expected: []promql.Sample{
				createSample(1200000, 200, labels.FromStrings("path", "/foo")),
				createSample(1200000, -200, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 20m xdelta(http_requests[19m]), with 19m lookback",
			load:      xDeltaLoad,
			query:     "xdelta(http_requests[19m])",
			queryTime: time.Unix(1200, 0),
			expected: []promql.Sample{
				createSample(1200000, 190, labels.FromStrings("path", "/foo")),
				createSample(1200000, -190, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 20m xdelta(http_requests[1m]), with 1m lookback",
			load:      xDeltaLoad,
			query:     "xdelta(http_requests[1m])",
			queryTime: time.Unix(1200, 0),
			expected: []promql.Sample{
				createSample(1200000, 10, labels.FromStrings("path", "/foo")),
				createSample(1200000, -10, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name: "eval instant at 4m xincrease(http_requests[2m1s]), with 1m lookback",
			load: `load 30s
			    http_requests	0 0 0 0 1 1 1 1`,
			query:     "xincrease(http_requests[2m1s])",
			queryTime: time.Unix(240, 0),
			expected: []promql.Sample{
				createSample(240000, 1, labels.Labels{}),
			},
		},
		{
			name: "eval instant at 4m xincrease(http_requests[2m]), with 1m lookback",
			load: `load 30s
			    http_requests	0 0 0 0 1 1 1 1`,
			query:     "xincrease(http_requests[2m])",
			queryTime: time.Unix(240, 0),
			expected: []promql.Sample{
				createSample(240000, 0, labels.Labels{}),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storage := teststorage.LoadedStorage(t, tc.load)
			defer storage.Close()

			queryTime := defaultQueryTime
			if tc.queryTime != (time.Time{}) {
				queryTime = tc.queryTime
			}

			optimizers := logicalplan.AllOptimizers

			ctx := context.Background()
			newEngineOpts := opts
			newEngineOpts.LogicalOptimizers = optimizers
			newEngineOpts.EnableXFunctions = true
			newEngine := engine.New(newEngineOpts)
			query, err := newEngine.NewInstantQuery(ctx, storage, nil, tc.query, queryTime)
			testutil.Ok(t, err)
			defer query.Close()

			engineResult := query.Exec(ctx)
			testutil.Ok(t, engineResult.Err)
			expectedResult := createVectorResult(tc.expected)

			testutil.WithGoCmp(comparer).Equals(t, expectedResult, engineResult, queryExplanation(query))
		})
	}
}

func TestParserXFunctions(t *testing.T) {
	t.Parallel()
	enabled := engine.New(engine.Opts{EnableXFunctions: true})
	standard := parser.NewParser(parser.Options{})
	ctx := context.Background()
	now := time.Unix(0, 0)

	for _, name := range []string{"xrate", "xincrease", "xdelta"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			expr := name + "(metric[5m])"
			q, err := enabled.NewInstantQuery(ctx, storageWithSeries(), nil, expr, now)
			testutil.Ok(t, err)
			defer q.Close()
			testutil.Assert(t, strings.Contains(q.String(), name+"("), "the extended function must be preserved")
			_, err = standard.ParseExpr(expr)
			testutil.Assert(t, err != nil, "extended functions must not leak into other parsers")
			_, registered := parser.Functions[name]
			testutil.Assert(t, !registered, "the global function registry must not change")
		})
	}
	q, err := enabled.NewInstantQuery(ctx, storageWithSeries(), nil, `rate(metric[5m])`, now)
	testutil.Ok(t, err)
	defer q.Close()
	_, err = enabled.NewInstantQuery(ctx, storageWithSeries(), nil, `xrate(1)`, now)
	testutil.Assert(t, err != nil && strings.Contains(err.Error(), "expected type range vector"), "extended functions must retain their argument validation: %v", err)
}

func TestParserExperimentalFunctions(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			t.Parallel()
			eng := engine.New(engine.Opts{
				EnableExperimentalFunctions: enabled,
				EnableXFunctions:            true,
			})
			for _, expr := range []string{
				`mad_over_time(metric[5m])`,
				`limitk(1, metric)`,
				`limitk(1, xrate(metric[5m]))`,
			} {
				t.Run(expr, func(t *testing.T) {
					q, err := eng.NewInstantQuery(context.Background(), storageWithSeries(), nil, expr, time.Unix(0, 0))
					if !enabled {
						testutil.Assert(t, err != nil && strings.Contains(err.Error(), "enabled"), "experimental syntax must require opt-in: %v", err)
						testutil.Assert(t, q == nil)
						return
					}
					testutil.Ok(t, err)
					q.Close()
				})
			}
		})
	}
}

func TestXFunctionsWhenDisabled(t *testing.T) {
	var (
		query = "xincrease(http_requests[50s])"
		start = time.Unix(0, 0)
		end   = time.Unix(100, 0)
		step  = time.Second * 10
	)
	ng := engine.New(engine.Opts{})
	_, err := ng.NewRangeQuery(context.Background(), nil, nil, query, start, end, step)
	testutil.NotOk(t, err)
	testutil.Equals(t, `1:1: parse error: unknown function with name "xincrease"`, err.Error())

	_, err = ng.NewInstantQuery(context.Background(), nil, nil, query, start)
	testutil.NotOk(t, err)
	testutil.Equals(t, `1:1: parse error: unknown function with name "xincrease"`, err.Error())
}

func TestRateVsXRate(t *testing.T) {
	defaultQueryTime := time.Unix(25, 0)
	opts := engine.Opts{
		Timeout:    1 * time.Hour,
		MaxSamples: 1e10,
	}

	defaultLoad := `load 5s
	http_requests{path="/foo"}  1 1 1 2 2 2 2 2 3 3 3
	http_requests{path="/bar"}  1 2 3 4 5 6 7 8 9 10 11`

	cases := []struct {
		name       string
		load       string
		query      string
		queryTime  time.Time
		expected   promql.Vector
		rangeQuery bool
		startTime  time.Time
		endTime    time.Time
	}{
		// ### Timeseries starts insice range, (presumably) goes on after range end. ###
		// 1. Reference eval
		{
			name:      "eval instant at 25s rate, with 50s lookback",
			query:     `rate(http_requests[50s])`,
			queryTime: time.Unix(25, 0),
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 0.022, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 0.11000000000000001, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 25s xrate, with 50s lookback",
			query:     "xrate(http_requests[50s])",
			queryTime: time.Unix(25, 0),
			expected: []promql.Sample{
				createSample(defaultQueryTime.UnixMilli(), 0.02, labels.FromStrings("path", "/foo")),
				createSample(defaultQueryTime.UnixMilli(), 0.1, labels.FromStrings("path", "/bar")),
			},
		},
		// 2. Eval 1 second earlier compared to (1).
		// * path="/foo" rate should be same or fractionally higher ("shorter" sample, same actual increase);
		// * path="/bar" rate should be same or fractionally lower (80% the increase, 80/96% range covered by sample).
		// XXX Seeing ~20% jump for path="/foo"
		{
			name:      "eval instant at 24s rate(http_requests[50s]), with 50s lookback",
			query:     `rate(http_requests[50s])`,
			queryTime: time.Unix(24, 0),
			expected: []promql.Sample{
				createSample(24000, 0.0265, labels.FromStrings("path", "/foo")),
				createSample(24000, 0.106, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 24s xrate(http_requests[50s]), with 50s lookback",
			query:     "xrate(http_requests[50s])",
			queryTime: time.Unix(24, 0),
			expected: []promql.Sample{
				createSample(24000, 0.02, labels.FromStrings("path", "/foo")),
				createSample(24000, 0.08, labels.FromStrings("path", "/bar")),
			},
		},
		// 3. Eval 1 second later compared to (1)
		// * path="/foo" rate should be same or fractionally lower ("longer" sample, same actual increase).
		// * path="/bar" rate should be same or fractionally lower ("longer" sample, same actual increase).
		// XXX Higher instead of lower for both.
		{
			name:      "eval instant at 26s rate(http_requests[50s]), with 50s lookback",
			query:     `rate(http_requests[50s])`,
			queryTime: time.Unix(26, 0),
			expected: []promql.Sample{
				createSample(26000, 0.022799999999999997, labels.FromStrings("path", "/foo")),
				createSample(26000, 0.11399999999999999, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 26s xrate(http_requests[50s]), with 50s lookback",
			query:     "xrate(http_requests[50s])",
			queryTime: time.Unix(26, 0),
			expected: []promql.Sample{
				createSample(26000, 0.02, labels.FromStrings("path", "/foo")),
				createSample(26000, 0.1, labels.FromStrings("path", "/bar")),
			},
		},
		// ### Timeseries starts before range, ends within range. ###
		// 4. Reference eval
		{
			name:      "eval instant at 75s rate(http_requests[50s]), with 50s lookback",
			query:     `rate(http_requests[50s])`,
			queryTime: time.Unix(75, 0),
			expected: []promql.Sample{
				createSample(75000, 0.0275, labels.FromStrings("path", "/foo")),
				createSample(75000, 0.11, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 75s xrate(http_requests[51s]), with 50s lookback",
			query:     "xrate(http_requests[50s])",
			queryTime: time.Unix(75, 0),
			expected: []promql.Sample{
				createSample(75000, 0.02, labels.FromStrings("path", "/foo")),
				createSample(75000, 0.1, labels.FromStrings("path", "/bar")),
			},
		},
		// 5. Eval 1s earlier compared to (4)
		// * path="/foo" rate should be same or fractionally lower ("longer" sample, same actual increase).
		// * path="/bar" rate should be same or fractionally lower ("longer" sample, same actual increase).
		// # XXX Higher instead of lower for both.
		{
			name:      "eval instant at 74s rate(http_requests[50s]), with 50s lookback",
			query:     `rate(http_requests[50s])`,
			queryTime: time.Unix(74, 0),
			expected: []promql.Sample{
				createSample(74000, 0.02279999999, labels.FromStrings("path", "/foo")),
				createSample(74000, 0.11399999999, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 74s xrate(http_requests[50s]), with 50s lookback",
			query:     "xrate(http_requests[50s])",
			queryTime: time.Unix(74, 0),
			expected: []promql.Sample{
				createSample(74000, 0.02, labels.FromStrings("path", "/foo")),
				createSample(74000, 0.12, labels.FromStrings("path", "/bar")),
			},
		},
		// 6. Eval 1s later compared to (4). Rate/increase (should be) fractionally smaller.
		// * path="/foo" rate should be same or fractionally higher ("shorter" sample, same actual increase)
		// * path="/bar" rate should be same or fractionally lower (80% the increase, 80/96% range covered by sample).
		// XXX Seeing ~20% jump for path="/foo", decrease instead of increase for path="/bar".
		{
			name:      "eval instant at 76s rate(http_requests[50s]), with 50s lookback",
			query:     `rate(http_requests[50s])`,
			queryTime: time.Unix(76, 0),
			expected: []promql.Sample{
				createSample(76000, 0.0265, labels.FromStrings("path", "/foo")),
				createSample(76000, 0.106, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 76s xrate(http_requests[50s]), with 50s lookback",
			query:     "xrate(http_requests[50s])",
			queryTime: time.Unix(76, 0),
			expected: []promql.Sample{
				createSample(76000, 0.02, labels.FromStrings("path", "/foo")),
				createSample(76000, 0.1, labels.FromStrings("path", "/bar")),
			},
		},
		// Evaluation of 10 second rate every 10 seconds
		{
			name:      "eval instant at 9s rate(http_requests[10s]), with 10s lookback",
			query:     `rate(http_requests[10s])`,
			queryTime: time.Unix(9, 0),
			expected: []promql.Sample{
				createSample(9000, 0, labels.FromStrings("path", "/foo")),
				createSample(9000, 0.2, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 19s rate(http_requests[10s]), with 10s lookback",
			query:     `rate(http_requests[10s])`,
			queryTime: time.Unix(19, 0),
			expected: []promql.Sample{
				createSample(19000, 0.2, labels.FromStrings("path", "/foo")),
				createSample(19000, 0.2, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 29s rate(http_requests[10s]), with 10s lookback",
			query:     `rate(http_requests[10s])`,
			queryTime: time.Unix(29, 0),
			expected: []promql.Sample{
				createSample(29000, 0, labels.FromStrings("path", "/foo")),
				createSample(29000, 0.2, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 39s rate(http_requests[10s]), with 10s lookback",
			query:     `rate(http_requests[10s])`,
			queryTime: time.Unix(39, 0),
			expected: []promql.Sample{
				createSample(39000, 0, labels.FromStrings("path", "/foo")),
				createSample(39000, 0.2, labels.FromStrings("path", "/bar")),
			},
		},
		// XXX Missed an increase in path="/foo" between timestamps 35 and 40 (both in this eval and the one before).
		{
			name:      "eval instant at 49s rate(http_requests[10s]), with 10s lookback",
			query:     `rate(http_requests[10s])`,
			queryTime: time.Unix(49, 0),
			expected: []promql.Sample{
				createSample(49000, 0, labels.FromStrings("path", "/foo")),
				createSample(49000, 0.2, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 9s xrate(http_requests[50s]), with 10s lookback",
			query:     "xrate(http_requests[10s])",
			queryTime: time.Unix(9, 0),
			expected: []promql.Sample{
				createSample(9000, 0, labels.FromStrings("path", "/foo")),
				createSample(9000, 0.1, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 19s xrate(http_requests[50s]), with 10s lookback",
			query:     "xrate(http_requests[10s])",
			queryTime: time.Unix(19, 0),
			expected: []promql.Sample{
				createSample(19000, 0.1, labels.FromStrings("path", "/foo")),
				createSample(19000, 0.2, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 29s xrate(http_requests[50s]), with 10s lookback",
			query:     "xrate(http_requests[10s])",
			queryTime: time.Unix(29, 0),
			expected: []promql.Sample{
				createSample(29000, 0, labels.FromStrings("path", "/foo")),
				createSample(29000, 0.2, labels.FromStrings("path", "/bar")),
			},
		},
		{
			name:      "eval instant at 39s xrate(http_requests[50s]), with 10s lookback",
			query:     "xrate(http_requests[10s])",
			queryTime: time.Unix(39, 0),
			expected: []promql.Sample{
				createSample(39000, 0, labels.FromStrings("path", "/foo")),
				createSample(39000, 0.2, labels.FromStrings("path", "/bar")),
			},
		},
		// Sees the increase in path="/foo" between timestamps 35 and 40.
		{
			name:      "eval instant at 49s xrate(http_requests[50s]), with 10s lookback",
			query:     "xrate(http_requests[10s])",
			queryTime: time.Unix(49, 0),
			expected: []promql.Sample{
				createSample(49000, 0.1, labels.FromStrings("path", "/foo")),
				createSample(49000, 0.2, labels.FromStrings("path", "/bar")),
			},
		},
		// xincrease injects a zero if there is only one sample in the given timerange.
		{
			name:      "eval instant at 1s xincrease(http_requests[50s]), with 5s lookback",
			query:     "xincrease(http_requests[5s])",
			queryTime: time.Unix(1, 0),
			expected: []promql.Sample{
				createSample(1000, 1, labels.FromStrings("path", "/foo")),
				createSample(1000, 1, labels.FromStrings("path", "/bar")),
			},
		},
		// xincrease injects a zero if there is only one sample in the given timerange.
		{
			name:      "eval instant at 1s xincrease(http_requests[50s]), with 5s lookback",
			query:     "xincrease(http_requests[5s])",
			queryTime: time.Unix(1, 0),
			expected: []promql.Sample{
				createSample(1000, 1, labels.FromStrings("path", "/foo")),
				createSample(1000, 1, labels.FromStrings("path", "/bar")),
			},
		},
		// xincrease does not inject anything at the end of the given timerange if there are two or more samples.
		{
			name:      "eval instant at 55s xincrease(http_requests[10s]), with 10s lookback",
			query:     "xincrease(http_requests[10s])",
			queryTime: time.Unix(55, 0),
			expected: []promql.Sample{
				createSample(55000, 0, labels.FromStrings("path", "/foo")),
				createSample(55000, 1, labels.FromStrings("path", "/bar")),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			load := defaultLoad
			if tc.load != "" {
				load = tc.load
			}

			storage := teststorage.LoadedStorage(t, load)
			defer storage.Close()

			queryTime := defaultQueryTime
			if tc.queryTime != (time.Time{}) {
				queryTime = tc.queryTime
			}

			optimizers := logicalplan.AllOptimizers
			newEngineOpts := opts
			newEngineOpts.LogicalOptimizers = optimizers
			newEngineOpts.EnableXFunctions = true
			newEngine := engine.New(newEngineOpts)
			query, err := newEngine.NewInstantQuery(context.Background(), storage, nil, tc.query, queryTime)
			testutil.Ok(t, err)
			defer query.Close()

			engineResult := query.Exec(context.Background())
			expectedResult := createVectorResult(tc.expected)

			testutil.WithGoCmp(comparer).Equals(t, expectedResult, engineResult, queryExplanation(query))
		})
	}
}

func createSample(t int64, v float64, metric labels.Labels) promql.Sample {
	return promql.Sample{
		T:      t,
		F:      v,
		H:      nil,
		Metric: metric,
	}
}

func createVectorResult(vector promql.Vector) *promql.Result {
	return &promql.Result{
		Err:      nil,
		Value:    vector,
		Warnings: nil,
	}
}

func TestInstantQuery(t *testing.T) {
	t.Parallel()

	defaultQueryTime := time.Unix(50, 0)
	cases := []struct {
		load      string
		name      string
		query     string
		queryTime time.Time
	}{
		{
			name: "eval instant at 2m ts_of_min_over_time, with 2m lookback",
			load: `load 5s
			    http_requests{path="/foo"}	0+10x10
			    http_requests{path="/bar"}	0+10x5 0+10x4`,
			queryTime: time.Unix(120, 0),
			query:     "ts_of_min_over_time(http_requests[2m])",
		},
		{
			name: "eval instant at 2m ts_of_max_over_time, with 2m lookback",
			load: `load 5s
			    http_requests{path="/foo"}	0+10x10
			    http_requests{path="/bar"}	0+10x5 0+10x4`,
			queryTime: time.Unix(120, 0),
			query:     "ts_of_max_over_time(http_requests[2m])",
		},
		{
			name: "eval instant at 2m ts_of_max_over_time, with subquery",
			load: `load 5s
			    http_requests{path="/foo"}	0+10x10
			    http_requests{path="/bar"}	0+10x5 0+10x4`,
			queryTime: time.Unix(120, 0),
			query:     "ts_of_max_over_time(rate(http_requests[30s])[2m:5s])",
		},
		{
			name: "count_values fuzz",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 51.00+1.00x40
			    http_requests_total{pod="nginx-2", route="/"} -74+14.00x40`,
			query: `
count_values without () (
  "value",
    (atanh(http_requests_total{pod="nginx-1"}) > tanh(http_requests_total{route="/"}))
  or
    avg by (pod, __name__) (http_requests_total{route="/"})
)`,
		},
		{
			name: "avg rounding affects equality",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 0.1
			    http_requests_total{pod="nginx-2"} 0.1
			    http_requests_total{pod="nginx-3"} 0.1`,
			query:     `avg(http_requests_total) == bool 0.1`,
			queryTime: time.Unix(0, 0),
		},
		{
			name: "avg_over_time rounding affects equality",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 600+40x2
			    http_requests_total{pod="nginx-2"} 8+2.8x2`,
			query:     `avg(avg_over_time(http_requests_total[2m] @ 86.000) == http_requests_total)`,
			queryTime: time.Unix(44, 0),
		},
		{
			name: "sum evaluates to -0 fuzz",
			load: `load 30s
			    http_requests_total{pod="nginx-2", route="/"}  0`,
			query:     `sum by (pod) (-http_requests_total) atan2 -0`,
			queryTime: time.Unix(0, 0),
		},
		{
			name: "count_values",
			load: `load 30s
			    version{foo="bar"} 1
			    version{foo="baz"} 1
			    version{foo="quz"} 2`,
			query:     `count_values("val", version)`,
			queryTime: time.Unix(0, 0),
		},
		{
			name: "binary pairing early exit fuzz",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 33.00+1.00x40
			    http_requests_total{pod="nginx-2", route="/"}  1+2.00x40`,
			query: `
  avg without (route) (avg(http_requests_total) / http_requests_total)
<=
  sum by (__name__) (http_requests_total or avg(http_requests_total))`,
			queryTime: time.Unix(0, 0),
		},
		{
			name: "offset and @ modifiers",
			load: `load 30s
			    http_requests_total{pod="nginx-0", route="/"} 1+1x30`,
			query:     `http_requests_total @ end() offset 2m`,
			queryTime: time.Unix(300, 0),
		},
		{
			name: "timestamp - offset modifier",
			load: `load 30s
			    http_requests_total{pod="nginx-0", route="/"} 0x30`,
			query:     `timestamp(http_requests_total offset 2m)`,
			queryTime: time.Unix(300, 0),
		},
		{
			name: "timestamp - @ modifier",
			load: `load 30s
			    http_requests_total{pod="nginx-0", route="/"} 0x30`,
			query:     `timestamp(http_requests_total @ 60.000)`,
			queryTime: time.Unix(300, 0),
		},
		{
			name: "timestamp - nested functions with offset",
			load: `load 30s
			    http_requests_total{pod="nginx-0", route="/"} 0x30`,
			query:     `timestamp(timestamp(http_requests_total offset 2m))`,
			queryTime: time.Unix(300, 0),
		},
		{
			name:      "timestamp - nested functions without any scan",
			query:     `timestamp(vector(1))`,
			queryTime: time.Unix(300, 0),
		},
		{
			name: "timestamp - aggregation",
			load: `load 30s
			    http_requests_total{pod="nginx-0", route="/"} 0x30`,
			query:     `timestamp(sum(http_requests_total))`,
			queryTime: time.Unix(300, 0),
		},
		{
			name: "timestamp - fuzzing failure",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1.00+1.00x15
			    http_requests_total{pod="nginx-2"}  1+2.00x21`,
			query:     `timestamp(http_requests_total @ end() offset -2m23s)`,
			queryTime: time.Unix(300, 0),
		},
		{
			name: "timestamp - sort with @ modifier",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 41+15.20x40
			    http_requests_total{pod="nginx-2", route="/"}  1+21.71x40`,
			query:     `timestamp(sort(http_requests_total @ 47.180))`,
			queryTime: time.Unix(188, 0),
		},
		{
			name: "timestamp - sort_desc with @ modifier, fuzzing failure",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 41+15.20x40
			    http_requests_total{pod="nginx-2", route="/"}  1+21.71x40`,
			query:     `floor(max by (pod) (timestamp(sort_desc({__name__="http_requests_total"} @ 47.180))))`,
			queryTime: time.Unix(188, 0),
		},
		{
			name: "timestamp - sort_by_label with @ modifier and offset",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 41+15.20x40
			    http_requests_total{pod="nginx-2", route="/"}  1+21.71x40`,
			query:     `timestamp(sort_by_label(http_requests_total @ 47.180 offset 10s, "pod"))`,
			queryTime: time.Unix(188, 0),
		},
		{
			name: "timestamp - sort_by_label_desc with @ end()",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 41+15.20x40
			    http_requests_total{pod="nginx-2", route="/"}  1+21.71x40`,
			query:     `timestamp(sort_by_label_desc(http_requests_total @ end(), "pod"))`,
			queryTime: time.Unix(188, 0),
		},
		{
			name: "timestamp - sort with offset",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 41+15.20x40
			    http_requests_total{pod="nginx-2", route="/"}  1+21.71x40`,
			query:     `timestamp(sort(http_requests_total offset 1m))`,
			queryTime: time.Unix(188, 0),
		},
		{
			name: "timestamp - label_replace with @ modifier",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 41+15.20x40
			    http_requests_total{pod="nginx-2", route="/"}  1+21.71x40`,
			query:     `timestamp(label_replace(http_requests_total @ 47.180, "new", "$1", "pod", "(.*)"))`,
			queryTime: time.Unix(188, 0),
		},
		{
			name: "fuzz - min with NaN",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 0
			    http_requests_total{pod="nginx-2", route="/"}  NaN`,
			query:     `min without (__name__, pod) (http_requests_total)`,
			queryTime: time.Unix(0, 0),
		},
		{
			name: "fuzz - max with NaN",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 0
			    http_requests_total{pod="nginx-2", route="/"}  NaN`,
			query:     `max without (__name__, pod) (http_requests_total)`,
			queryTime: time.Unix(0, 0),
		},
		{
			name: "fuzz - min with NaN",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 124.00+1.00x40
			    http_requests_total{pod="nginx-2", route="/"}  0+0.29x40`,
			query: `min by (route, pod) (sqrt(-http_requests_total))`,
		},
		{
			name: "fuzz - min with Inf",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 483.00+6035.00x40
			    http_requests_total{pod="nginx-2", route="/"}  2+47.14x40`,
			query: `
min without () (
  (
      {__name__="http_requests_total"} @ start() offset -2m40s
    ^
      {__name__="http_requests_total"} @ start() offset -2m49s
  )
)`,
		},
		/*
		   This is a known issue, we lose the signed 0 in the sum because we add to a
		   default element. Prometheus assigns the first element to the sum and preserves
		   the sign.
		       {
		         name:  "fuzz - signed zero",
		         query: `1/sum(-(absent(X)-1))`,
		       },
		*/
		{
			name: "sum_over_time with subquery",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2x50
			    http_requests_total{pod="nginx-5", series="1"} 8+4x50
			    http_requests_total{pod="nginx-6", series="2"} 2+3x50`,
			queryTime: time.Unix(600, 0),
			query:     `sum_over_time(sum by (series) (http_requests_total)[5m:1m])`,
		},
		{
			name: "sum_over_time with subquery with default step",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2x50
			    http_requests_total{pod="nginx-5", series="1"} 8+4x50
			    http_requests_total{pod="nginx-6", series="2"} 2+3x50`,
			queryTime: time.Unix(600, 0),
			query:     `sum_over_time(sum by (series) (http_requests_total)[5m:])`,
		},
		{
			name: "sum_over_time with subquery with resolution that doesnt divide step length",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2x50
			    http_requests_total{pod="nginx-5", series="1"} 8+4x50
			    http_requests_total{pod="nginx-6", series="2"} 2+3x50`,
			queryTime: time.Unix(600, 0),
			query:     `sum_over_time(sum by (series) (http_requests_total)[5m:22s])`,
		},
		{
			name: "sum_over_time with subquery with offset",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2x50
			    http_requests_total{pod="nginx-5", series="1"} 8+4x50
			    http_requests_total{pod="nginx-6", series="2"} 2+3x50`,
			queryTime: time.Unix(600, 0),
			query:     `sum_over_time(sum by (series) (http_requests_total)[5m:1m] offset 1m)`,
		},
		{
			name: "sum_over_time with subquery with inner offset",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2x50
			    http_requests_total{pod="nginx-5", series="1"} 8+4x50
			    http_requests_total{pod="nginx-6", series="2"} 2+3x50`,
			queryTime: time.Unix(600, 0),
			query:     `sum_over_time(sum by (series) (http_requests_total offset 1m)[5m:1m])`,
		},
		{
			name: "sum_over_time with subquery with inner @ modifier",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2x50
			    http_requests_total{pod="nginx-5", series="1"} 8+4x50
			    http_requests_total{pod="nginx-6", series="2"} 2+3x50`,
			queryTime: time.Unix(600, 0),
			query:     `sum_over_time(sum by (series) (http_requests_total @ 10.000)[5m:1m])`,
		},
		{
			name: "sum_over_time with nested subqueries with inner @ modifier",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2x50
			    http_requests_total{pod="nginx-5", series="1"} 8+4x50
			    http_requests_total{pod="nginx-6", series="2"} 2+3x50`,
			queryTime: time.Unix(600, 0),
			query:     `sum_over_time(rate(sum by (series) (http_requests_total @ 10.000)[5m:1m] @ 0.000)[10m:1m])`,
		},
		{
			name: "sum_over_time with subquery should drop name label",
			load: `load 10s
			    http_requests_total{pod="nginx-1", series="1"} 1+1x40
			    http_requests_total{pod="nginx-2", series="1"} 2+2x50`,
			queryTime: time.Unix(0, 0),
			query:     `sum_over_time(http_requests_total{series="1"} offset 7s[1h:1m] @ 119.800)`,
		},
		{
			name: "duplicate label set",
			load: `load 5m
			    testmetric1{src="a",dst="b"} 0
			    testmetric2{src="a",dst="b"} 1`,
			query: `changes({__name__=~"testmetric1|testmetric2"}[5m])`,
		},
		{
			name:      "scalar",
			load:      ``,
			queryTime: time.Unix(160, 0),
			query:     `12 + 1`,
		},
		{
			name:      "string literal",
			load:      ``,
			queryTime: time.Unix(160, 0),
			query:     `test - string - literal`,
		},
		{
			name: "increase plus offset",
			load: `load 1s
			    http_requests_total{pod="nginx-1"} 1+1x180`,
			queryTime: time.Unix(160, 0),
			query:     `increase(http_requests_total[1m] offset 1m)`,
		},
		{
			name: "round",
			load: `load 1s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			queryTime: time.Unix(0, 0),
			query:     `round(http_requests_total)`,
		},
		{
			name: "round with argument",
			load: `load 1s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			queryTime: time.Unix(0, 0),
			query:     `round(http_requests_total, 0.5)`,
		},
		{
			name: "sort",
			load: `load 1s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			queryTime: time.Unix(0, 0),
			query:     `sort(http_requests_total)`,
		},
		{
			name: "sort_desc",
			load: `load 1s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			queryTime: time.Unix(0, 0),
			query:     `sort_desc(http_requests_total)`,
		},
		{
			name: "histogram_quantile with mock duplicate labels",
			load: `load 30s
			    http_requests_total{pod="nginx-2", route="/"}  0+0.14x40`,
			queryTime: time.Unix(600, 0),
			query:     `histogram_quantile(10, -http_requests_total or http_requests_total)`,
		},
		{
			name: "quantile by pod",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `quantile by (pod) (0.9, rate(http_requests_total[1m]))`,
		},
		{
			name: "quantile by pod with binary",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `quantile by (pod) (1 - 0.1, rate(http_requests_total[1m]))`,
		},
		{
			name: "quantile by pod with expression",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `quantile by (pod) (scalar(min(http_requests_total)), rate(http_requests_total[1m]))`,
		},
		{
			name: "quantile",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `quantile(0.9, rate(http_requests_total[1m]))`,
		},
		{
			name: "stdvar",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x4`,
			query: `stdvar(http_requests_total)`,
		},
		{
			name: "stdvar by pod",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1
			    http_requests_total{pod="nginx-2"} 2
			    http_requests_total{pod="nginx-3"} 8
			    http_requests_total{pod="nginx-4"} 6`,
			query: `stdvar by (pod) (http_requests_total)`,
		},
		{
			name: "stddev",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x4`,
			query: `stddev(http_requests_total)`,
		},
		{
			name: "stddev by pod",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1
			    http_requests_total{pod="nginx-2"} 2
			    http_requests_total{pod="nginx-3"} 8
			    http_requests_total{pod="nginx-4"} 6`,
			query: `stddev by (pod) (http_requests_total)`,
		},
		{
			name: "sum by pod",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x4`,
			query: `sum by (pod) (http_requests_total)`,
		},
		{
			name: "count",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `count(http_requests_total)`,
		},
		{
			name: "average",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `avg(http_requests_total)`,
		},
		{
			name: "label_join",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50`,
			queryTime: time.Unix(160, 0),
			query:     `label_join(http_requests_total, "label", "-", "pod", "series")`,
		},
		{
			name: "label_join with non-existing src labels",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50`,
			queryTime: time.Unix(160, 0),
			query:     `label_join(http_requests_total, "label", "-", "test", "fake")`,
		},
		{
			name: "label_join with overwrite dst label if exists",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1", label="test-1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2", label="test-2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3", label="test-3"} 5+2.4x50`,
			queryTime: time.Unix(160, 0),
			query:     `label_join(http_requests_total, "label", "-", "pod", "series")`,
		},
		{
			name: "label_join with no src labels provided",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50`,
			queryTime: time.Unix(160, 0),
			query:     `label_join(http_requests_total, "label", "-")`,
		},
		{
			name: "label_replace",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50`,
			queryTime: time.Unix(160, 0),
			query:     `label_replace(http_requests_total, "foo", "$1", "series", ".*")`,
		},
		{
			name: "label_replace with bad regular expression",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50`,
			queryTime: time.Unix(160, 0),
			query:     `label_replace(http_requests_total, "foo", "$1", "series", "([")`,
		},
		{
			name: "label_replace non-existing src label",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50`,
			queryTime: time.Unix(160, 0),
			query:     `label_replace(http_requests_total, "foo", "$1", "bar", ".*")`,
		},
		{
			name: "nested label_replace reading an earlier destination",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50`,
			queryTime: time.Unix(160, 0),
			query: `
label_replace(
  label_replace(http_requests_total, "foo", "$1", "pod", "nginx-(.*)"),
  "bar",
  "p$1",
  "foo",
  "(.*)"
)`,
		},
		{
			name: "nested label_replace with an empty expansion",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50`,
			queryTime: time.Unix(160, 0),
			query: `
label_replace(
  label_replace(http_requests_total, "series", "", "pod", "(.*)"),
  "bar",
  "$1",
  "series",
  "(.*)"
)`,
		},
		{
			name: "nested label_replace where no rule matches",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50`,
			queryTime: time.Unix(160, 0),
			query: `
label_replace(
  label_replace(http_requests_total, "foo", "$1", "pod", "nomatch"),
  "bar",
  "$1",
  "series",
  "alsonomatch"
)`,
		},
		{
			name: "nested label_join with empty sources",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40`,
			queryTime: time.Unix(160, 0),
			query: `
label_join(
  label_join(http_requests_total, "foo", "-", "absent", "alsoabsent"),
  "bar",
  "-",
  "foo",
  "pod"
)`,
		},
		{
			name: "topk",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1
			    http_requests_total{pod="nginx-2", series="1"} 2
			    http_requests_total{pod="nginx-3", series="1"} 8
			    http_requests_total{pod="nginx-4", series="2"} 6
			    http_requests_total{pod="nginx-5", series="2"} 8
			    http_requests_total{pod="nginx-6", series="3"} 15
			    http_requests_total{pod="nginx-7", series="3"} 11
			    http_requests_total{pod="nginx-8", series="4"} 22
			    http_requests_total{pod="nginx-9", series="4"} 89`,
			query: `topk(2, http_requests_total)`,
		},
		{
			name: "topk by series",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1
			    http_requests_total{pod="nginx-2", series="1"} 2
			    http_requests_total{pod="nginx-3", series="1"} 8
			    http_requests_total{pod="nginx-4", series="2"} 6
			    http_requests_total{pod="nginx-5", series="2"} 8
			    http_requests_total{pod="nginx-6", series="3"} 15
			    http_requests_total{pod="nginx-7", series="3"} 11
			    http_requests_total{pod="nginx-8", series="4"} 22
			    http_requests_total{pod="nginx-9", series="4"} 89`,
			query: `topk by (series) (2, http_requests_total)`,
		},
		{
			name: "bottomK",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1
			    http_requests_total{pod="nginx-2", series="1"} 2
			    http_requests_total{pod="nginx-3", series="1"} 8
			    http_requests_total{pod="nginx-4", series="2"} 6
			    http_requests_total{pod="nginx-5", series="2"} 8
			    http_requests_total{pod="nginx-6", series="3"} 15
			    http_requests_total{pod="nginx-7", series="3"} 11
			    http_requests_total{pod="nginx-8", series="4"} 22
			    http_requests_total{pod="nginx-9", series="4"} 89`,
			query: `bottomk(2, http_requests_total)`,
		},
		{
			name: "bottomk by series",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1
			    http_requests_total{pod="nginx-2", series="1"} 2
			    http_requests_total{pod="nginx-3", series="1"} 8
			    http_requests_total{pod="nginx-4", series="2"} 6
			    http_requests_total{pod="nginx-5", series="2"} 8
			    http_requests_total{pod="nginx-6", series="3"} 15
			    http_requests_total{pod="nginx-7", series="3"} 11
			    http_requests_total{pod="nginx-8", series="4"} 22
			    http_requests_total{pod="nginx-9", series="4"} 89`,
			query: `bottomk by (series) (2, http_requests_total)`,
		},
		{
			name: "limitK",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1
			    http_requests_total{pod="nginx-2", series="3"} 2
			    http_requests_total{pod="nginx-3", series="2"} 8
			    http_requests_total{pod="nginx-4", series="5"} 6
			    http_requests_total{pod="nginx-5", series="4"} 8
			    http_requests_total{pod="nginx-6", series="7"} 15
			    http_requests_total{pod="nginx-7", series="6"} 11
			    http_requests_total{pod="nginx-8", series="9"} 22
			    http_requests_total{pod="nginx-9", series="8"} 89`,
			query: `limitk(2, http_requests_total)`,
		},
		{
			name: "limitk by (pod)",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="2"} 89
			    http_requests_total{pod="nginx-1", series="1"} 49
			    http_requests_total{pod="nginx-1", series="3"} 19
			    http_requests_total{pod="nginx-2", series="2"} 12
			    http_requests_total{pod="nginx-2", series="1"} 24
			    http_requests_total{pod="nginx-3", series="3"} 8
			    http_requests_total{pod="nginx-3", series="1"} 22
			    http_requests_total{pod="nginx-3", series="2"} 1`,
			query: "limitk(2, http_requests_total) by (pod)",
		},
		{
			name: "limitk(x, many-to-many join)",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="2"} 89
			    http_requests_total{pod="nginx-1", series="1"} 49
			    http_requests_total{pod="nginx-1", series="3"} 19
			    http_requests_total{pod="nginx-2", series="2"} 12
			    http_requests_total{pod="nginx-2", series="1"} 24
			    http_requests_total{pod="nginx-3", series="3"} 8
			    http_requests_total{pod="nginx-3", series="1"} 22
			    http_requests_total{pod="nginx-3", series="2"} 1`,
			query: "limitk(2, http_requests_total or limitk(2, sum without (series) (http_requests_total))) by (pod)",
		},
		{
			name: "limit_ratio",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="3"} 2
			    http_requests_total{pod="nginx-3", series="2"} 4
			    http_requests_total{pod="nginx-5", series="1"} 8
			    http_requests_total{pod="nginx-7", series="1"} 6
			    http_requests_total{pod="nginx-9", series="2"} 12
			    http_requests_total{pod="nginx-11", series="3"} 10
			    http_requests_total{pod="nginx-13", series="2"} 16
			    http_requests_total{pod="nginx-15", series="2"} 12
			    http_requests_total{pod="nginx-17", series="5"} 14`,
			query: `limit_ratio(0.5, http_requests_total)`,
		},
		{
			name: "limit_ratio by (series)",
			load: `load 30s
			    http_requests_total{pod="nginx-2", series="1"} 1
			    http_requests_total{pod="nginx-4", series="3"} 3
			    http_requests_total{pod="nginx-6", series="2"} 7
			    http_requests_total{pod="nginx-8", series="1"} 5
			    http_requests_total{pod="nginx-10", series="4"} 11
			    http_requests_total{pod="nginx-12", series="1"} 9
			    http_requests_total{pod="nginx-14", series="2"} 17
			    http_requests_total{pod="nginx-16", series="3"} 13
			    http_requests_total{pod="nginx-18", series="2"} 15`,
			query: `limit_ratio by (series) (0.1, http_requests_total) `,
		},
		{
			name: "limitk(limit_ratios returning all samples)",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="3"} 1
			    http_requests_total{pod="nginx-3", series="1"} 1
			    http_requests_total{pod="nginx-2", series="3"} 2
			    http_requests_total{pod="nginx-4", series="1"} 3
			    http_requests_total{pod="nginx-6", series="5"} 5
			    http_requests_total{pod="nginx-5", series="1"} 8
			    http_requests_total{pod="nginx-10", series="2"} 13
			    http_requests_total{pod="nginx-12", series="3"} 21
			    http_requests_total{pod="nginx-7", series="2"} 34`,
			query: `limitk(9, limit_ratio(0.5, http_requests_total) or limit_ratio(-0.5, http_requests_total))`,
		},
		{
			name: "max",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `max(http_requests_total)`,
		},
		{
			name: "max with only 1 sample",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -1
			    http_requests_total{pod="nginx-2"} 1`,
			query: `max by (pod) (http_requests_total)`,
		},
		{
			name: "min",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `min(http_requests_total)`,
		},
		{
			name: "min with only 1 sample",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -1
			    http_requests_total{pod="nginx-2"} 1`,
			query: `min by (pod) (http_requests_total)`,
		},
		{
			name: "rate",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="2"} 2+2.3x50
			    http_requests_total{pod="nginx-4", series="3"} 5+2.4x50
			    http_requests_total{pod="nginx-5", series="1"} 8.4+2.3x50
			    http_requests_total{pod="nginx-6", series="2"} 2.3+2.3x50`,
			query: `rate(http_requests_total[1m])`,
		},
		{
			name: "sum rate",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x4`,
			query: `sum(rate(http_requests_total[1m]))`,
		},
		{
			name: "sum rate with single sample series",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x4
			    http_requests_total{pod="nginx-3"} 0`,
			query: `sum by (pod) (rate(http_requests_total[1m]))`,
		},
		{
			name: "sum rate with stale series",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x20`,
			query: `sum(rate(http_requests_total[1m]))`,
		},
		{
			name: "delta",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x4`,
			query: `delta(http_requests_total[1m])`,
		},
		{
			name: "increase",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x4`,
			query: `increase(http_requests_total[1m])`,
		},

		{
			name: "sum irate",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x4`,
			query: `sum(irate(http_requests_total[1m]))`,
		},
		{
			name: "sum irate with stale series",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x4
			    http_requests_total{pod="nginx-2"} 1+2x20`,
			query: `sum(irate(http_requests_total[1m]))`,
		},
		{
			name:  "number literal",
			load:  "",
			query: `34`,
		},
		{
			name:  "vector",
			load:  "",
			query: `vector(24)`,
		},
		{
			name: "binary operation with vector and scalar on the right",
			load: `load 30s
			    foo{method="get", code="500"} 1+1.1x30
			    foo{method="get", code="404"} 1+2.2x20`,
			query: `foo * 2`,
		},
		{
			name: "binary operation with vector and scalar on the left",
			load: `load 30s
			    foo{method="get", code="500"} 1+1.1x30
			    foo{method="get", code="404"} 1+2.2x20`,
			query: `2 * foo`,
		},
		{
			name: "complex binary operation",
			load: `load 30s
			    foo{method="get", code="500"} 1+1.1x30
			    foo{method="get", code="404"} 1+2.2x20`,
			query: `1 - (100 * sum(foo{method="get"}) / sum(foo))`,
		},
		{
			name: "vector binary op ==",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) == sum by (method) (bar)`,
		},
		{
			name: "vector binary op !=",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) != sum by (method) (bar)`,
		},
		{
			name: "vector binary op >",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) > sum by (method) (bar)`,
		},
		{
			name: "vector binary op <",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) < sum by (method) (bar)`,
		},
		{
			name: "vector binary op >=",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) >= sum by (method) (bar)`,
		},
		{
			name: "vector binary op <=",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) <= sum by (method) (bar)`,
		},
		{
			name: "vector binary op ^",
			load: `load 30s
			    foo{method="get", code="500"} 1+1x40
			    bar{method="get", code="404"} 1+1.1x30`,
			query: `sum by (method) (foo) ^ sum by (method) (bar)`,
		},
		{
			name: "vector binary op %",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `sum by (method) (foo) % sum by (method) (bar)`,
		},
		{
			name: "vector binary op and 1",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `sum by (method) (foo) and sum by (method) (bar)`,
		},
		{
			name: "vector binary op and 2",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `sum by (code) (foo) and sum by (code) (bar)`,
		},
		{
			name: "vector binary op unless 1",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `sum by (method) (foo) unless sum by (method) (bar)`,
		},
		{
			name: "vector binary op unless 2",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `sum by (code) (foo) unless sum by (code) (bar)`,
		},
		{
			name: "vector binary op unless 3",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40`,
			query: `sum by (code) (foo) unless nonexistent`,
		},
		{
			name: "vector binary op or 1",
			load: `load 30s
			    foo{A="1"} 1+1x40
			    foo{A="2"} 2+2x40`,
			query: `sinh(foo or exp(foo))`,
		},
		{
			name: "vector binary op one-to-one left multiple matches",
			load: `load 30s
			    foo{method="get", code="500"} 1
			    foo{method="get", code="200"} 1
			    bar{method="get", code="200"} 1`,
			query: `foo / ignoring (code) bar`,
		},
		{
			name: "vector binary operation with many-to-many matching rhs high card",
			load: `load 30s
			    foo{code="200", method="get"} 1+1x20
			    foo{code="200", method="post"} 1+1x20
			    bar{code="200", method="get"} 1+1x20
			    bar{code="200", method="post"} 1+1x20`,
			query: `foo + on (code) group_right () bar`,
		},
		{
			name: "vector binary op > scalar",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `sum by (method) (foo) > 10`,
		},
		{
			name: "scalar < vector binary op",
			load: `load 30s
			    foo{method="get", code="500"} 1+2x40
			    bar{method="get", code="404"} 1+1x30`,
			query: `10 < sum by (method) (foo)`,
		},
		{
			name:  "scalar binary op == true",
			load:  ``,
			query: `1 == bool 1`,
		},
		{
			name:  "scalar binary op == false",
			load:  ``,
			query: `1 != bool 2`,
		},
		{
			name:  "scalar binary op !=",
			load:  ``,
			query: `1 != bool 1`,
		},
		{
			name:  "scalar binary op >",
			load:  ``,
			query: `1 > bool 0`,
		},
		{
			name:  "scalar binary op <",
			load:  ``,
			query: `1 > bool 2`,
		},
		{
			name:  "scalar binary op >=",
			load:  ``,
			query: `1 >= bool 0`,
		},
		{
			name:  "scalar binary op <=",
			load:  ``,
			query: `1 <= bool 2`,
		},
		{
			name:  "scalar binary op % 0",
			load:  ``,
			query: `2 % 2`,
		},
		{
			name:  "scalar binary op % 1",
			load:  ``,
			query: `1 % 2`,
		},
		{
			name:  "scalar binary op ^",
			load:  ``,
			query: `2 ^ 2`,
		},
		{
			name:  "empty series",
			load:  "",
			query: `http_requests_total`,
		},
		{
			name:  "empty series with func",
			load:  "",
			query: `sum(http_requests_total)`,
		},
		{
			name: "empty result",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total{pod="nginx-3"}`,
		},
		{
			name: "last_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `last_over_time(http_requests_total[30s])`,
		},
		{
			name: "group",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `group(http_requests_total)`,
		},
		{
			name: "reset",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 100-1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `resets(http_requests_total[5m])`,
		},
		{
			name: "present_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `present_over_time(http_requests_total[30s])`,
		},
		{
			name:  "unary sub operation for scalar",
			load:  ``,
			query: `-(1 + 5)`,
		},
		{
			name: "unary sub operation for vector",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `-http_requests_total`,
		},
		{
			name: "unary add operation for vector",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `+http_requests_total`,
		},
		{
			name: "vector positive offset",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total offset 30s`,
		},
		{
			name: "vector negative offset",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total offset -30s`,
		},
		{
			name: "matrix negative offset with sum_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x25
			    http_requests_total{pod="nginx-2"} 1+2x28`,
			query: `sum_over_time(http_requests_total[5m] offset 5m)`,
		},
		{
			name: "matrix negative offset with count_over_time",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `count_over_time(http_requests_total[5m] offset -2m)`,
		},
		{
			name: "@ vector time 10s",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 10.000`,
		},
		{
			name: "@ vector time 120s",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 120.000`,
		},
		{
			name: "@ vector time 360s",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 360.000`,
		},
		{
			name: "@ vector start",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ start()`,
		},
		{
			name: "@ vector end",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ end()`,
		},
		{
			name: "count_over_time @ start",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `count_over_time(http_requests_total[5m] @ start())`,
		},
		{
			name: "sum_over_time @ end",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `sum_over_time(http_requests_total[5m] @ start())`,
		},
		{
			name: "avg_over_time @ 180s",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `avg_over_time(http_requests_total[4m] @ 180.000)`,
		},
		{
			name: "@ vector 240s offset 2m",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 240.000 offset 2m`,
		},
		{
			name: "avg_over_time @ 120s offset -2m",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `http_requests_total @ 120.000 offset -2m`,
		},
		{
			name: "sum_over_time @ 180s offset 2m",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `sum_over_time(http_requests_total[5m] @ 180.000 offset 2m)`,
		},
		{
			name: "scalar with nested binary operator with step invariant",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 53.33+56.00x40
			    http_requests_total{pod="nginx-2", route="/"} -26+2.00x40`,
			query: `vector(scalar((http_requests_total @ end() offset 5m > http_requests_total)))`,
		},
		{
			name:  "scalar func with non existent metric in scalar comparison",
			query: `scalar(non_existent_metric) < bool 0`,
		},
		{
			name: "scalar func with NaN",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `scalar(http_requests_total)`,
		},
		{
			name: "scalar func with aggr",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `scalar(max(http_requests_total))`,
		},
		{
			name: "scalar func with aggr and number on right",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `scalar(max(http_requests_total)) + 10`,
		},
		{
			name: "scalar func with aggr and number on left",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `10 + scalar(max(http_requests_total))`,
		},
		{
			name: "clamp",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp(http_requests_total, 5, 10)`,
		},
		{
			name: "clamp_min",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp_min(http_requests_total, 10)`,
		},
		{
			name: "complex func query",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp(1 - http_requests_total, 10 - 5, 10)`,
		},
		{
			name: "func within func query",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp(irate(http_requests_total[30s]), 10 - 5, 10)`,
		},
		{
			name: "aggr within func query",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp(rate(http_requests_total[30s]), 10 - 5, 10)`,
		},
		{
			name: "func with scalar arg that selects storage",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp_min(http_requests_total, scalar(max(http_requests_total)))`,
		},
		{
			name: "func with scalar arg that selects storage + number",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `clamp_min(http_requests_total, scalar(max(http_requests_total)) + 10)`,
		},
		{
			name: "sgn",
			load: `load 30s
			    http_requests_total{pod="nginx-1", series="1"} 1+1.1x40
			    http_requests_total{pod="nginx-2", series="1"} -10+1x50
			    http_requests_total{pod="nginx-3", series="1"} NaN`,
			query: `sgn(http_requests_total)`,
		},
		{
			name:  "absent and series does not exist",
			load:  `load 30s`,
			query: `absent(nonexistent{job="myjob"})`,
		},
		{
			name: "absent and series exists",
			load: `load 30s
			    existent{job="myjob"} 1`,
			query: `absent(existent{job="myjob"})`,
		},
		{
			name:  "absent and regex matcher",
			load:  `load 30s`,
			query: `absent(nonexistent{instance=~".*",job="myjob"})`,
		},
		{
			name:  "absent and duplicate matchers",
			load:  `load 30s`,
			query: `absent(nonexistent{foo="bar",job="myjob",job="yourjob"})`,
		},
		{
			name:  "absent and nested function",
			load:  `load 30s`,
			query: `absent(sum(nonexistent{job="myjob"}))`,
		},
		{
			name: "absent and nested absent with existing series",
			load: `load 30s
			    existent{job="myjob"} 1`,
			query: `absent(absent(existent{job="myjob"}))`,
		},
		{
			name: "absent_over_time with subquery - present data",
			load: `load 30s
			    X{a="b"}  1x10`,
			query: `absent_over_time(sum_over_time(X{a="b"}[1m])[1m:30s])`,
		},
		{
			name: "absent_over_time with subquery - missing data",
			load: `load 30s
			    X{a="b"}  1x10`,
			query: `absent_over_time(sum_over_time(X{a!="b"}[1m])[1m:30s])`,
		},
		{
			name: "absent_over_time with subquery and fixed offset",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x10
			    http_requests_total{pod="nginx-2"} 1+2x10`,
			query: `absent_over_time(http_requests_total @ start()[1h:1m])`,
		},
		{
			name: "absent_over_time fuzzer findings",
			load: `load 30s
			    http_requests_total{pod="nginx-1", route="/"} 0.02+1.00x40
			    http_requests_total{pod="nginx-2", route="/"} -24+0.67x40`,
			query: `
  count without (route, pod) ({__name__="http_requests_total"} @ 153.689)
>
  absent_over_time({__name__="http_requests_total",route="/"}[3m] offset 1m45s)`,
		},
		{
			name: "sort_by_label",
			load: `load 30s
			    http_requests{job="api-server", instance="0", group="production"}	0+10x10
			    http_requests{job="api-server", instance="1", group="production"}	0+20x10
			    http_requests{job="api-server", instance="0", group="canary"}		0+30x10
			    http_requests{job="api-server", instance="1", group="canary"}		0+40x10
			    http_requests{job="api-server", instance="2", group="canary"}		NaN NaN NaN NaN NaN NaN NaN NaN NaN NaN
			    http_requests{job="app-server", instance="0", group="production"}	0+50x10
			    http_requests{job="app-server", instance="1", group="production"}	0+60x10
			    http_requests{job="app-server", instance="0", group="canary"}		0+70x10
			    http_requests{job="app-server", instance="1", group="canary"}		0+80x10
			    http_requests{job="api-server", instance="2", group="production"}	0+10x10`,
			query: `sort_by_label_desc(http_requests, "instance")`,
		},
	}

	disableOptimizerOpts := []bool{true, false}
	lookbackDeltas := []time.Duration{0, 30 * time.Second, time.Minute, 5 * time.Minute, 10 * time.Minute}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testStorage := teststorage.LoadedStorage(t, tc.load)
			defer testStorage.Close()
			for _, disableOptimizers := range disableOptimizerOpts {
				t.Run(fmt.Sprintf("disableOptimizers=%t", disableOptimizers), func(t *testing.T) {
					for _, lookbackDelta := range lookbackDeltas {
						opts := engine.Opts{
							EnableExperimentalFunctions: true,
							Timeout:                     1 * time.Hour,
							MaxSamples:                  1e10,
							NoStepSubqueryIntervalFn:    func(rangeMillis int64) int64 { return 30 * time.Second.Milliseconds() },
							LookbackDelta:               lookbackDelta,
						}

						var queryTime time.Time = defaultQueryTime
						if tc.queryTime != (time.Time{}) {
							queryTime = tc.queryTime
						}

						optimizers := logicalplan.AllOptimizers
						if disableOptimizers {
							optimizers = logicalplan.NoOptimizers
						}
						newEngineOpts := opts
						newEngineOpts.LogicalOptimizers = optimizers
						newEngine := engine.New(newEngineOpts)

						ctx := context.Background()
						q1, err := newEngine.NewInstantQuery(ctx, testStorage, nil, tc.query, queryTime)
						testutil.Ok(t, err)
						defer q1.Close()

						newResult := q1.Exec(ctx)

						oldEngine := promql.NewEngine(prometheusEngineOpts(opts))
						q2, err := oldEngine.NewInstantQuery(ctx, testStorage, nil, tc.query, queryTime)
						testutil.Ok(t, err)
						defer q2.Close()

						oldResult := q2.Exec(ctx)
						testutil.WithGoCmp(comparer).Equals(t, oldResult, newResult, queryExplanation(q1))
					}
				})
			}
		})
	}
}

func TestStartTimestampsDisabled(t *testing.T) {
	t.Parallel()
	opts := engine.QueryOpts{}
	testutil.Equals(t, false, *opts.UseStartTimestamps())
	// The interface must not expose shared mutable configuration.
	*opts.UseStartTimestamps() = true
	testutil.Equals(t, false, *opts.UseStartTimestamps())

	// Exercise upstream option conversion through the public query API. A
	// sample two minutes old is visible with the default lookback, but not with
	// the supplied one-minute lookback. Per-step stats must also be preserved.
	for _, tc := range []struct {
		name             string
		opts             promql.QueryOpts
		wantSamples      int
		wantPerStepStats bool
	}{
		{name: "nil options", wantSamples: 1},
		{name: "unset start timestamps", opts: promql.NewPrometheusQueryOpts(true, time.Minute, nil), wantPerStepStats: true},
		{name: "disabled start timestamps", opts: promql.NewPrometheusQueryOpts(true, time.Minute, new(false)), wantPerStepStats: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := engine.New(engine.Opts{Timeout: time.Minute, MaxSamples: 1000})
			store := storageWithMockSeries(newMockSeries([]string{labels.MetricName, "metric"}, []int64{0}, []float64{7}))
			q, err := e.NewInstantQuery(context.Background(), store, tc.opts, "metric", time.Unix(120, 0))
			testutil.Ok(t, err)
			defer q.Close()
			result := q.Exec(context.Background())
			testutil.Ok(t, result.Err)
			vector := result.Value.(promql.Vector)
			testutil.Equals(t, tc.wantSamples, len(vector))
			if tc.wantSamples > 0 {
				testutil.Equals(t, float64(7), vector[0].F)
			}
			testutil.Equals(t, tc.wantPerStepStats, q.Stats().Samples.StepTrackingEnabled())
		})
	}
}

func TestStartTimestampsRejectedAtQueryBoundary(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Unix(0, 0)
	opts := promql.NewPrometheusQueryOpts(false, 0, new(true))
	e := engine.New(engine.Opts{})
	distributed := engine.NewDistributedEngine(engine.Opts{})
	endpoints := api.NewStaticEndpoints(nil)

	for _, tc := range []struct {
		name      string
		makeQuery func() (promql.Query, error)
	}{
		{"instant", func() (promql.Query, error) {
			return e.NewInstantQuery(ctx, nil, opts, "1", now)
		}},
		{"range", func() (promql.Query, error) {
			return e.NewRangeQuery(ctx, nil, opts, "1", now, now.Add(time.Minute), time.Second)
		}},
		{"distributed instant", func() (promql.Query, error) {
			return distributed.MakeInstantQuery(ctx, nil, endpoints, opts, "1", now)
		}},
		{"distributed range", func() (promql.Query, error) {
			return distributed.MakeRangeQuery(ctx, nil, endpoints, opts, "1", now, now.Add(time.Minute), time.Second)
		}},
		{"distributed instant plan", func() (promql.Query, error) {
			return distributed.MakeInstantQueryFromPlan(ctx, nil, endpoints, opts, nil, now)
		}},
		{"distributed range plan", func() (promql.Query, error) {
			return distributed.MakeRangeQueryFromPlan(ctx, nil, endpoints, opts, nil, now, now.Add(time.Minute), time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := tc.makeQuery()
			testutil.Assert(t, q == nil)
			testutil.Assert(t, engine.IsUnimplemented(err), "unsupported queries must allow fallback before planning or storage access")
		})
	}
}

func TestQueryCancellation(t *testing.T) {
	twelveHours := int64(12 * time.Hour.Seconds())

	start := time.Unix(0, 0)
	end := time.Unix(twelveHours, 0)
	step := time.Second * 30
	query := `sum(rate(http_requests_total{pod="nginx-1"}[10s]))`

	querier := &storage.MockQueryable{
		MockQuerier: &storage.MockQuerier{
			SelectMockFunction: func(sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
				return newTestSeriesSet(&slowSeries{})
			},
		},
	}

	ctx := context.Background()
	newEngine := engine.New(engine.Opts{Timeout: 1 * time.Hour})
	q1, err := newEngine.NewRangeQuery(ctx, querier, nil, query, start, end, step)
	testutil.Ok(t, err)

	ctx, cancel := context.WithCancel(ctx)
	go func() {
		<-time.After(1000 * time.Millisecond)
		cancel()
	}()

	newResult := q1.Exec(ctx)
	testutil.Equals(t, context.Canceled, newResult.Err)
}

func TestQueryConcurrency(t *testing.T) {
	const storageDelay = 200 * time.Millisecond
	queryable := &storage.MockQueryable{
		MockQuerier: &storage.MockQuerier{
			SelectMockFunction: func(sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
				return newSlowSeriesSet(storageDelay)
			},
		},
	}

	var (
		ctx          = context.Background()
		logger       = promslog.New(&promslog.Config{Writer: os.Stdout})
		concurrency  = 2
		maxQueries   = 4
		responseChan = make(chan struct{}, maxQueries)
	)
	tracker, err := promql.NewActiveQueryTracker(t.TempDir(), concurrency, logger)
	testutil.Ok(t, err)
	t.Cleanup(func() { testutil.Ok(t, tracker.Close()) })
	newEngine := engine.New(engine.Opts{
		Timeout:            1 * time.Hour,
		MaxSamples:         math.MaxInt64,
		ActiveQueryTracker: tracker,
	})
	for range maxQueries {
		go func() {
			qry, err := newEngine.NewRangeQuery(ctx, queryable, nil, `count(metric)`, time.Unix(0, 0), time.Unix(300, 0), time.Second*30)
			testutil.Ok(t, err)

			resp := qry.Exec(ctx)
			testutil.Ok(t, resp.Err)

			responseChan <- struct{}{}
		}()
	}

	var (
		i           = 0
		gracePeriod = storageDelay + 10*time.Millisecond
	)
	for i < concurrency {
		select {
		case <-time.After(gracePeriod):
			t.Errorf("expected query to complete within %f seconds", gracePeriod.Seconds())
		case <-responseChan:
		}
		i++
	}
	select {
	case <-responseChan:
		t.Error("Expected to block on a query but did not")
	case <-time.After(10 * time.Millisecond):
		break
	}
	for i < maxQueries {
		select {
		case <-time.After(gracePeriod):
			t.Errorf("expected query to complete within %f seconds", gracePeriod.Seconds())
		case <-responseChan:
		}
		i++
	}
}

func TestQueryTimeout(t *testing.T) {
	end := time.Unix(120, 0)
	query := `http_requests_total{pod="nginx-1"}`
	load := `load 30s
				http_requests_total{pod="nginx-1"} 1+1x1
				http_requests_total{pod="nginx-2"} 1+2x1`

	opts := engine.Opts{
		Timeout:    1 * time.Microsecond,
		MaxSamples: math.MaxInt64,
	}

	storage := teststorage.LoadedStorage(t, load)
	defer storage.Close()

	newEngine := engine.New(opts)

	q, err := newEngine.NewInstantQuery(context.Background(), storage, nil, query, end)
	testutil.Ok(t, err)

	res := q.Exec(context.Background())
	testutil.NotOk(t, res.Err, "expected timeout error but got none")
	testutil.Equals(t, context.DeadlineExceeded, res.Err)
}

func TestMaxSamples(t *testing.T) {
	t.Parallel()

	t.Run("max_samples with rate function", func(t *testing.T) {
		t.Parallel()
		storage := teststorage.New(t)
		defer storage.Close()

		app := storage.Appender(context.Background())
		// Create 1000 series with samples every 15s for 5 minutes
		for i := range 1000 {
			for ts := int64(0); ts <= 300; ts += 15 {
				_, err := app.Append(0, labels.FromStrings(labels.MetricName, "test_metric", "series", strconv.Itoa(i)), ts*1000, float64(ts))
				require.NoError(t, err)
			}
		}
		require.NoError(t, app.Commit())

		// With 1000 series and a 2m window, rate() will keep ~8 samples per series in memory
		// = ~8000 samples total
		query := `rate(test_metric[2m])`
		start := time.Unix(120, 0)
		end := time.Unix(300, 0)
		step := 30 * time.Second

		t.Run("exceeds limit", func(t *testing.T) {
			ng := engine.New(engine.Opts{
				Timeout:    1 * time.Hour,
				MaxSamples: 5000, // Lower than ~8000 expected
			})
			q, err := ng.NewRangeQuery(context.Background(), storage, nil, query, start, end, step)
			require.NoError(t, err)
			res := q.Exec(context.Background())
			require.Error(t, res.Err, "expected max_samples error")
			require.Contains(t, res.Err.Error(), "query processing would load too many samples into memory")
		})

		t.Run("within limit", func(t *testing.T) {
			ng := engine.New(engine.Opts{
				Timeout:    1 * time.Hour,
				MaxSamples: 50000, // Higher than ~8000 expected
			})
			q, err := ng.NewRangeQuery(context.Background(), storage, nil, query, start, end, step)
			require.NoError(t, err)
			res := q.Exec(context.Background())
			require.NoError(t, res.Err)
		})
	})

	t.Run("max_samples with vector selector", func(t *testing.T) {
		t.Parallel()
		storage := teststorage.New(t)
		defer storage.Close()

		app := storage.Appender(context.Background())
		// 10000 series, each step will have 10000 samples in memory
		for i := range 10000 {
			for ts := int64(0); ts <= 300; ts += 30 {
				_, err := app.Append(0, labels.FromStrings(labels.MetricName, "test_metric", "series", strconv.Itoa(i)), ts*1000, float64(ts))
				require.NoError(t, err)
			}
		}
		require.NoError(t, app.Commit())

		query := `test_metric`
		start := time.Unix(0, 0)
		end := time.Unix(60, 0)
		step := 30 * time.Second

		ng := engine.New(engine.Opts{
			Timeout:    1 * time.Hour,
			MaxSamples: 5000, // Lower than 10000 series per step
		})
		q, err := ng.NewRangeQuery(context.Background(), storage, nil, query, start, end, step)
		require.NoError(t, err)
		res := q.Exec(context.Background())
		require.Error(t, res.Err)
		require.Contains(t, res.Err.Error(), "query processing would load too many samples into memory")
	})

	t.Run("max_samples with subquery", func(t *testing.T) {
		t.Parallel()
		storage := teststorage.New(t)
		defer storage.Close()

		app := storage.Appender(context.Background())
		// 1000 series with subquery that accumulates samples
		for i := range 1000 {
			for ts := int64(0); ts <= 600; ts += 15 {
				_, err := app.Append(0, labels.FromStrings(labels.MetricName, "test_metric", "series", strconv.Itoa(i)), ts*1000, float64(ts))
				require.NoError(t, err)
			}
		}
		require.NoError(t, app.Commit())

		// Subquery with 2m range and 30s step = 5 steps per evaluation
		// With 1000 series, that's ~5000 samples in ring buffer
		query := `sum_over_time(test_metric[2m:30s])`
		start := time.Unix(120, 0)
		end := time.Unix(300, 0)
		step := 60 * time.Second

		ng := engine.New(engine.Opts{
			Timeout:    1 * time.Hour,
			MaxSamples: 1000, // Lower than expected
		})
		q, err := ng.NewRangeQuery(context.Background(), storage, nil, query, start, end, step)
		require.NoError(t, err)
		res := q.Exec(context.Background())
		require.Error(t, res.Err)
		require.Contains(t, res.Err.Error(), "query processing would load too many samples into memory")
	})

	t.Run("max_samples disabled by default", func(t *testing.T) {
		t.Parallel()
		storage := teststorage.New(t)
		defer storage.Close()

		app := storage.Appender(context.Background())
		for i := range 100 {
			for ts := int64(0); ts < 300; ts += 30 {
				_, err := app.Append(0, labels.FromStrings(labels.MetricName, "test_metric", "series", strconv.Itoa(i)), ts*1000, float64(ts))
				require.NoError(t, err)
			}
		}
		require.NoError(t, app.Commit())

		query := `rate(test_metric[1m])`
		start := time.Unix(0, 0)
		end := time.Unix(300, 0)
		step := 30 * time.Second

		ng := engine.New(engine.Opts{
			Timeout: 1 * time.Hour,
		})
		q, err := ng.NewRangeQuery(context.Background(), storage, nil, query, start, end, step)
		require.NoError(t, err)
		res := q.Exec(context.Background())
		require.NoError(t, res.Err)
	})

	t.Run("max_samples with native histogram accumulation in engine", func(t *testing.T) {
		t.Parallel()
		storage := teststorage.New(t)
		defer storage.Close()

		app := storage.Appender(context.Background())
		// Create 100 series of native histograms with samples every 15s for 5 minutes.
		// Each histogram has 2 positive buckets → CalculateHistogramSampleCount ≈ 12 per sample.
		// Total: 100 series × 20 steps × 12 = ~24000 sample equivalents.
		for i := range 100 {
			for ts := int64(0); ts <= 300; ts += 15 {
				_, err := app.AppendHistogram(0,
					labels.FromStrings(labels.MetricName, "nh_metric", "series", strconv.Itoa(i)),
					ts*1000, nil, newXTestHistogram(float64(ts+1)))
				require.NoError(t, err)
			}
		}
		require.NoError(t, app.Commit())

		query := `nh_metric`
		start := time.Unix(0, 0)
		end := time.Unix(300, 0)
		step := 15 * time.Second

		t.Run("exceeds limit at engine accumulation", func(t *testing.T) {
			// Each Next() call produces ~100 series × 12 sample equivalents × 10 steps = ~12000.
			// Set limit between one batch (12000) and total (24000) so only the engine
			// accumulation check catches it, not the vector selector.
			ng := engine.New(engine.Opts{
				Timeout:    1 * time.Hour,
				MaxSamples: 15000,
			})
			q, err := ng.NewRangeQuery(context.Background(), storage, nil, query, start, end, step)
			require.NoError(t, err)
			res := q.Exec(context.Background())
			require.Error(t, res.Err, "expected max_samples error")
			require.Contains(t, res.Err.Error(), "query processing would load too many samples into memory")
			require.Contains(t, res.Err.Error(), "limit=15000")
		})

		t.Run("within limit", func(t *testing.T) {
			ng := engine.New(engine.Opts{
				Timeout:    1 * time.Hour,
				MaxSamples: 500000, // Higher than ~24000 expected
			})
			q, err := ng.NewRangeQuery(context.Background(), storage, nil, query, start, end, step)
			require.NoError(t, err)
			res := q.Exec(context.Background())
			require.NoError(t, res.Err)
		})
	})
}

type hintRecordingQuerier struct {
	storage.Querier
	mux   sync.Mutex
	hints []*storage.SelectHints
}

func (h *hintRecordingQuerier) Close() error { return nil }

func (h *hintRecordingQuerier) Select(_ context.Context, sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	h.mux.Lock()
	defer h.mux.Unlock()
	h.hints = append(h.hints, hints)
	return storage.EmptySeriesSet()
}

func TestSelectHintsSetCorrectly(t *testing.T) {
	for _, tc := range []struct {
		query string

		// All times are in milliseconds.
		start int64
		end   int64

		// TODO(bwplotka): Add support for better hints when subquerying.
		expected []*storage.SelectHints
	}{
		{
			query: `foo`, start: 10000,
			expected: []*storage.SelectHints{
				{Start: 5000 + 1, End: 10000},
			},
		}, {
			query: `foo @ 15.000`, start: 10000,
			expected: []*storage.SelectHints{
				{Start: 10000 + 1, End: 15000},
			},
		}, {
			query: `foo @ 1.000`, start: 10000,
			expected: []*storage.SelectHints{
				{Start: -4000 + 1, End: 1000},
			},
		}, {
			query: `rate(foo[2m])`, start: 200000,
			expected: []*storage.SelectHints{
				{Start: 80000 + 1, End: 200000, Range: 120000, Func: "rate"},
			},
		}, {
			query: `rate(foo[2m] @ 180.000)`, start: 200000,
			expected: []*storage.SelectHints{
				{Start: 60000 + 1, End: 180000, Range: 120000, Func: "rate"},
			},
		}, {
			query: `rate(foo[2m] @ 300.000)`, start: 200000,
			expected: []*storage.SelectHints{
				{Start: 180000 + 1, End: 300000, Range: 120000, Func: "rate"},
			},
		}, {
			query: `rate(foo[2m] @ 60.000)`, start: 200000,
			expected: []*storage.SelectHints{
				{Start: -60000 + 1, End: 60000, Range: 120000, Func: "rate"},
			},
		}, {
			query: `rate(foo[2m] offset 2m)`, start: 300000,
			expected: []*storage.SelectHints{
				{Start: 60000 + 1, End: 180000, Range: 120000, Func: "rate"},
			},
		}, {
			query: `rate(foo[2m] @ 200.000 offset 2m)`, start: 300000,
			expected: []*storage.SelectHints{
				{Start: -40000 + 1, End: 80000, Range: 120000, Func: "rate"},
			},
		}, {
			query: `rate(foo[2m:1s])`, start: 300000,
			expected: []*storage.SelectHints{
				{Start: 175000 + 1, End: 300000, Step: 1000, Func: "rate"},
			},
		}, {
			query: `count_over_time(foo[2m:1s])`, start: 300000,
			expected: []*storage.SelectHints{
				{Start: 175000 + 1, End: 300000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time(foo[2m:1s] @ 300.000)`, start: 200000,
			expected: []*storage.SelectHints{
				{Start: 175000 + 1, End: 300000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time(foo[2m:1s] @ 200.000)`, start: 200000,
			expected: []*storage.SelectHints{
				{Start: 75000 + 1, End: 200000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time(foo[2m:1s] @ 100.000)`, start: 200000,
			expected: []*storage.SelectHints{
				{Start: -25000 + 1, End: 100000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time(foo[2m:1s] offset 10s)`, start: 300000,
			expected: []*storage.SelectHints{
				{Start: 165000 + 1, End: 290000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time((foo offset 10s)[2m:1s] offset 10s)`, start: 300000,
			expected: []*storage.SelectHints{
				{Start: 155000 + 1, End: 280000, Func: "count_over_time", Step: 1000},
			},
		}, {
			// When the @ is on the vector selector, the enclosing subquery parameters
			// don't affect the hint ranges.
			query: `count_over_time((foo @ 200.000 offset 10s)[2m:1s] offset 10s)`, start: 300000,
			expected: []*storage.SelectHints{
				{Start: 185000 + 1, End: 190000, Func: "count_over_time", Step: 1000},
			},
		}, {
			// When the @ is on the vector selector, the enclosing subquery parameters
			// don't affect the hint ranges.
			query: `count_over_time((foo @ 200.000 offset 10s)[2m:1s] @ 100.000 offset 10s)`, start: 300000,
			expected: []*storage.SelectHints{
				{Start: 185000 + 1, End: 190000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time((foo offset 10s)[2m:1s] @ 100.000 offset 10s)`, start: 300000,
			expected: []*storage.SelectHints{
				{Start: -45000 + 1, End: 80000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `foo`, start: 10000, end: 20000,
			expected: []*storage.SelectHints{
				{Start: 5000 + 1, End: 20000, Step: 1000},
			},
		}, {
			query: `foo @ 15.000`, start: 10000, end: 20000,
			expected: []*storage.SelectHints{
				{Start: 10000 + 1, End: 15000, Step: 1000},
			},
		}, {
			query: `foo @ 1.000`, start: 10000, end: 20000,
			expected: []*storage.SelectHints{
				{Start: -4000 + 1, End: 1000, Step: 1000},
			},
		}, {
			query: `rate(foo[2m] @ 180.000)`, start: 200000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 60000 + 1, End: 180000, Range: 120000, Func: "rate", Step: 1000},
			},
		}, {
			query: `rate(foo[2m] @ 300.000)`, start: 200000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 180000 + 1, End: 300000, Range: 120000, Func: "rate", Step: 1000},
			},
		}, {
			query: `rate(foo[2m] @ 60.000)`, start: 200000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: -60000 + 1, End: 60000, Range: 120000, Func: "rate", Step: 1000},
			},
		}, {
			query: `rate(foo[2m])`, start: 200000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 80000 + 1, End: 500000, Range: 120000, Func: "rate", Step: 1000},
			},
		}, {
			query: `rate(foo[2m] offset 2m)`, start: 300000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 60000 + 1, End: 380000, Range: 120000, Func: "rate", Step: 1000},
			},
		}, {
			query: `rate(foo[2m:1s])`, start: 300000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 175000 + 1, End: 500000, Func: "rate", Step: 1000},
			},
		}, {
			query: `count_over_time(foo[2m:1s])`, start: 300000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 175000 + 1, End: 500000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time(foo[2m:1s] offset 10s)`, start: 300000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 165000 + 1, End: 490000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time(foo[2m:1s] @ 300.000)`, start: 200000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 175000 + 1, End: 300000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time(foo[2m:1s] @ 200.000)`, start: 200000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 75000 + 1, End: 200000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time(foo[2m:1s] @ 100.000)`, start: 200000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: -25000 + 1, End: 100000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time((foo offset 10s)[2m:1s] offset 10s)`, start: 300000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 155000 + 1, End: 480000, Func: "count_over_time", Step: 1000},
			},
		}, {
			// When the @ is on the vector selector, the enclosing subquery parameters
			// don't affect the hint ranges.
			query: `count_over_time((foo @ 200.000 offset 10s)[2m:1s] offset 10s)`, start: 300000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 185000 + 1, End: 190000, Func: "count_over_time", Step: 1000},
			},
		}, {
			// When the @ is on the vector selector, the enclosing subquery parameters
			// don't affect the hint ranges.
			query: `count_over_time((foo @ 200.000 offset 10s)[2m:1s] @ 100.000 offset 10s)`, start: 300000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 185000 + 1, End: 190000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `count_over_time((foo offset 10s)[2m:1s] @ 100.000 offset 10s)`, start: 300000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: -45000 + 1, End: 80000, Func: "count_over_time", Step: 1000},
			},
		}, {
			query: `sum by (dim1) (foo)`, start: 10000,
			expected: []*storage.SelectHints{
				{Start: 5000 + 1, End: 10000, Func: "sum", By: true, Grouping: []string{"dim1"}},
			},
		}, {
			query: `sum without (dim1) (foo)`, start: 10000,
			expected: []*storage.SelectHints{
				{Start: 5000 + 1, End: 10000, Func: "sum", Grouping: []string{"dim1"}},
			},
		}, {
			query: `sum by (dim1) (avg_over_time(foo[1s]))`, start: 10000,
			expected: []*storage.SelectHints{
				{Start: 9000 + 1, End: 10000, Func: "avg_over_time", Range: 1000},
			},
		}, {
			query: `sum by (dim1) (max by (dim2) (foo))`, start: 10000,
			expected: []*storage.SelectHints{
				{Start: 5000 + 1, End: 10000, Func: "max", By: true, Grouping: []string{"dim2"}},
			},
		}, {
			query: `max_over_time((max by (dim1) (foo))[5s:1s])`, start: 10000,
			expected: []*storage.SelectHints{
				{Start: 0 + 1, End: 10000, Func: "max", By: true, Grouping: []string{"dim1"}, Step: 1000},
			},
		}, {
			query: "max_over_time((sum(http_requests{group=~\"p.*\"})+max(http_requests{group=~\"c.*\"}))[20s:5s])", start: 120000,
			expected: []*storage.SelectHints{
				{Start: 95000 + 1, End: 120000, Func: "sum", By: true, Step: 5000},
				{Start: 95000 + 1, End: 120000, Func: "max", By: true, Step: 5000},
			},
		}, {
			query: `foo @ 50.000 + bar @ 250.000 + baz @ 900.000`, start: 100000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 45000 + 1, End: 50000, Step: 1000},
				{Start: 245000 + 1, End: 250000, Step: 1000},
				{Start: 895000 + 1, End: 900000, Step: 1000},
			},
		}, {
			query: `foo @ 50.000 + bar + baz @ 900.000`, start: 100000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 45000 + 1, End: 50000, Step: 1000},
				{Start: 95000 + 1, End: 500000, Step: 1000},
				{Start: 895000 + 1, End: 900000, Step: 1000},
			},
		}, {
			query: `rate(foo[2s] @ 50.000) + bar @ 250.000 + baz @ 900.000`, start: 100000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 48000 + 1, End: 50000, Step: 1000, Func: "rate", Range: 2000},
				{Start: 245000 + 1, End: 250000, Step: 1000},
				{Start: 895000 + 1, End: 900000, Step: 1000},
			},
		}, {
			query: `rate(foo[2s:1s] @ 50.000) + bar + baz`, start: 100000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 43000 + 1, End: 50000, Step: 1000, Func: "rate"},
				{Start: 95000 + 1, End: 500000, Step: 1000},
				{Start: 95000 + 1, End: 500000, Step: 1000},
			},
		}, {
			query: `rate(foo[2s:1s] @ 50.000) + bar + rate(baz[2m:1s] @ 900.000 offset 2m)`, start: 100000, end: 500000,
			expected: []*storage.SelectHints{
				{Start: 43000 + 1, End: 50000, Step: 1000, Func: "rate"},
				{Start: 95000 + 1, End: 500000, Step: 1000},
				{Start: 655000 + 1, End: 780000, Step: 1000, Func: "rate"},
			},
		}, { // Hints are based on the inner most subquery timestamp.
			query: `
sum_over_time(
sum_over_time(sum_over_time(metric{job="1"}[1m40s])[1m40s:25s] @ 50.000)[3s:1s] @ 3000.000
)`, start: 100000,
			expected: []*storage.SelectHints{
				{Start: -150000 + 1, End: 50000, Range: 100000, Func: "sum_over_time", Step: 25000},
			},
		}, { // Hints are based on the inner most subquery timestamp.
			query: `
sum_over_time(
sum_over_time(sum_over_time(metric{job="1"}[1m40s])[1m40s:25s] @ 3000.000)[3s:1s] @ 50.000
)`,
			expected: []*storage.SelectHints{
				{Start: 2800000 + 1, End: 3000000, Range: 100000, Func: "sum_over_time", Step: 25000},
			},
		},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			opts := engine.Opts{
				Logger:        nil,
				Reg:           nil,
				MaxSamples:    10,
				Timeout:       10 * time.Second,
				LookbackDelta: 5 * time.Second,
			}

			ng := engine.New(opts)
			hintsRecorder := &hintRecordingQuerier{}
			queryable := &storage.MockQueryable{MockQuerier: hintsRecorder}
			ctx := context.Background()

			var (
				query promql.Query
				err   error
			)
			if tc.end == 0 {
				query, err = ng.NewInstantQuery(ctx, queryable, nil, tc.query, timestamp.Time(tc.start))
			} else {
				query, err = ng.NewRangeQuery(ctx, queryable, nil, tc.query, timestamp.Time(tc.start), timestamp.Time(tc.end), time.Second)
			}
			testutil.Ok(t, err)

			res := query.Exec(context.Background())
			testutil.Ok(t, res.Err)

			// Selects are done in parallel so check that all hints are
			// present, but order does not matter.
			testutil.Equals(t, len(tc.expected), len(hintsRecorder.hints))
			for _, expected := range tc.expected {
				contains := false
				for _, hint := range hintsRecorder.hints {
					if reflect.DeepEqual(expected, hint) {
						contains = true
					}
				}
				testutil.Assert(t, contains, "hints did not contain contain %#v", expected)
			}
		})
	}
}

// TODO: Prometheus 3.16 counts a subquery's inner samples in TotalSamples
// (prometheus#19165, prometheus#19873); the engine still counts the
// materialized subquery points. Tracked in a follow-up PR.
const subqueryTotalSamplesTODO = "subquery TotalSamples differ from Prometheus 3.16 (prometheus#19165)"

func TestQueryStats(t *testing.T) {
	cases := []struct {
		name  string
		load  string
		query string
		start time.Time
		end   time.Time
		step  time.Duration
		// skip disables the case with a reason.
		skip string
	}{
		{
			name: "nested subquery",
			skip: subqueryTotalSamplesTODO,
			load: `load 15s
			    http_requests_total{pod="nginx-1"} 1+2x1000
			    http_requests_total{pod="nginx-2"} 1+3x10`,
			query: `sum_over_time(deriv(rate(http_requests_total[30s])[1m:30s])[2m:])`,
			start: time.Unix(0, 0),
			end:   time.Unix(3600, 0),
			step:  time.Second * 10,
		},
		{
			name: "subquery",
			skip: subqueryTotalSamplesTODO,
			load: `load 15s
			    http_requests_total{pod="nginx-1"} 1+2x200
			    http_requests_total{pod="nginx-2"} 1+3x200`,
			query: `max_over_time(sum(http_requests_total)[30s:15s])`,
			start: time.Unix(0, 0),
			end:   time.Unix(1500, 0),
			step:  time.Second * 30,
		},
		{
			name: "subquery different time range",
			skip: subqueryTotalSamplesTODO,
			load: `load 15s
			    http_requests_total{pod="nginx-1"} 1+2x200
			    http_requests_total{pod="nginx-2"} 1+3x200`,
			query: `max_over_time(sum(http_requests_total)[30s:15s])`,
			start: time.Unix(60, 0),
			end:   time.Unix(1000, 0),
			step:  time.Second * 30,
		},
		{
			name: "vector selector",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x100
			    http_requests_total{pod="nginx-2"} 1+2x100`,
			query: `http_requests_total{pod="nginx-1"}`,
			start: time.Unix(0, 0),
			end:   time.Unix(1800, 0),
			step:  time.Second * 30,
		},
		{
			name: "vector selector sparse",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x100
			    http_requests_total{pod="nginx-2"} 1+2x20`,
			query: `rate(http_requests_total{pod="nginx-2"}[10s])`,
			start: time.Unix(0, 0),
			end:   time.Unix(1800, 0),
			step:  time.Second * 30,
		},
		{
			name: "sum",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x100
			    http_requests_total{pod="nginx-2"} 1+2x100`,
			query: `sum(http_requests_total)`,
			start: time.Unix(0, 0),
			end:   time.Unix(1200, 0),
			step:  time.Second * 30,
		},
		{
			name: "sum rate",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x100
			    http_requests_total{pod="nginx-2"} 1+2x100`,
			query: `sum(rate(http_requests_total[1m]))`,
			start: time.Unix(0, 0),
			end:   time.Unix(1800, 0),
			step:  time.Second * 30,
		},
		{
			name: "sum rate large window",
			load: `load 2m
			    http_requests_total{pod="nginx-1"} 1+1x100
			    http_requests_total{pod="nginx-2"} 1+2x100`,
			query: `sum(rate(http_requests_total[1m]))`,
			start: time.Unix(0, 0),
			end:   time.Unix(1800, 0),
			step:  time.Second * 30,
		},
		{
			name: "sum rate sparse",
			load: `load 2m
			    http_requests_total{pod="nginx-1"} 1+1x5
			    http_requests_total{pod="nginx-2"} 1+2x5`,
			query: `sum(rate(http_requests_total[1m]))`,
			start: time.Unix(0, 0),
			end:   time.Unix(1800, 0),
			step:  time.Second * 30,
		},
		{
			name: "label_replace",
			load: `load 2m
			    http_requests_total{pod="nginx-1"} 1+1x5
			    http_requests_total{pod="nginx-2"} 1+2x5`,
			query: `label_replace(http_requests_total, "replace", "$1", "pod", "(.*)")`,
			start: time.Unix(1, 0),
			end:   time.Unix(1800, 0),
			step:  time.Second * 30,
		},
		{
			name: "step invariant with samples",
			load: `load 5m
			    http_requests_total{pod="nginx-1"} 1+1x5
			    http_requests_total{pod="nginx-2"} 1+2x5`,
			query: `sum without (__name__) (http_requests_total @ end())`,
			start: time.Unix(1, 0),
			end:   time.Unix(600, 0),
			step:  time.Second * 34,
		},
		{
			name: "step invariant without samples",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1.00+1.00x15
			    http_requests_total{pod="nginx-2"}  1+2.00x21`,
			query: `pi()`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(120000),
			step:  time.Second * 30,
		},
		{
			name: "fuzz subquery without enough samples",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1.00+1.00x15
			    http_requests_total{pod="nginx-2"}  1+2.00x21`,
			query: `rate({__name__="http_requests_total"} offset -6s[1h:1m] offset 1m29s)`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(120000),
			step:  time.Second * 30,
		},
		{
			name: "native histogram sum compact",
			load: `load 2m
			    http_request_duration_seconds{pod="nginx-1"} {{schema:0 count:3 sum:14.00 buckets:[1 2]}}+{{schema:0 count:4 buckets:[1 2 1]}}x20
			    http_request_duration_seconds{pod="nginx-2"} {{schema:0 count:2 sum:14.00 buckets:[2]}}+{{schema:0 count:6 buckets:[2 2 2]}}x20`,
			query: `--sum by (pod) ({__name__="http_request_duration_seconds"})`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(2400000),
			step:  time.Second * 30,
		},
		{
			name: "native histogram rate with counter reset and step equal to window",
			load: `load 30s
			    some_metric {{schema:0 sum:1 count:1 buckets:[1]}} {{schema:0 sum:0 count:0 buckets:[1]}} {{schema:0 sum:5 count:4 buckets:[1 2 1]}} {{schema:0 sum:1 count:1 buckets:[1]}}`,
			query: `rate(some_metric[1m])`,
			start: time.Unix(-60, 0),
			end:   time.Unix(120, 0),
			step:  time.Second * 30,
		},
		{
			name: "native histogram histogram_quantile",
			load: `load 2m
			    http_request_duration_seconds{pod="nginx-1"} {{schema:0 count:3 sum:14.00 buckets:[1 2]}}+{{schema:0 count:4 buckets:[1 2 1]}}x20
			    http_request_duration_seconds{pod="nginx-2"} {{schema:0 count:2 sum:14.00 buckets:[2]}}+{{schema:0 count:6 buckets:[2 2 2]}}x20`,
			query: `histogram_quantile(0.9, {__name__="http_request_duration_seconds"})`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(2400000),
			step:  time.Second * 30,
		},
		{
			name: "fuzz aggregation with scalar param",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} -77.00+1.00x15
			    http_requests_total{pod="nginx-2"}  1+0.67x21`,
			query: `
quantile without (pod) (
  scalar({__name__="http_requests_total"} offset 2m58s),
  {__name__="http_requests_total"}
)`,
			start: time.UnixMilli(0),
			end:   time.UnixMilli(221000),
			step:  time.Second * 30,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skip != "" {
				t.Skip(tc.skip)
			}
			t.Parallel()

			opts := engine.Opts{
				Timeout:                  300 * time.Second,
				MaxSamples:               math.MaxInt64,
				EnablePerStepStats:       true,
				NoStepSubqueryIntervalFn: func(rangeMillis int64) int64 { return 30 * time.Second.Milliseconds() },
			}
			qOpts := promql.NewPrometheusQueryOpts(true, 5*time.Minute, nil)

			storage := teststorage.LoadedStorage(t, tc.load)
			defer storage.Close()

			ctx := context.Background()

			oldEngine := promql.NewEngine(prometheusEngineOpts(opts))
			newEngineOpts := opts
			newEngineOpts.EnableAnalysis = true
			newEngine := engine.New(newEngineOpts)

			// Instant query
			oldQ, err := oldEngine.NewInstantQuery(ctx, storage, qOpts, tc.query, tc.end)
			testutil.Ok(t, err)
			oldResult := oldQ.Exec(ctx)
			oldStats := oldQ.Stats()
			stats.NewQueryStats(oldStats)

			newQ, err := newEngine.NewInstantQuery(ctx, storage, qOpts, tc.query, tc.end)
			testutil.Ok(t, err)
			newResult := newQ.Exec(ctx)
			newStats := newQ.Stats()
			stats.NewQueryStats(newStats)

			testutil.WithGoCmp(comparer).Equals(t, oldResult, newResult)
			if oldResult.Err == nil {
				testutil.WithGoCmp(samplesComparer).Equals(t, oldStats.Samples, newStats.Samples)
			}

			// Range query
			oldQ, err = oldEngine.NewRangeQuery(ctx, storage, qOpts, tc.query, tc.start, tc.end, tc.step)
			testutil.Ok(t, err)
			oldResult = oldQ.Exec(ctx)
			oldStats = oldQ.Stats()
			stats.NewQueryStats(oldStats)

			newQ, err = newEngine.NewRangeQuery(ctx, storage, qOpts, tc.query, tc.start, tc.end, tc.step)
			testutil.Ok(t, err)
			newResult = newQ.Exec(ctx)
			newStats = newQ.Stats()
			stats.NewQueryStats(newStats)

			testutil.WithGoCmp(comparer).Equals(t, oldResult, newResult)
			if oldResult.Err == nil {
				testutil.WithGoCmp(samplesComparer).Equals(t, oldStats.Samples, newStats.Samples)
			}
		})
	}
}

func storageWithMockSeries(mockSeries ...*mockSeries) *storage.MockQueryable {
	series := make([]storage.Series, 0, len(mockSeries))
	for _, mock := range mockSeries {
		series = append(series, storage.Series(mock))
	}
	return storageWithSeries(series...)
}

func storageWithSeries(series ...storage.Series) *storage.MockQueryable {
	return &storage.MockQueryable{
		MockQuerier: &storage.MockQuerier{
			SelectMockFunction: func(sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
				result := make([]storage.Series, 0)
			loopSeries:
				for _, s := range series {
					for _, m := range matchers {
						lbl := s.Labels().Get(m.Name)
						if !m.Matches(lbl) {
							continue loopSeries
						}
					}
					result = append(result, s)
				}
				return newTestSeriesSet(result...)
			},
		},
	}
}

type byTimestamps mockSeries

func (b byTimestamps) Len() int {
	return len(b.timestamps)
}

func (b byTimestamps) Less(i, j int) bool {
	return b.timestamps[i] < b.timestamps[j]
}

func (b byTimestamps) Swap(i, j int) {
	b.timestamps[i], b.timestamps[j] = b.timestamps[j], b.timestamps[i]
	b.values[i], b.values[j] = b.values[j], b.values[i]
}

type mockSeries struct {
	labels     []string
	timestamps []int64
	values     []float64
}

func newMockSeries(labels []string, timestamps []int64, values []float64) *mockSeries {
	for i := range timestamps {
		timestamps[i] = timestamps[i] * 1000
	}
	return &mockSeries{labels: labels, timestamps: timestamps, values: values}
}

func (m mockSeries) Labels() labels.Labels {
	return labels.FromStrings(m.labels...)
}

func (m mockSeries) Iterator(chunkenc.Iterator) chunkenc.Iterator {
	return &mockIterator{
		i:          -1,
		timestamps: m.timestamps,
		values:     m.values,
	}
}

type mockIterator struct {
	i          int
	timestamps []int64
	values     []float64
}

func (m *mockIterator) Next() chunkenc.ValueType {
	m.i++
	if m.i >= len(m.values) {
		return chunkenc.ValNone
	}

	return chunkenc.ValFloat
}

func (m *mockIterator) Seek(t int64) chunkenc.ValueType {
	if m.i > -1 && m.i < len(m.timestamps) {
		currentTS := m.timestamps[m.i]
		if currentTS >= t {
			return chunkenc.ValFloat
		}
	}
	for {
		next := m.Next()
		if next == chunkenc.ValNone {
			return chunkenc.ValNone
		}

		if m.AtT() >= t {
			return next
		}
	}
}

func (m *mockIterator) At() (int64, float64) {
	return m.timestamps[m.i], m.values[m.i]
}

func (m *mockIterator) AtHistogram(_ *histogram.Histogram) (int64, *histogram.Histogram) {
	return 0, nil
}

func (m *mockIterator) AtFloatHistogram(_ *histogram.FloatHistogram) (int64, *histogram.FloatHistogram) {
	return 0, nil
}

func (m *mockIterator) AtT() int64  { return m.timestamps[m.i] }
func (m *mockIterator) AtST() int64 { return 0 }

func (m *mockIterator) Err() error { return nil }

type slowSeriesSet struct {
	empty bool
	delay time.Duration
}

func newSlowSeriesSet(delay time.Duration) *slowSeriesSet {
	return &slowSeriesSet{delay: delay}
}

func (s *slowSeriesSet) Next() bool {
	if s.empty {
		return false
	}
	s.empty = true
	<-time.After(s.delay)
	return true
}

func (s slowSeriesSet) At() storage.Series {
	return storage.MockSeries(nil, []int64{0}, []float64{0}, nil)
}

func (s slowSeriesSet) Err() error { return nil }

func (s slowSeriesSet) Warnings() annotations.Annotations { return nil }

type testSeriesSet struct {
	i      int
	series []storage.Series
	warns  annotations.Annotations
	err    error
}

func newTestSeriesSet(series ...storage.Series) storage.SeriesSet {
	return &testSeriesSet{
		i:      -1,
		series: series,
	}
}

func newWarningsSeriesSet(warns annotations.Annotations) storage.SeriesSet {
	return &testSeriesSet{
		i:     -1,
		warns: warns,
	}
}

func (s *testSeriesSet) Next() bool                        { s.i++; return s.i < len(s.series) }
func (s *testSeriesSet) At() storage.Series                { return s.series[s.i] }
func (s *testSeriesSet) Err() error                        { return s.err }
func (s *testSeriesSet) Warnings() annotations.Annotations { return s.warns }

type slowSeries struct{}

func (d slowSeries) Labels() labels.Labels                        { return labels.FromStrings("foo", "bar") }
func (d slowSeries) Iterator(chunkenc.Iterator) chunkenc.Iterator { return &slowIterator{} }

type slowIterator struct {
	ts int64
}

func (d *slowIterator) AtHistogram(_ *histogram.Histogram) (int64, *histogram.Histogram) {
	panic("not implemented")
}

func (d *slowIterator) AtFloatHistogram(_ *histogram.FloatHistogram) (int64, *histogram.FloatHistogram) {
	panic("not implemented")
}

func (d *slowIterator) AtST() int64 { return 0 }

func (d *slowIterator) AtT() int64 {
	return d.ts
}

func (d *slowIterator) At() (int64, float64) {
	return d.ts, 1
}

func (d *slowIterator) Next() chunkenc.ValueType {
	<-time.After(10 * time.Millisecond)
	d.ts += 30 * 1000
	return chunkenc.ValFloat
}

func (d *slowIterator) Seek(t int64) chunkenc.ValueType {
	<-time.After(10 * time.Millisecond)
	d.ts = t
	return chunkenc.ValFloat
}
func (d *slowIterator) Err() error { return nil }

type mockRuntimeErr struct{}

func (m *mockRuntimeErr) Error() string {
	return "panic!"
}

func (m *mockRuntimeErr) RuntimeError() {
}

func TestEngineRecoversFromPanic(t *testing.T) {
	t.Parallel()

	querier := &storage.MockQueryable{
		MockQuerier: &storage.MockQuerier{
			SelectMockFunction: func(sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
				panic(runtime.Error(&mockRuntimeErr{}))
			},
		},
	}
	t.Run("instant", func(t *testing.T) {
		newEngine := engine.New(engine.Opts{})
		ctx := context.Background()
		q, err := newEngine.NewInstantQuery(ctx, querier, nil, "somequery", time.Time{})
		testutil.Ok(t, err)

		r := q.Exec(ctx)
		testutil.Assert(t, r.Err.Error() == "unexpected panic: panic!")
	})

	t.Run("range", func(t *testing.T) {
		newEngine := engine.New(engine.Opts{})
		ctx := context.Background()
		q, err := newEngine.NewRangeQuery(ctx, querier, nil, "somequery", time.Time{}, time.Time{}, 42)
		testutil.Ok(t, err)

		r := q.Exec(ctx)
		testutil.Assert(t, r.Err.Error() == "unexpected panic: panic!")
	})
}

func TestNativeHistogramRateWithNaN(t *testing.T) {
	type HPoint struct {
		T int64
		H *histogram.FloatHistogram
	}

	testStorage := teststorage.New(t)
	defer testStorage.Close()

	app := testStorage.Appender(t.Context())
	points := []HPoint{
		{T: 5574708, H: tsdbutil.GenerateTestFloatHistogram(1)},
		{T: 5604708, H: tsdbutil.GenerateTestFloatHistogram(2)},
		{T: 5634708, H: tsdbutil.GenerateTestFloatHistogram(3)},

		{T: 6146221, H: &histogram.FloatHistogram{Sum: math.NaN()}},
		{T: 6176221, H: tsdbutil.GenerateTestFloatHistogram(1)},
		{T: 6206221, H: tsdbutil.GenerateTestFloatHistogram(1)},
		{T: 6236221, H: tsdbutil.GenerateTestFloatHistogram(1)},
	}
	for _, point := range points {
		_, err := app.AppendHistogram(0, labels.FromStrings(labels.MetricName, "test_metric"), point.T, nil, point.H)
		require.NoError(t, err)
	}
	require.NoError(t, app.Commit())

	var (
		opts = engine.Opts{
			Timeout:    1 * time.Hour,
			MaxSamples: 1e16,
		}
		start = time.UnixMilli(6146221)
		end   = time.UnixMilli(6236221)

		step = 60 * time.Second
	)
	execQuery := func(ng promql.QueryEngine) *promql.Result {
		qry, err := ng.NewRangeQuery(context.TODO(), testStorage, nil, "histogram_count(rate(test_metric[10m]))", start, end, step)
		require.NoError(t, err)
		return qry.Exec(context.Background())
	}

	promResult := execQuery(promql.NewEngine(prometheusEngineOpts(opts)))
	newResult := execQuery(engine.New(opts))
	testutil.WithGoCmp(comparer).Equals(t, promResult, newResult)
}

type histogramTestCase struct {
	name                   string
	query                  string
	start                  time.Time
	wantEmptyForMixedTypes bool
}

type histogramGeneratorFunc func(app storage.Appender, numSeries int, withMixedTypes bool) error

func TestNativeHistograms(t *testing.T) {
	t.Parallel()
	opts := engine.Opts{
		EnableExperimentalFunctions: true,
		Timeout:                     1 * time.Hour,
		MaxSamples:                  1e16,
	}

	cases := []histogramTestCase{
		{
			name:  "count_over_time() with different start time",
			query: `count_over_time(native_histogram_series[1m15s])`,
			start: time.Unix(400, 0),
		},
		{
			name:  "irate()",
			query: `irate(native_histogram_series[1m])`,
		},
		{
			name:  "rate()",
			query: `rate(native_histogram_series[1m])`,
		},
		{
			name:  "increase()",
			query: `increase(native_histogram_series[1m])`,
		},
		{
			name:  "delta()",
			query: `delta(native_histogram_series[1m])`,
		},
		{
			name:                   "sum()",
			query:                  `sum(native_histogram_series)`,
			wantEmptyForMixedTypes: true,
		},
		{
			name:                   "sum by (foo)",
			query:                  `sum by (foo) (native_histogram_series)`,
			wantEmptyForMixedTypes: true,
		},
		{
			name:                   "avg()",
			query:                  `avg(native_histogram_series)`,
			wantEmptyForMixedTypes: true,
		},
		{
			name:                   "avg by (foo)",
			query:                  `avg by (foo) (native_histogram_series)`,
			wantEmptyForMixedTypes: true,
		},
		{
			name:  "count",
			query: `count(native_histogram_series)`,
		},
		{
			name:  "count by (foo)",
			query: `count by (foo) (native_histogram_series)`,
		},
		{
			name:  "max",
			query: `max(native_histogram_series)`,
		},
		{
			name:  "max by (foo)",
			query: `max by (foo) (native_histogram_series)`,
		},
		{
			name:  "min",
			query: `min(native_histogram_series)`,
		},
		{
			name:  "min by (foo)",
			query: `min by (foo) (native_histogram_series)`,
		},
		{
			name:  "absent",
			query: `absent(native_histogram_series)`,
		},
		{
			name:  "histogram_sum",
			query: `histogram_sum(native_histogram_series)`,
		},
		{
			name:  "histogram_count",
			query: `histogram_count(native_histogram_series)`,
		},
		{
			name:  "histogram_avg",
			query: `histogram_avg(native_histogram_series)`,
		},
		{
			name:  "histogram_count of histogram product",
			query: `histogram_count(native_histogram_series * native_histogram_series)`,
		},
		{
			name:  "histogram_sum / histogram_count",
			query: `histogram_sum(native_histogram_series) / histogram_count(native_histogram_series)`,
		},
		{
			name:  "histogram_sum over histogram_quantile",
			query: `histogram_sum(scalar(histogram_quantile(1, sum(native_histogram_series))) * native_histogram_series)`,
		},
		{
			name: "histogram_sum over histogram_fraction",
			query: `
histogram_sum(
  scalar(histogram_fraction(-Inf, +Inf, sum(native_histogram_series))) * native_histogram_series
)`,
		},
		{
			name:  "histogram_quantile",
			query: `histogram_quantile(0.7, native_histogram_series)`,
		},
		{
			name:  "timestamp()",
			query: `timestamp(-native_histogram_series)`,
		},
		{
			// Test strange query with a mix of histogram functions.
			name:  "histogram_quantile(histogram_sum)",
			query: `histogram_quantile(0.7, histogram_sum(native_histogram_series))`,
		},
		{
			name:  "histogram_count * histogram aggregation",
			query: `scalar(histogram_count(sum(native_histogram_series))) * sum(native_histogram_series)`,
		},
		{
			name:  "histogram_fraction",
			query: `histogram_fraction(0, 0.2, native_histogram_series)`,
		},
		{
			name:  "histogram_stdvar",
			query: `histogram_stdvar(native_histogram_series)`,
		},
		{
			name:  "histogram_stddev",
			query: `histogram_stddev(native_histogram_series)`,
		},
		{
			name:  "histogram_count over histogram_stddev product",
			query: `histogram_count(histogram_stddev(native_histogram_series) * native_histogram_series)`,
		},
		{
			name:  "lhs multiplication",
			query: `native_histogram_series * 3`,
		},
		{
			name:  "rhs multiplication",
			query: `3 * native_histogram_series`,
		},
		{
			name:  "lhs division",
			query: `native_histogram_series / 2`,
		},
		{
			name:  "subqueries",
			query: `increase(rate(native_histogram_series[2m])[2m:15s])`,
		},
		{
			name: "Binary OR",
			query: `
  native_histogram_series
or
  (histogram_quantile(0.7, native_histogram_series) or rate(native_histogram_series[2m]))`,
		},
		{
			name:  "Mixed Binary OR",
			query: `sum(native_histogram_series) or native_histogram_series`, // sum will be a single float value, float series on lhs of 'or'
		},
		{
			name: "Binary AND",
			query: `
  (rate(native_histogram_series[2m]) and histogram_quantile(0.7, native_histogram_series))
and
  native_histogram_series`,
		},
		{
			name:  "Mixed Binary AND",
			query: `native_histogram_series and count(native_histogram_series)`, // count will be a single float value, float series on 'rhs' of 'and'
		},
		{
			name:  "many-to-many join Unless",
			query: `sum without (foo) (native_histogram_series) unless native_histogram_series / 2`,
		},
		{
			name:  "Mixed many-to-many join Unless",
			query: `native_histogram_series * 3 unless avg(native_histogram_series)`,
		},
		{
			name:  "Limitk aggregation",
			query: `limitk(2, native_histogram_series)`,
		},
		{
			name:  "limitk by",
			query: `limitk(2, native_histogram_series) by (foo) and native_histogram_series`,
		},
		{
			name:  "Limit_ratio aggregation",
			query: `limit_ratio(0.4, native_histogram_series)`,
		},
		{
			name:  "limit_ratio by",
			query: `limit_ratio(0.33, native_histogram_series) by (foo) or native_histogram_series`,
		},
	}

	defer pprof.StopCPUProfile()
	t.Run("integer_histograms", func(t *testing.T) {
		t.Parallel()
		testNativeHistograms(t, cases, opts, generateNativeHistogramSeries)
	})
	t.Run("float_histograms", func(t *testing.T) {
		t.Parallel()
		testNativeHistograms(t, cases, opts, generateFloatHistogramSeries)
	})
}

func testNativeHistograms(t *testing.T, cases []histogramTestCase, opts engine.Opts, generateHistograms histogramGeneratorFunc) {
	numHistograms := 10
	mixedTypesOpts := []bool{false, true}
	var (
		queryStart = time.Unix(50, 0)
		queryEnd   = time.Unix(600, 0)
		queryStep  = 30 * time.Second
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, withMixedTypes := range mixedTypesOpts {
				t.Run(fmt.Sprintf("mixedTypes=%t", withMixedTypes), func(t *testing.T) {
					storage := teststorage.New(t)
					defer storage.Close()

					app := storage.Appender(context.TODO())
					err := generateHistograms(app, numHistograms, withMixedTypes)
					testutil.Ok(t, err)
					testutil.Ok(t, app.Commit())

					promEngine := promql.NewEngine(prometheusEngineOpts(opts))
					thanosEngineOpts := opts
					thanosEngineOpts.LogicalOptimizers = logicalplan.AllOptimizers
					thanosEngine := engine.New(thanosEngineOpts)

					t.Run("instant", func(t *testing.T) {
						ctx := context.Background()
						q1, err := thanosEngine.NewInstantQuery(ctx, storage, nil, tc.query, time.Unix(50, 0))
						testutil.Ok(t, err)
						newResult := q1.Exec(ctx)
						testutil.Ok(t, newResult.Err)

						q2, err := promEngine.NewInstantQuery(ctx, storage, nil, tc.query, time.Unix(50, 0))
						testutil.Ok(t, err)
						promResult := q2.Exec(ctx)
						testutil.Ok(t, promResult.Err)
						promVector, err := promResult.Vector()
						testutil.Ok(t, err)

						// Make sure we're not getting back empty results.
						if withMixedTypes && tc.wantEmptyForMixedTypes {
							testutil.Assert(t, len(promVector) == 0)
							testutil.Equals(t, len(promResult.Warnings), len(newResult.Warnings))
						}

						testutil.WithGoCmp(comparer).Equals(t, promResult, newResult, queryExplanation(q1))
					})

					t.Run("range", func(t *testing.T) {
						if tc.start == (time.Time{}) {
							tc.start = queryStart
						}
						ctx := context.Background()
						q1, err := thanosEngine.NewRangeQuery(ctx, storage, nil, tc.query, tc.start, queryEnd, queryStep)
						testutil.Ok(t, err)
						newResult := q1.Exec(ctx)
						testutil.Ok(t, newResult.Err)

						q2, err := promEngine.NewRangeQuery(ctx, storage, nil, tc.query, tc.start, queryEnd, queryStep)
						testutil.Ok(t, err)
						promResult := q2.Exec(ctx)
						testutil.Ok(t, promResult.Err)
						promMatrix, err := promResult.Matrix()
						testutil.Ok(t, err)

						// Make sure we're not getting back empty results.
						if withMixedTypes && tc.wantEmptyForMixedTypes {
							testutil.Assert(t, len(promMatrix) == 0)
							testutil.Equals(t, len(promResult.Warnings), len(newResult.Warnings))
							testutil.Equals(t, "PromQL warning: encountered a mix of histograms and floats for aggregation", newResult.Warnings.AsErrors()[0].Error())
						}
						testutil.WithGoCmp(comparer).Equals(t, promResult, newResult, queryExplanation(q1))
					})
				})
			}
		})
	}
}

func generateNativeHistogramSeries(app storage.Appender, numSeries int, withMixedTypes bool) error {
	commonLabels := []string{labels.MetricName, "native_histogram_series", "foo", "bar"}
	series := make([][]*histogram.Histogram, numSeries)
	for i := range series {
		series[i] = tsdbutil.GenerateTestHistograms(2000)
	}
	higherSchemaHist := &histogram.Histogram{
		Schema: 3,
		PositiveSpans: []histogram.Span{
			{Offset: -5, Length: 2}, // -5 -4
			{Offset: 2, Length: 3},  // -1 0 1
			{Offset: 2, Length: 2},  // 4 5
		},
		PositiveBuckets: []int64{1, 2, -2, 1, -1, 0, 3},
		Count:           13,
	}

	for sid, histograms := range series {
		lbls := append(commonLabels, "h", strconv.Itoa(sid))
		for i := range histograms {
			ts := time.Unix(int64(i*15), 0).UnixMilli()
			if i == 0 {
				// Inject a histogram with a higher schema.
				// Regression test for:
				// * https://github.com/thanos-io/promql-engine/pull/182
				// * https://github.com/thanos-io/promql-engine/pull/183.
				if _, err := app.AppendHistogram(0, labels.FromStrings(lbls...), ts, higherSchemaHist, nil); err != nil {
					return err
				}
			}
			if _, err := app.AppendHistogram(0, labels.FromStrings(lbls...), ts, histograms[i], nil); err != nil {
				return err
			}
			if withMixedTypes {
				if _, err := app.Append(0, labels.FromStrings(append(lbls, "classic", "1", "le", "1")...), ts, float64(i)); err != nil {
					return err
				}
				if _, err := app.Append(0, labels.FromStrings(append(lbls, "classic", "1", "le", "+Inf")...), ts, float64(i*2)); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func generateFloatHistogramSeries(app storage.Appender, numSeries int, withMixedTypes bool) error {
	lbls := []string{labels.MetricName, "native_histogram_series", "foo", "bar"}
	h1 := tsdbutil.GenerateTestFloatHistograms(numSeries)
	h2 := tsdbutil.GenerateTestFloatHistograms(numSeries)
	for i := range h1 {
		ts := time.Unix(int64(i*15), 0).UnixMilli()
		if withMixedTypes {
			if _, err := app.Append(0, labels.FromStrings(append(lbls, "le", "1")...), ts, float64(i)); err != nil {
				return err
			}
			if _, err := app.Append(0, labels.FromStrings(append(lbls, "le", "+Inf")...), ts, float64(i*2)); err != nil {
				return err
			}
		}
		if _, err := app.AppendHistogram(0, labels.FromStrings(append(lbls, "h", "1")...), ts, nil, h1[i]); err != nil {
			return err
		}
		if _, err := app.AppendHistogram(0, labels.FromStrings(append(lbls, "h", "2")...), ts, nil, h2[i]); err != nil {
			return err
		}
	}
	return nil
}

func TestMixedNativeHistogramTypes(t *testing.T) {
	t.Parallel()
	histograms := tsdbutil.GenerateTestHistograms(2)

	storage := teststorage.New(t)
	defer storage.Close()

	lbls := []string{labels.MetricName, "native_histogram_series"}

	app := storage.Appender(context.TODO())
	_, err := app.AppendHistogram(0, labels.FromStrings(lbls...), 0, nil, histograms[0].ToFloat(nil))
	testutil.Ok(t, err)
	testutil.Ok(t, app.Commit())

	app = storage.Appender(context.TODO())
	_, err = app.AppendHistogram(0, labels.FromStrings(lbls...), 30_000, histograms[1], nil)
	testutil.Ok(t, err)
	testutil.Ok(t, app.Commit())

	opts := engine.Opts{
		Timeout:           1 * time.Hour,
		MaxSamples:        1e10,
		LogicalOptimizers: logicalplan.AllOptimizers,
	}
	engine := engine.New(opts)

	ctx := context.Background()

	t.Run("vector_select", func(t *testing.T) {
		qry, err := engine.NewInstantQuery(ctx, storage, nil, "sum(native_histogram_series)", time.Unix(30, 0))
		testutil.Ok(t, err)
		res := qry.Exec(context.Background())
		testutil.Ok(t, res.Err)
		actual, err := res.Vector()
		testutil.Ok(t, err)

		testutil.Equals(t, 1, len(actual), "expected vector with 1 element")
		expected := histograms[1].ToFloat(nil)
		expected.CounterResetHint = histogram.UnknownCounterReset
		testutil.Equals(t, expected, actual[0].H)
	})

	t.Run("matrix_select", func(t *testing.T) {
		qry, err := engine.NewRangeQuery(ctx, storage, nil, "rate(native_histogram_series[1m1s])", time.Unix(0, 0), time.Unix(60, 0), 60*time.Second)
		testutil.Ok(t, err)
		res := qry.Exec(context.Background())
		testutil.Ok(t, res.Err)
		actual, err := res.Matrix()
		testutil.Ok(t, err)

		testutil.Equals(t, 1, len(actual), "expected 1 series")
		testutil.Equals(t, 1, len(actual[0].Histograms), "expected 1 point")

		diff, _, _, err := histograms[1].ToFloat(nil).Sub(histograms[0].ToFloat(nil))
		testutil.Ok(t, err)
		expected := diff.Mul(1 / float64(30))
		expected.CounterResetHint = histogram.GaugeType
		testutil.Equals(t, expected, actual[0].Histograms[0].H)
	})
}

type seriesByLabels []promql.Series

func (b seriesByLabels) Len() int           { return len(b) }
func (b seriesByLabels) Swap(i, j int)      { b[i], b[j] = b[j], b[i] }
func (b seriesByLabels) Less(i, j int) bool { return labels.Compare(b[i].Metric, b[j].Metric) < 0 }

type samplesByLabels []promql.Sample

func (b samplesByLabels) Len() int           { return len(b) }
func (b samplesByLabels) Swap(i, j int)      { b[i], b[j] = b[j], b[i] }
func (b samplesByLabels) Less(i, j int) bool { return labels.Compare(b[i].Metric, b[j].Metric) < 0 }

const epsilon = 1e-6
const fraction = 1e-10

func floatsMatch(f1, f2 []float64) bool {
	if len(f1) != len(f2) {
		return false
	}
	for i, f := range f1 {
		if !cmp.Equal(f, f2[i], cmpopts.EquateNaNs(), cmpopts.EquateApprox(fraction, epsilon)) {
			return false
		}
	}
	return true
}

// spansMatch returns true if both spans represent the same bucket layout
// after combining zero length spans with the next non-zero length span.
// Copied from: https://github.com/prometheus/prometheus/blob/3d245e31d31774f62ff18c36039315fa55fe252c/model/histogram/histogram.go#L287
func spansMatch(s1, s2 []histogram.Span) bool {
	if len(s1) == 0 && len(s2) == 0 {
		return true
	}

	s1idx, s2idx := 0, 0
	for {
		if s1idx >= len(s1) {
			return allEmptySpans(s2[s2idx:])
		}
		if s2idx >= len(s2) {
			return allEmptySpans(s1[s1idx:])
		}

		currS1, currS2 := s1[s1idx], s2[s2idx]
		s1idx++
		s2idx++
		if currS1.Length == 0 {
			// This span is zero length, so we add consecutive such spans
			// until we find a non-zero span.
			for ; s1idx < len(s1) && s1[s1idx].Length == 0; s1idx++ {
				currS1.Offset += s1[s1idx].Offset
			}
			if s1idx < len(s1) {
				currS1.Offset += s1[s1idx].Offset
				currS1.Length = s1[s1idx].Length
				s1idx++
			}
		}
		if currS2.Length == 0 {
			// This span is zero length, so we add consecutive such spans
			// until we find a non-zero span.
			for ; s2idx < len(s2) && s2[s2idx].Length == 0; s2idx++ {
				currS2.Offset += s2[s2idx].Offset
			}
			if s2idx < len(s2) {
				currS2.Offset += s2[s2idx].Offset
				currS2.Length = s2[s2idx].Length
				s2idx++
			}
		}

		if currS1.Length == 0 && currS2.Length == 0 {
			// The last spans of both set are zero length. Previous spans match.
			return true
		}

		if currS1.Offset != currS2.Offset || currS1.Length != currS2.Length {
			return false
		}
	}
}

func allEmptySpans(s []histogram.Span) bool {
	for _, ss := range s {
		if ss.Length > 0 {
			return false
		}
	}
	return true
}

var (
	// comparer should be used to compare promql results between engines.
	comparer = cmp.Comparer(func(x, y *promql.Result) bool {
		compareFloats := func(l, r float64) bool {
			return cmp.Equal(l, r, cmpopts.EquateNaNs(), cmpopts.EquateApprox(fraction, epsilon))
		}
		compareHistograms := func(l, r *histogram.FloatHistogram) bool {
			if l == nil && r == nil {
				return true
			}

			if l == nil && r != nil {
				return false
			}

			// Copied from https://github.com/prometheus/prometheus/blob/3d245e31d31774f62ff18c36039315fa55fe252c/model/histogram/float_histogram.go#L471
			// and extended to use approx comparison instead of exact match.
			if l.Schema != r.Schema || !compareFloats(l.Count, r.Count) || !compareFloats(l.Sum, r.Sum) {
				return false
			}

			if l.UsesCustomBuckets() {
				if !floatsMatch(l.CustomValues, r.CustomValues) {
					return false
				}
			}

			if l.ZeroThreshold != r.ZeroThreshold || !compareFloats(l.ZeroCount, r.ZeroCount) {
				return false
			}

			if !spansMatch(l.NegativeSpans, r.NegativeSpans) {
				return false
			}

			if !floatsMatch(l.NegativeBuckets, r.NegativeBuckets) {
				return false
			}

			if !spansMatch(l.PositiveSpans, r.PositiveSpans) {
				return false
			}

			if !floatsMatch(l.PositiveBuckets, r.PositiveBuckets) {
				return false
			}

			return true
		}
		compareAnnotations := func(l, r annotations.Annotations) bool {
			// TODO: discard promql annotations for now, once we support them we should add them back
			discardPromqlAnnotations := func(k string, _ error) bool {
				hasInfoPrefix := strings.HasPrefix(k, annotations.PromQLInfo.Error())
				hasWarnPrefix := strings.HasPrefix(k, annotations.PromQLWarning.Error())
				return hasInfoPrefix || hasWarnPrefix
			}
			maps.DeleteFunc(l, discardPromqlAnnotations)
			maps.DeleteFunc(r, discardPromqlAnnotations)

			if len(l) != len(r) {
				return false
			}
			for k, v := range l {
				if !cmp.Equal(r[k], v) {
					return false
				}
			}
			for k, v := range r {
				if !cmp.Equal(l[k], v) {
					return false
				}
			}
			return true
		}
		compareValueMetrics := func(l, r labels.Labels) (valueMetric bool, equals bool) {
			// For count_value() float values embedded in the labels should be extracted out and compared separately from other labels.
			lLabels := l.Copy()
			rLabels := r.Copy()
			var (
				lVal, rVal     string
				lFloat, rFloat float64
				err            error
			)

			if lVal = lLabels.Get("value"); lVal == "" {
				return false, false
			}

			if rVal = rLabels.Get("value"); rVal == "" {
				return false, false
			}

			if lFloat, err = strconv.ParseFloat(lVal, 64); err != nil {
				return false, false
			}
			if rFloat, err = strconv.ParseFloat(rVal, 64); err != nil {
				return false, false
			}

			// Exclude the value label in comparison.
			lLabels = lLabels.MatchLabels(false, "value")
			rLabels = rLabels.MatchLabels(false, "value")

			if !labels.Equal(lLabels, rLabels) {
				return false, false
			}

			return true, compareFloats(lFloat, rFloat)
		}
		compareMetrics := func(l, r labels.Labels) bool {
			if valueMetric, equals := compareValueMetrics(l, r); valueMetric {
				return equals
			}
			return l.Hash() == r.Hash()
		}

		compareErrors := func(l, r error) (stop bool, result bool) {
			if l == nil && r == nil {
				return false, true
			}
			// If both have errors, consider them equal - error messages may differ
			// between engines (e.g., remote exec wrapper, different series ordering)
			// but what matters is that both produced an error.
			if l != nil && r != nil {
				return true, true
			}
			err := l
			if err == nil {
				err = r
			}
			// Thanos engine handles duplicate label check differently than Prometheus engine.
			return true, err.Error() == extlabels.ErrDuplicateLabelSet.Error()
		}

		if stop, result := compareErrors(x.Err, y.Err); stop {
			return result
		}

		if !compareAnnotations(x.Warnings, y.Warnings) {
			return false
		}

		vx, xvec := x.Value.(promql.Vector)
		vy, yvec := y.Value.(promql.Vector)

		if xvec && yvec {
			if len(vx) != len(vy) {
				return false
			}

			// Sort vector before comparing.
			sort.Sort(samplesByLabels(vx))
			sort.Sort(samplesByLabels(vy))

			for i := range vx {
				if !compareMetrics(vx[i].Metric, vy[i].Metric) {
					return false
				}
				if vx[i].T != vy[i].T {
					return false
				}
				if !compareFloats(vx[i].F, vy[i].F) {
					return false
				}
				if !compareHistograms(vx[i].H, vy[i].H) {
					return false
				}
			}
			return true
		}

		mx, xmat := x.Value.(promql.Matrix)
		my, ymat := y.Value.(promql.Matrix)

		if xmat && ymat {
			if len(mx) != len(my) {
				return false
			}
			// Sort matrix before comparing.
			sort.Sort(seriesByLabels(mx))
			sort.Sort(seriesByLabels(my))
			for i := range mx {
				mxs := mx[i]
				mys := my[i]

				if !compareMetrics(mxs.Metric, mys.Metric) {
					return false
				}

				xps := mxs.Floats
				yps := mys.Floats

				if len(xps) != len(yps) {
					return false
				}
				for j := range xps {
					if xps[j].T != yps[j].T {
						return false
					}
					if !compareFloats(xps[j].F, yps[j].F) {
						return false
					}
				}
				xph := mxs.Histograms
				yph := mys.Histograms

				if len(xph) != len(yph) {
					return false
				}
				for j := range xph {
					if xph[j].T != yph[j].T {
						return false
					}
					if !compareHistograms(xph[j].H, yph[j].H) {
						return false
					}
				}
			}
			return true
		}

		sx, xscalar := x.Value.(promql.Scalar)
		sy, yscalar := y.Value.(promql.Scalar)
		if xscalar && yscalar {
			if sx.T != sy.T {
				return false
			}
			return compareFloats(sx.V, sy.V)
		}
		return false
	})

	samplesComparer = cmp.Comparer(func(x, y *stats.QuerySamples) bool {
		if x == nil && y == nil {
			return true
		}
		if x.TotalSamples != y.TotalSamples {
			return false
		}
		if x.TotalSeries != y.TotalSeries {
			return false
		}

		if !cmp.Equal(x.TotalSamplesPerStep, y.TotalSamplesPerStep) {
			return false
		}

		if !cmp.Equal(x.TotalSamplesPerStepMap(), y.TotalSamplesPerStepMap()) {
			return false
		}
		return true
	})
)

func queryExplanation(q promql.Query) string {
	eq, ok := q.(engine.ExplainableQuery)
	if !ok {
		return ""
	}

	var explain func(w io.Writer, n engine.ExplainOutputNode, indent, indentNext string)

	explain = func(w io.Writer, n engine.ExplainOutputNode, indent, indentNext string) {
		next := n.Children
		me := n.OperatorName

		_, _ = w.Write([]byte(indent))
		_, _ = w.Write([]byte(me))
		if len(next) == 0 {
			_, _ = w.Write([]byte("\n"))
			return
		}

		if me == "[*CancellableOperator]" {
			_, _ = w.Write([]byte(": "))
			explain(w, next[0], "", indentNext)
			return
		}
		_, _ = w.Write([]byte(":\n"))

		for i, n := range next {
			if i == len(next)-1 {
				explain(w, n, indentNext+"└──", indentNext+"   ")
			} else {
				explain(w, n, indentNext+"├──", indentNext+"│  ")
			}
		}
	}

	var b bytes.Buffer
	explain(&b, *eq.Explain(), "", "")

	return fmt.Sprintf("Query: %s\nExplanation:\n%s\n", q.String(), b.String())
}

// Adapted from: https://github.com/prometheus/prometheus/blob/906f6a33b60cec2596018ac8cc97ac41b16b06b7/promql/promqltest/testdata/functions.test#L814
func TestDoubleExponentialSmoothing(t *testing.T) {
	t.Parallel()

	const (
		testTimeout    = 1 * time.Hour
		testMaxSamples = math.MaxInt64
		testQueryStart = 0
		testQueryEnd   = 3600
		testQueryStep  = 30
	)

	defaultStart := time.Unix(testQueryStart, 0)
	defaultEnd := time.Unix(testQueryEnd, 0)
	defaultStep := testQueryStep * time.Second

	cases := []struct {
		name string

		load  string
		query string

		start time.Time
		end   time.Time
		step  time.Duration
	}{
		{
			name: "double exponential smoothing basic",
			load: `load 30s
			    http_requests_total{pod="nginx-1"} 1+1x15
			    http_requests_total{pod="nginx-2"} 1+2x18`,
			query: `double_exponential_smoothing(http_requests_total[5m], 0.1, 0.1)`,
		},
		{
			name: "double exponential smoothing with positive trend",
			load: `load 10s
			    http_requests{job="api-server", instance="0", group="production"}    0+10x1000 100+30x1000
			    http_requests{job="api-server", instance="1", group="production"}    0+20x1000 200+30x1000`,
			query: `double_exponential_smoothing(http_requests[5m], 0.01, 0.1)`,
		},
		{
			name: "double exponential smoothing with negative trend",
			load: `load 10s
			    http_requests{job="api-server", instance="0", group="production"}    8000-10x1000
			    http_requests{job="api-server", instance="1", group="production"}    0-20x1000`,
			query: `double_exponential_smoothing(http_requests[5m], 0.01, 0.1)`,
		},
		{
			name: "double exponential smoothing with mixed histogram data",
			load: `load 30s
			    http_requests_mix{job="api-server", instance="0"} 0+10x1000 100+30x1000 {{schema:0 count:1 sum:2}}x1000
			    http_requests_mix{job="api-server", instance="1"} 0+20x1000 200+30x1000 {{schema:0 count:1 sum:2}}x1000`,
			query: `double_exponential_smoothing(http_requests_mix[5m], 0.01, 0.1)`,
		},
		{
			name: "double exponential smoothing with pure histogram data",
			load: `load 30s
			    http_requests_histogram{job="api-server", instance="1"} {{schema:0 count:1 sum:2}}x1000`,
			query: `double_exponential_smoothing(http_requests_histogram[5m], 0.01, 0.1)`,
		},
	}

	for _, tcase := range cases {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			storage := teststorage.LoadedStorage(t, tcase.load)
			defer storage.Close()

			opts := engine.Opts{
				EnableExperimentalFunctions: true,
				Timeout:                     testTimeout,
				MaxSamples:                  testMaxSamples,
			}

			start := defaultStart
			if !tcase.start.IsZero() {
				start = tcase.start
			}
			end := defaultEnd
			if !tcase.end.IsZero() {
				end = tcase.end
			}
			step := defaultStep
			if tcase.step != 0 {
				step = tcase.step
			}

			ctx := context.Background()
			oldEngine := promql.NewEngine(prometheusEngineOpts(opts))
			q1, err := oldEngine.NewRangeQuery(ctx, storage, nil, tcase.query, start, end, step)
			testutil.Ok(t, errors.Wrap(err, "create old engine range query"))
			oldResult := q1.Exec(ctx)

			newEngine := engine.New(opts)
			q2, err := newEngine.NewRangeQuery(ctx, storage, nil, tcase.query, start, end, step)
			testutil.Ok(t, errors.Wrap(err, "create new engine range query"))
			newResult := q2.Exec(ctx)

			testutil.WithGoCmp(comparer).Equals(t, oldResult, newResult, queryExplanation(q2))
		})
	}
}

func TestInstantQueryPerSeriesReleasePreventMaxSamplesFailure(t *testing.T) {
	t.Parallel()

	numSeries := 5000
	maxSamples := 50000
	queryTime := time.Unix(1800, 0)

	cases := []struct {
		name  string
		query string
	}{
		{
			name:  "sum_rate_30m",
			query: `sum(rate(http_requests_total[30m]))`,
		},
		{
			name:  "sum_increase_30m",
			query: `sum(increase(http_requests_total[30m]))`,
		},
		{
			name:  "sum_present_over_time_25m",
			query: `sum(present_over_time(http_requests_total[25m]))`,
		},
		{
			name:  "sum_by_namespace_rate_15m",
			query: `sum by (namespace) (rate(http_requests_total[15m]))`,
		},
		{
			name:  "increase_or_present_over_time",
			query: `sum(increase(http_requests_total[30m]) or 0 * present_over_time(http_requests_total[25m]))`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()

			st := teststorage.New(t)
			defer st.Close()
			a := st.Appender(ctx)
			for i := range numSeries {
				for ts := int64(0); ts <= 1800; ts += 30 {
					_, err := a.Append(0, labels.FromStrings(
						labels.MetricName, "http_requests_total",
						"pod", strconv.Itoa(i),
						"namespace", "production",
					), ts*1000, float64(ts*int64(i+1)))
					require.NoError(t, err)
				}
			}
			require.NoError(t, a.Commit())

			// With maxSamples limit — should succeed due to per-series release
			ng := engine.New(engine.Opts{
				Timeout:    1 * time.Hour,
				MaxSamples: maxSamples,
			})
			q, err := ng.NewInstantQuery(ctx, st, nil, tc.query, queryTime)
			require.NoError(t, err)
			res := q.Exec(ctx)
			require.NoError(t, res.Err, "query should succeed with per-series ring buffer reset: %s", tc.query)
		})
	}
}

// failingSeriesSet returns the first series of a set, then an error.
type failingSeriesSet struct {
	storage.SeriesSet
	read int
}

func (s *failingSeriesSet) Next() bool {
	if s.read == 1 {
		return false
	}
	s.read++
	return s.SeriesSet.Next()
}

func (s *failingSeriesSet) Err() error { return errors.New("read failed") }

// TestTotalSeriesOnReadError checks that, like Prometheus, the series read
// before a storage error count in TotalSeries.
func TestTotalSeriesOnReadError(t *testing.T) {
	t.Parallel()
	load := `load 30s
	    m{p="1"} 1+1x10
	    m{p="2"} 1+1x10
	    m{p="3"} 1+1x10`
	st := teststorage.LoadedStorage(t, load)
	defer st.Close()
	queryable := storage.QueryableFunc(func(mint, maxt int64) (storage.Querier, error) {
		q, err := st.Querier(mint, maxt)
		if err != nil {
			return nil, err
		}
		return &failingQuerier{Querier: q}, nil
	})

	opts := engine.Opts{Timeout: time.Hour, MaxSamples: 1e10}
	newOpts := opts
	newOpts.EnableAnalysis = true
	for _, query := range []string{`m`, `sum_over_time(m[1m])`} {
		t.Run(query, func(t *testing.T) {
			ctx := context.Background()
			oldQ, err := promql.NewEngine(prometheusEngineOpts(opts)).NewInstantQuery(ctx, queryable, nil, query, time.Unix(60, 0))
			testutil.Ok(t, err)
			defer oldQ.Close()
			testutil.NotOk(t, oldQ.Exec(ctx).Err)

			newQ, err := engine.New(newOpts).NewInstantQuery(ctx, queryable, nil, query, time.Unix(60, 0))
			testutil.Ok(t, err)
			defer newQ.Close()
			testutil.NotOk(t, newQ.Exec(ctx).Err)

			testutil.Equals(t, int64(1), oldQ.Stats().Samples.TotalSeries)
			testutil.Equals(t, oldQ.Stats().Samples.TotalSeries, newQ.Stats().Samples.TotalSeries)
		})
	}

	// Prometheus reads the selectors one after the other and stops at the
	// first error, while this engine reads them concurrently, so the totals
	// can differ. Both sides must still be done reading when Exec returns.
	t.Run("m + m", func(t *testing.T) {
		ctx := context.Background()
		newQ, err := engine.New(newOpts).NewInstantQuery(ctx, queryable, nil, `m + m`, time.Unix(60, 0))
		testutil.Ok(t, err)
		defer newQ.Close()
		testutil.NotOk(t, newQ.Exec(ctx).Err)
		testutil.Assert(t, newQ.Stats().Samples.TotalSeries >= 1)
	})
}

// TestBinaryOperandErrorCancelsOtherOperand checks that when an operand of a
// binary operator fails to read, the query fails at once, without waiting for
// the other operand.
func TestBinaryOperandErrorCancelsOtherOperand(t *testing.T) {
	t.Parallel()
	readErr := errors.New("read failed")
	queryable := storage.QueryableFunc(func(mint, maxt int64) (storage.Querier, error) {
		return &blockingQuerier{err: readErr}, nil
	})
	for _, query := range []string{`blocking + failing`, `failing + blocking`} {
		t.Run(query, func(t *testing.T) {
			ctx := context.Background()
			q, err := engine.New(engine.Opts{Timeout: time.Hour, MaxSamples: 1e10}).NewInstantQuery(ctx, queryable, nil, query, time.Unix(0, 0))
			testutil.Ok(t, err)
			defer q.Close()
			done := make(chan error, 1)
			go func() { done <- q.Exec(ctx).Err }()
			select {
			case err := <-done:
				testutil.NotOk(t, err)
				testutil.Assert(t, errors.Is(err, readErr), "unexpected error: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("the query waits for the blocking operand")
			}
		})
	}
}

// blockingQuerier fails to select failing, and selects blocking until its
// context is done.
type blockingQuerier struct {
	storage.MockQuerier
	err error
}

func (q *blockingQuerier) Select(ctx context.Context, _ bool, _ *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	for _, m := range matchers {
		if m.Name == labels.MetricName && m.Matches("failing") {
			return storage.ErrSeriesSet(q.err)
		}
	}
	<-ctx.Done()
	return storage.ErrSeriesSet(ctx.Err())
}

// failingQuerier selects failingSeriesSet.
type failingQuerier struct {
	storage.Querier
}

func (q *failingQuerier) Select(ctx context.Context, sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	return &failingSeriesSet{SeriesSet: q.Querier.Select(ctx, sortSeries, hints, matchers...)}
}
