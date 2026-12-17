// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package engine_test

import (
	"testing"
	"time"

	"github.com/thanos-io/promql-engine/engine"
	"github.com/thanos-io/promql-engine/internal/teststorage"

	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
)

func TestStartTimestampsWithTSDB(t *testing.T) {
	e := engine.New(engine.Opts{
		EnableStartTimestamps: true, EnableExperimentalFunctions: true,
		Timeout: time.Minute, MaxSamples: 1000,
	})
	// Both counters rise across a reset at 10s. The ordinary range query
	// exercises overlapping windows and histogram stats decoding.
	promqltest.RunTestWithStorage(t, `
load 10s
    float_total@st  _ -9s -10s -20s
    float_total     _ 5 7 8
    hist_total@st   _ -9s -10s -20s
    hist_total      _ {{schema:0 sum:5 count:5 buckets:[5]}} {{schema:0 sum:7 count:7 buckets:[7]}} {{schema:0 sum:8 count:8 buckets:[8]}}

eval range from 20s to 30s step 10s histogram_count(increase(hist_total[12s]))
    {} 8.4 1.2

eval instant at 20s max_over_time(increase(float_total[12s])[1s:10s])
    {} 8.4

# Subquery output does not carry the input samples' starts.
eval instant at 20s increase(float_total[12s:10s])
    {} 2.4

# These extended paths deliberately ignore start timestamps.
eval instant at 20s increase(float_total[12s] smoothed)
    {} 2

eval instant at 20s resets(float_total[12s] anchored)
    {} 0
`, e, func(t testing.TB) storage.Storage {
		return teststorage.New(t, func(opts *tsdb.Options) {
			opts.EnableSTStorage = true
			opts.FloatChunkEncoding = chunkenc.EncXOR2
			opts.EnableHistogramSTEncoding = true
		})
	})
}
