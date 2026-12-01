// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package ringbuffer

import (
	"math"
	"sort"

	"github.com/thanos-io/promql-engine/compute"
	"github.com/thanos-io/promql-engine/execution/parse"
	"github.com/thanos-io/promql-engine/warnings"

	"github.com/efficientgo/core/errors"
	"github.com/prometheus/prometheus/model/histogram"
)

type SamplesBuffer GenericRingBuffer

type FunctionArgs struct {
	Samples     []Sample
	StepTime    int64
	SelectRange int64
	Offset      int64
	// MetricAppearedTs is the earliest sample timestamp observed for an
	// extended range function. xincrease uses it to limit initial-zero injection.
	MetricAppearedTs int64

	// quantile_over_time and predict_linear use one, so we only use one here.
	ScalarPoint  float64
	ScalarPoint2 float64 // only for double_exponential_smoothing (trend factor)

	// Anchored/Smoothed modifiers for extended range selectors.
	// See https://github.com/prometheus/proposals/blob/main/proposals/0052-extended-range-selectors-semantics.md
	Anchored bool
	Smoothed bool
	// MixedWindow reports that the extended window of an anchored or smoothed
	// selector holds both floats and native histograms, including samples
	// that were not retained in Samples.
	MixedWindow bool
}

type FunctionCall func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error)

func instantValue(samples []Sample, isRate bool) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
	var (
		ss   = make([]Sample, 0, 2)
		warn warnings.Warnings
	)

	if len(samples) < 2 {
		return 0, nil, false, 0, nil
	}

	for i := range samples {
		if samples[i].V.H != nil {
			continue
		}
		if len(ss) == 2 {
			ss[0] = ss[1]
			ss[1] = samples[i]
			continue
		}
		ss = append(ss, samples[i])
	}

	histSeen := 0
	for i := len(samples) - 1; i >= 0 && histSeen < 2; i-- {
		if samples[i].V.H == nil {
			continue
		}
		s := samples[i]
		switch {
		case len(ss) == 0:
			ss = append(ss, s)
		case len(ss) == 1:
			if s.T < ss[0].T {
				ss = append([]Sample{s}, ss...)
			} else {
				ss = append(ss, s)
			}
		case s.T < ss[0].T:
			// s is older than 1st, so discard it.
		case s.T > ss[1].T:
			// s is newest, so add it as 2nd and make the old 2nd the new 1st.
			ss[0] = ss[1]
			ss[1] = s
		default:
			// In all other cases, we just make s the new 1st.
			// This establishes a correct order, even in the (irregular)
			// case of equal timestamps.
			ss[0] = s
		}

		histSeen++
	}

	sampledInterval := ss[1].T - ss[0].T
	if sampledInterval == 0 {
		// Avoid dividing by 0.
		return 0, nil, false, 0, nil
	}

	resultSample := ss[1]
	switch {
	case ss[1].V.H == nil && ss[0].V.H == nil:
		if !isRate || !floatCounterReset(ss[0], ss[1]) {
			// Gauge, or counter without reset, or counter with NaN value.
			resultSample.V.F = ss[1].V.F - ss[0].V.F
		}

		// In case of a counter reset, we leave resultSample at
		// its current value, which is already ss[1].
	case ss[1].V.H != nil && ss[0].V.H != nil:
		resultSample.V.H = ss[1].V.H.Copy()
		// irate should only be applied to counters.
		if isRate && (ss[1].V.H.CounterResetHint == histogram.GaugeType || ss[0].V.H.CounterResetHint == histogram.GaugeType) {
			warn |= warnings.WarnNotCounter
		}
		// idelta should only be applied to gauges.
		if !isRate && (ss[1].V.H.CounterResetHint != histogram.GaugeType || ss[0].V.H.CounterResetHint != histogram.GaugeType) {
			warn |= warnings.WarnNotGauge
		}

		if !isRate || !histogramCounterReset(ss[0], ss[1]) {
			_, _, nhcbBoundsReconciled, err := resultSample.V.H.Sub(ss[0].V.H)
			if err != nil {
				// Convert incompatible schema error to warning
				if errors.Is(err, histogram.ErrHistogramsIncompatibleSchema) {
					warn |= warnings.WarnMixedExponentialCustomBuckets
					return 0, nil, false, warn, nil
				}
				return 0, nil, false, warn, err
			}
			if nhcbBoundsReconciled {
				warn |= warnings.WarnNHCBBoundsReconciled
			}
		}

		resultSample.V.H.CounterResetHint = histogram.GaugeType
		resultSample.V.H.Compact(0)
	default:
		// Mix of a float and a histogram.
		return 0, nil, false, warnings.WarnMixedFloatsHistograms, nil
	}

	if isRate {
		// Convert to per-second.
		if resultSample.V.H == nil {
			resultSample.V.F /= float64(sampledInterval) / 1000
		} else {
			resultSample.V.H.Div(float64(sampledInterval) / 1000)
		}
	}

	return resultSample.V.F, resultSample.V.H, true, warn, nil
}

var rangeVectorFuncs = map[string]FunctionCall{
	"sum_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		return sumOverTime(f.Samples)
	},
	"avg_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		return avgOverTime(f.Samples)
	},
	"mad_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		val, ok, warn := madOverTime(f.Samples)
		return val, nil, ok, warn, nil
	},
	"max_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		v, _, ok, warn := maxOverTime(f.Samples)
		return v, nil, ok, warn, nil
	},
	"min_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		v, _, ok, warn := minOverTime(f.Samples)
		return v, nil, ok, warn, nil
	},
	"ts_of_max_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		_, t, ok, warn := maxOverTime(f.Samples)
		return float64(t) / 1000, nil, ok, warn, nil
	},
	"ts_of_min_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		_, t, ok, warn := minOverTime(f.Samples)
		return float64(t) / 1000, nil, ok, warn, nil
	},
	"ts_of_last_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}

		var t int64
		for _, s := range f.Samples {
			t = max(t, s.T)
		}
		return float64(t) / 1000, nil, true, 0, nil
	},
	"ts_of_first_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}

		t := f.Samples[0].T
		for _, s := range f.Samples[1:] {
			t = min(t, s.T)
		}
		return float64(t) / 1000, nil, true, 0, nil
	},
	"stddev_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		v, ok, warn := stddevOverTime(f.Samples)
		return v, nil, ok, warn, nil
	},
	"stdvar_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		v, ok, warn := stdvarOverTime(f.Samples)
		return v, nil, ok, warn, nil
	},
	"count_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		return countOverTime(f.Samples), nil, true, 0, nil
	},
	"last_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}

		var fi, hi int = -1, -1
		for i, s := range f.Samples {
			if s.V.H != nil {
				hi = i
				continue
			}
			fi = i
		}

		if hi == -1 {
			return f.Samples[len(f.Samples)-1].V.F, nil, true, 0, nil
		}
		if fi == -1 {
			return 0, f.Samples[hi].V.H.Copy(), true, 0, nil
		}

		if f.Samples[hi].T > f.Samples[fi].T {
			return 0, f.Samples[hi].V.H.Copy(), true, 0, nil
		}
		return f.Samples[fi].V.F, nil, true, 0, nil
	},
	"first_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}

		var fi, hi int = -1, -1
		var ft, ht int64 = math.MaxInt64, math.MaxInt64
		for i, s := range f.Samples {
			if s.V.H != nil {
				if s.T < ht {
					ht = s.T
					hi = i
				}
			} else {
				if s.T < ft {
					ft = s.T
					fi = i
				}
			}
		}

		if hi == -1 {
			return f.Samples[fi].V.F, nil, true, 0, nil
		}
		if fi == -1 {
			return 0, f.Samples[hi].V.H.Copy(), true, 0, nil
		}

		if ht < ft {
			return 0, f.Samples[hi].V.H.Copy(), true, 0, nil
		}
		return f.Samples[fi].V.F, nil, true, 0, nil
	},
	"present_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		return 1., nil, true, 0, nil
	},
	"quantile_over_time": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		floats := make([]float64, 0, len(f.Samples))

		var warn warnings.Warnings
		for _, sample := range f.Samples {
			if sample.V.H != nil {
				if len(floats) > 0 {
					warn |= warnings.WarnHistogramIgnoredInMixedRange
				}
				continue
			}
			floats = append(floats, sample.V.F)
		}

		if len(floats) == 0 {
			return 0, nil, false, warn, nil
		}
		return compute.Quantile(f.ScalarPoint, floats), nil, true, warn, nil
	},
	"changes": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		start, ok := pickFirstSampleIndex(f)
		if !ok {
			return 0., nil, false, 0, nil
		}
		return changes(f.Samples[start:]), nil, true, 0, nil
	},
	"resets": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		start, ok := pickFirstSampleIndex(f)
		if !ok {
			return 0., nil, false, 0, nil
		}
		return resets(f.Samples[start:]), nil, true, 0, nil
	},
	"deriv": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) < 2 {
			return 0., nil, false, 0, nil
		}
		v, ok, warn := deriv(f.Samples)
		return v, nil, ok, warn, nil
	},
	"irate": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		v, fh, ok, warn, err := instantValue(f.Samples, true)
		if err != nil {
			return 0., nil, false, warn, err
		}
		if !ok {
			return 0., nil, false, warn, nil
		}
		return v, fh, true, warn, nil
	},
	"idelta": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		v, fh, ok, warn, err := instantValue(f.Samples, false)
		if err != nil {
			return 0., nil, false, warn, err
		}
		if !ok {
			return 0., nil, false, warn, nil
		}
		return v, fh, true, warn, nil
	},
	"rate": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if f.Anchored || f.Smoothed {
			return extendedRangeRate(f, true, true)
		}
		return extrapolatedRate(f.Samples, len(f.Samples), true, true, f.StepTime, f.SelectRange, f.Offset)
	},
	"delta": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if f.Anchored || f.Smoothed {
			return extendedRangeRate(f, false, false)
		}
		if len(f.Samples) < 2 {
			return 0., nil, false, 0, nil
		}
		return extrapolatedRate(f.Samples, len(f.Samples), false, false, f.StepTime, f.SelectRange, f.Offset)
	},
	"increase": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if f.Anchored || f.Smoothed {
			return extendedRangeRate(f, true, false)
		}
		return extrapolatedRate(f.Samples, len(f.Samples), true, false, f.StepTime, f.SelectRange, f.Offset)
	},
	"xrate": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		if f.MetricAppearedTs == math.MinInt64 {
			panic("BUG: we got some Samples but metric still hasn't appeared")
		}
		return extendedRate(f.Samples, true, true, f.StepTime, f.SelectRange, f.Offset, f.MetricAppearedTs)
	},
	"xdelta": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		if f.MetricAppearedTs == math.MinInt64 {
			panic("BUG: we got some Samples but metric still hasn't appeared")
		}
		return extendedRate(f.Samples, false, false, f.StepTime, f.SelectRange, f.Offset, f.MetricAppearedTs)
	},
	"xincrease": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		if len(f.Samples) == 0 {
			return 0., nil, false, 0, nil
		}
		if f.MetricAppearedTs == math.MinInt64 {
			panic("BUG: we got some Samples but metric still hasn't appeared")
		}
		return extendedRate(f.Samples, true, false, f.StepTime, f.SelectRange, f.Offset, f.MetricAppearedTs)
	},
	"predict_linear": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		v, ok, warn := predictLinear(f.Samples, f.ScalarPoint, f.StepTime)
		return v, nil, ok, warn, nil
	},
	"double_exponential_smoothing": func(f FunctionArgs) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
		floats, numHistograms := filterFloatOnlySamples(f.Samples)
		var warn warnings.Warnings
		if numHistograms > 0 && len(floats) > 0 {
			warn |= warnings.WarnHistogramIgnoredInMixedRange
		}

		if len(floats) < 2 {
			return 0, nil, false, warn, nil
		}

		sf := f.ScalarPoint  // smoothing factor or alpha
		tf := f.ScalarPoint2 // trend factor argument or beta

		v, ok := doubleExponentialSmoothing(floats, sf, tf)
		return v, nil, ok, warn, nil
	},
}

func NewRangeVectorFunc(name string) (FunctionCall, error) {
	call, ok := rangeVectorFuncs[name]
	if !ok {
		return nil, parse.UnknownFunctionError(name)
	}
	return call, nil
}

// extrapolatedRate is a utility function for rate/increase/delta.
// It calculates the rate (allowing for counter resets if isCounter is true),
// extrapolates if the first/last sample is close to the boundary, and returns
// the result as either per-second (if isRate is true) or overall.
func extrapolatedRate(samples []Sample, numSamples int, isCounter, isRate bool, stepTime int64, selectRange int64, offset int64) (f float64, h *histogram.FloatHistogram, ok bool, warn warnings.Warnings, err error) {
	var (
		rangeStart      = stepTime - (selectRange + offset)
		rangeEnd        = stepTime - offset
		resultValue     float64
		resultHistogram *histogram.FloatHistogram
	)

	if len(samples) == 0 {
		return 0, nil, false, 0, nil
	}
	first := samples[0]
	st := first.V.ST
	hasBaseline := isCounter && st != 0 && rangeStart < st && st < first.T
	if numSamples < 2 && !hasBaseline {
		return 0, nil, false, 0, nil
	}

	var fd, hd bool
	for _, s := range samples {
		hd = hd || s.V.H != nil
		fd = fd || s.V.H == nil
	}
	if fd && hd {
		return 0, nil, false, warnings.WarnMixedFloatsHistograms, nil
	}

	if hd {
		if numSamples == 1 {
			// An in-window start makes a single histogram sufficient.
			resultHistogram = first.V.H.Copy()
			resultHistogram.CounterResetHint = histogram.GaugeType
			resultHistogram.Compact(0)
		} else {
			resultHistogram, warn, err = histogramRate(samples, isCounter, true)
			if err != nil || resultHistogram == nil {
				return 0, nil, false, warn, err
			}
		}
	} else {
		resultValue = samples[len(samples)-1].V.F - samples[0].V.F
		if isCounter {
			for i, sample := range samples[1:] {
				prev := samples[i]
				if floatCounterReset(prev, sample) {
					resultValue += prev.V.F
				}
			}
		}
	}

	// Duration between first/last Samples and boundary of range.
	durationToStart := float64(samples[0].T-rangeStart) / 1000
	durationToEnd := float64(rangeEnd-samples[len(samples)-1].T) / 1000

	sampledInterval := float64(samples[len(samples)-1].T-samples[0].T) / 1000
	var averageDurationBetweenSamples float64
	if numSamples > 1 {
		averageDurationBetweenSamples = sampledInterval / float64(numSamples-1)
	}

	// If samples are close enough to the (lower or upper) boundary of the
	// range, we extrapolate the rate all the way to the boundary in
	// question. "Close enough" is defined as "up to 10% more than the
	// average duration between samples within the range", see
	// extrapolationThreshold below. Essentially, we are assuming a more or
	// less regular spacing between samples, and if we don't see a sample
	// where we would expect one, we assume the series does not cover the
	// whole range, but starts and/or ends within the range. We still
	// extrapolate the rate in this case, but not all the way to the
	// boundary, but only by half of the average duration between samples
	// (which is our guess for where the series actually starts or ends).

	extrapolationThreshold := averageDurationBetweenSamples * 1.1

	if hasBaseline {
		// Use the known start instead of extrapolating before the first sample.
		durationToStart = 0
		sampledInterval = float64(samples[len(samples)-1].T-st) / 1000
		if !hd {
			resultValue += first.V.F
		} else if numSamples > 1 {
			if _, _, reconciled, err := resultHistogram.Add(first.V.H); err != nil {
				return 0, nil, false, warn | histogramErrorWarning(err), nil
			} else if reconciled {
				warn |= warnings.WarnNHCBBoundsReconciledAdd
			}
		}
	} else if durationToStart >= extrapolationThreshold {
		durationToStart = averageDurationBetweenSamples / 2
	}
	if isCounter && !hasBaseline {
		// Counters cannot be negative. If we have any slope at
		// all (i.e. resultValue went up), we can extrapolate
		// the zero point of the counter. If the duration to the
		// zero point is shorter than the durationToStart, we
		// take the zero point as the start of the series,
		// thereby avoiding extrapolation to negative counter
		// values.
		durationToZero := durationToStart

		if resultValue > 0 &&
			len(samples) > 0 &&
			samples[0].V.F >= 0 {
			durationToZero = sampledInterval * (samples[0].V.F / resultValue)
		} else if resultHistogram != nil &&
			resultHistogram.Count > 0 &&
			len(samples) > 0 &&
			samples[0].V.H.Count >= 0 {
			durationToZero = sampledInterval * (samples[0].V.H.Count / resultHistogram.Count)
		}
		if durationToZero < durationToStart {
			durationToStart = durationToZero
		}
	}

	if durationToEnd >= extrapolationThreshold {
		durationToEnd = averageDurationBetweenSamples / 2
	}

	factor := (sampledInterval + durationToStart + durationToEnd) / sampledInterval
	if isRate {
		factor /= float64(selectRange) / 1000
	}
	if resultHistogram == nil {
		resultValue *= factor
	} else {
		resultHistogram.Mul(factor)
	}

	return resultValue, resultHistogram, true, warn, nil
}

// extendedRate is a utility function for xrate/xincrease/xdelta.
// It calculates the rate (allowing for counter resets if isCounter is true),
// taking into account the last sample before the range start, and returns
// the result as either per-second (if isRate is true) or overall.
func extendedRate(samples []Sample, isCounter, isRate bool, stepTime int64, selectRange int64, offset int64, metricAppearedTs int64) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
	var (
		rangeStart  = stepTime - (selectRange + offset)
		rangeEnd    = stepTime - offset
		resultValue float64
	)

	// A range mixing float and histogram samples has no meaningful extended
	// rate, so bail out early for parity with extrapolatedRate. Without this
	// guard a float-first range would fall into the float branch below and read
	// .V.F (== 0) from the histogram samples, emitting a bogus zero float with
	// no warning and inconsistently with rate/increase/delta on identical input.
	var fd, hd bool
	for _, s := range samples {
		hd = hd || s.V.H != nil
		fd = fd || s.V.H == nil
	}
	if fd && hd {
		return 0, nil, false, warnings.WarnMixedFloatsHistograms, nil
	}

	// Of the extended functions only xincrease is a non-rate counter; xrate and
	// xdelta take the windowing and adjust-to-range branches.
	isXIncrease := isCounter && !isRate

	if samples[0].V.H != nil {
		// This effectively injects a "zero" histogram for xincrease if all the
		// samples in the range are identical (e.g. a single sample). Only do it
		// for some time after the metric appears the first time, mirroring the
		// float path below.
		if isXIncrease && sameHistogramValues(samples) {
			until := selectRange + metricAppearedTs
			// Make sure we are not at the end of the range.
			if stepTime-offset <= until {
				var warn warnings.Warnings
				// sameHistogramValues uses FloatHistogram.Equals, which ignores
				// CounterResetHint, so equal-valued samples may still carry
				// different hints. Scan every sample the way histogramRate would,
				// otherwise a trailing GaugeType sample silently drops the warning.
				for i := range samples {
					if samples[i].V.H != nil && samples[i].V.H.CounterResetHint == histogram.GaugeType {
						warn |= warnings.WarnNotCounter
						break
					}
				}
				h := samples[0].V.H.Copy()
				h.CounterResetHint = histogram.GaugeType
				return 0, h.Compact(0), true, warn, nil
			}
		}

		if len(samples) < 2 {
			// A rate/delta over a single histogram is undefined: unlike the
			// float path (which emits 0), there is no meaningful zero-shaped
			// histogram to return, so emit no sample. This matches Prometheus'
			// histogramRate, which returns nil for fewer than two points. Note
			// single-sample xincrease is already handled by the zero injection
			// above; only xrate/xdelta and post-window xincrease reach here.
			return 0, nil, false, 0, nil
		}

		sampledInterval := float64(samples[len(samples)-1].T - samples[0].T)
		if sampledInterval <= 0 {
			return 0, nil, false, 0, nil
		}
		averageDurationBetweenSamples := sampledInterval / float64(len(samples)-1)

		firstPoint := 0
		if !isXIncrease {
			// If the point before the range is too far from rangeStart, drop it.
			if float64(rangeStart-samples[0].T) > averageDurationBetweenSamples {
				if len(samples) < 3 {
					return 0, nil, false, 0, nil
				}
				firstPoint = 1
				sampledInterval = float64(samples[len(samples)-1].T - samples[firstPoint].T)
				if sampledInterval <= 0 {
					return 0, nil, false, 0, nil
				}
				averageDurationBetweenSamples = sampledInterval / float64(len(samples)-1-firstPoint)
			}
		}

		resultHistogram, warn, err := histogramRate(samples[firstPoint:], isCounter, isRate)
		if err != nil {
			return 0, nil, false, warn, err
		}
		if resultHistogram == nil {
			// histogramRate returns nil for a single sample or a range that
			// mixes floats and histograms; emit no sample to avoid appending a
			// bogus zero float into an otherwise-histogram series.
			return 0, nil, false, warn, nil
		}

		// Scale the delta histogram using the same factor model as the float
		// path: an optional adjust-to-range factor for xrate/xdelta, then a
		// per-second division for xrate. Note we intentionally avoid the float
		// path's integer truncation of selectRange (see the isRate branch below).
		factor := 1.0
		if !isXIncrease {
			durationToEnd := float64(rangeEnd - samples[len(samples)-1].T)
			// If the points cover the whole range (i.e. they start just before
			// the range start and end just before the range end) adjust the
			// value from the sampled range to the requested range.
			if samples[firstPoint].T <= rangeStart && durationToEnd < averageDurationBetweenSamples {
				factor *= float64(selectRange) / sampledInterval
			}
		}
		if isRate {
			// Convert to per-second.
			factor /= float64(selectRange) / 1000
		}
		resultHistogram.Mul(factor)

		return 0, resultHistogram, true, warn, nil
	}

	sameVals := true
	for i := range samples {
		if i > 0 && samples[i-1].V.F != samples[i].V.F {
			sameVals = false
			break
		}
	}

	// This effectively injects a "zero" series for xincrease if we only have one sample.
	// Only do it for some time when the metric appears the first time.
	until := selectRange + metricAppearedTs
	if isXIncrease && sameVals {
		// Make sure we are not at the end of the range.
		if stepTime-offset <= until {
			return samples[0].V.F, nil, true, 0, nil
		}
	}

	sampledInterval := float64(samples[len(samples)-1].T - samples[0].T)
	averageDurationBetweenSamples := sampledInterval / float64(len(samples)-1)

	firstPoint := 0
	if !isXIncrease {
		// If the point before the range is too far from rangeStart, drop it.
		if float64(rangeStart-samples[0].T) > averageDurationBetweenSamples {
			if len(samples) < 3 {
				return resultValue, nil, true, 0, nil
			}
			firstPoint = 1
			sampledInterval = float64(samples[len(samples)-1].T - samples[1].T)
			averageDurationBetweenSamples = sampledInterval / float64(len(samples)-2)
		}
	}

	var counterCorrection float64
	if isCounter {
		// Only xrate uses start timestamps, and only after baseline admission.
		counterCorrection = floatCounterResetCorrection(samples[firstPoint:], isRate)
	}
	resultValue = samples[len(samples)-1].V.F - samples[firstPoint].V.F + counterCorrection

	// Duration between last sample and boundary of range.
	durationToEnd := float64(rangeEnd - samples[len(samples)-1].T)
	// If the points cover the whole range (i.e. they start just before the
	// range start and end just before the range end) adjust the value from
	// the sampled range to the requested range.
	if !isXIncrease {
		if samples[firstPoint].T <= rangeStart && durationToEnd < averageDurationBetweenSamples {
			adjustToRange := float64(selectRange / 1000)
			resultValue = resultValue * (adjustToRange / (sampledInterval / 1000))
		}
	}

	if isRate {
		resultValue = resultValue / float64(selectRange/1000)
	}

	return resultValue, nil, true, 0, nil
}

// mixedFloatsHistograms reports whether samples contains both floats and
// histograms.
func mixedFloatsHistograms(samples []Sample) bool {
	var fd, hd bool
	for _, s := range samples {
		hd = hd || s.V.H != nil
		fd = fd || s.V.H == nil
		if fd && hd {
			return true
		}
	}
	return false
}

// sameHistogramValues reports whether every sample in the range is a histogram
// equal to the first one. It is the histogram analog of the float path's
// sameVals check and gates xincrease's "zero" injection for a newly-appeared
// series.
func sameHistogramValues(samples []Sample) bool {
	if len(samples) == 0 || samples[0].V.H == nil {
		return false
	}
	first := samples[0].V.H
	for _, sample := range samples[1:] {
		if sample.V.H == nil || !first.Equals(sample.V.H) {
			return false
		}
	}
	return true
}

// extendedRangeRate implements rate, increase and delta for the anchored and
// smoothed modifiers from Prometheus proposal 0052. It takes the values at the
// range boundaries, either by picking real samples (anchored) or by
// interpolating (smoothed), and corrects for counter resets in between.
//
// This mirrors extendedRate and extendedHistogramRate in
// prometheus/prometheus promql/functions.go.
func extendedRangeRate(f FunctionArgs, isCounter, isRate bool) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
	samples := f.Samples
	if len(samples) == 0 {
		return 0, nil, false, 0, nil
	}
	// Prometheus reads the whole extended window and refuses to compute a
	// rate over a mix of floats and histograms anywhere in it. MixedWindow
	// covers samples the buffer no longer holds; the scan covers callers that
	// do not set it.
	if f.MixedWindow || mixedFloatsHistograms(samples) {
		return 0, nil, false, warnings.WarnMixedFloatsHistograms, nil
	}

	var (
		lastSampleIndex = len(samples) - 1
		rangeEnd        = f.StepTime - f.Offset
		rangeStart      = rangeEnd - f.SelectRange
	)

	// The newest sample at or before the range start, or the first sample.
	firstSampleIndex := max(sort.Search(lastSampleIndex, func(i int) bool {
		return samples[i].T > rangeStart
	})-1, 0)
	// Smoothed selectors also use the first sample at or after the range end.
	if f.Smoothed {
		lastSampleIndex = sort.Search(lastSampleIndex, func(i int) bool {
			return samples[i].T >= rangeEnd
		})
	}

	if samples[lastSampleIndex].T <= rangeStart {
		return 0, nil, false, 0, nil
	}
	if f.Smoothed && samples[firstSampleIndex].T > rangeEnd {
		return 0, nil, false, 0, nil
	}

	if samples[firstSampleIndex].V.H != nil {
		h, warn := extendedHistogramRate(samples, firstSampleIndex, lastSampleIndex, rangeStart, rangeEnd, f.SelectRange, f.Smoothed, isCounter, isRate)
		return 0, h, h != nil, warn, nil
	}

	left := pickOrInterpolateLeft(samples, firstSampleIndex, rangeStart, f.Smoothed, isCounter)
	right := pickOrInterpolateRight(samples, lastSampleIndex, rangeEnd, f.Smoothed, isCounter)

	resultValue := right - left

	if isCounter {
		if f.Smoothed {
			// The boundary helpers already handle resets at interpolated edges.
			if samples[firstSampleIndex].T <= rangeStart {
				firstSampleIndex++
			}
			if samples[lastSampleIndex].T >= rangeEnd {
				lastSampleIndex--
			}
			resultValue += correctForCounterResets(left, right, samples[firstSampleIndex:lastSampleIndex+1])
		} else {
			// An anchor is a real sample. Compare its timestamp and start, not
			// the left edge of the requested range, with the next sample's start.
			resultValue += floatCounterResetCorrection(samples[firstSampleIndex:lastSampleIndex+1], true)
		}
	}
	if isRate {
		resultValue /= float64(f.SelectRange) / 1000
	}

	return resultValue, nil, true, 0, nil
}

// extendedHistogramRate is extendedRangeRate for native histograms. first and
// last are the indices of the boundary samples. It returns nil when no result
// can be computed.
func extendedHistogramRate(samples []Sample, first, last int, rangeStart, rangeEnd, selectRange int64, smoothed, isCounter, isRate bool) (*histogram.FloatHistogram, warnings.Warnings) {
	var warn warnings.Warnings

	usingCustomBuckets := samples[first].V.H.UsesCustomBuckets()
	for _, p := range samples[first : last+1] {
		if p.V.H.UsesCustomBuckets() != usingCustomBuckets {
			return nil, warn | warnings.WarnMixedExponentialCustomBuckets
		}
		if isCounter && p.V.H.CounterResetHint == histogram.GaugeType {
			warn |= warnings.WarnNotCounter
		}
	}

	left, w, err := pickOrInterpolateLeftHistogram(samples, first, rangeStart, smoothed, isCounter)
	warn |= w
	if err != nil {
		return nil, warn | histogramErrorWarning(err)
	}
	right, w, err := pickOrInterpolateRightHistogram(samples, last, rangeEnd, smoothed, isCounter)
	warn |= w
	if err != nil {
		return nil, warn | histogramErrorWarning(err)
	}

	if !isCounter && (left.CounterResetHint != histogram.GaugeType || right.CounterResetHint != histogram.GaugeType) {
		warn |= warnings.WarnNotGauge
	}

	// Copy right so that the counter reset correction still sees it unchanged.
	result := right.Copy()
	if _, _, reconciled, err := result.Sub(left); err != nil {
		return nil, warn | histogramErrorWarning(err)
	} else if reconciled {
		warn |= warnings.WarnNHCBBoundsReconciled
	}

	if isCounter {
		correction, w, ok := correctForCounterResetsHistogram(samples, first, last, left, right, rangeStart, smoothed)
		warn |= w
		if !ok {
			return nil, warn
		}
		if correction != nil {
			if _, _, reconciled, err := result.Add(correction); err != nil {
				return nil, warn | histogramErrorWarning(err)
			} else if reconciled {
				warn |= warnings.WarnNHCBBoundsReconciledAdd
			}
		}
	}
	if isRate {
		result.Div(float64(selectRange) / 1000)
	}

	result.CounterResetHint = histogram.GaugeType
	return result.Compact(0), warn
}

// histogramErrorWarning returns the warning Prometheus emits for an error from
// histogram arithmetic. Other errors drop the result without a warning.
func histogramErrorWarning(err error) warnings.Warnings {
	if errors.Is(err, histogram.ErrHistogramsIncompatibleSchema) {
		return warnings.WarnMixedExponentialCustomBuckets
	}
	return 0
}

// pickOrInterpolateLeft returns the value at the left boundary of the range.
// For smoothed selectors it interpolates between the samples around the range
// start; otherwise it returns the first sample's value.
func pickOrInterpolateLeft(samples []Sample, first int, rangeStart int64, smoothed, isCounter bool) float64 {
	if smoothed && samples[first].T < rangeStart && first+1 < len(samples) {
		return interpolateAt(samples[first], samples[first+1], rangeStart, isCounter)
	}
	return samples[first].V.F
}

// pickOrInterpolateRight returns the value at the right boundary of the range.
// For smoothed selectors it interpolates between the samples around the range
// end; otherwise it returns the last sample's value.
func pickOrInterpolateRight(samples []Sample, last int, rangeEnd int64, smoothed, isCounter bool) float64 {
	if smoothed && last > 0 && samples[last].T > rangeEnd {
		return interpolateAt(samples[last-1], samples[last], rangeEnd, isCounter)
	}
	return samples[last].V.F
}

// pickOrInterpolateLeftHistogram is pickOrInterpolateLeft for histograms. It
// always returns a copy.
func pickOrInterpolateLeftHistogram(samples []Sample, first int, rangeStart int64, smoothed, isCounter bool) (*histogram.FloatHistogram, warnings.Warnings, error) {
	if smoothed && samples[first].T < rangeStart && first+1 < len(samples) {
		return InterpolateHistograms(samples[first].V.H, samples[first].T, samples[first+1].V.H, samples[first+1].T, rangeStart, isCounter)
	}
	return samples[first].V.H.Copy(), 0, nil
}

// pickOrInterpolateRightHistogram is pickOrInterpolateRight for histograms. It
// always returns a copy.
func pickOrInterpolateRightHistogram(samples []Sample, last int, rangeEnd int64, smoothed, isCounter bool) (*histogram.FloatHistogram, warnings.Warnings, error) {
	if smoothed && last > 0 && samples[last].T > rangeEnd {
		return InterpolateHistograms(samples[last-1].V.H, samples[last-1].T, samples[last].V.H, samples[last].T, rangeEnd, isCounter)
	}
	return samples[last].V.H.Copy(), 0, nil
}

// interpolateAt performs linear interpolation between two samples at the given timestamp.
// If isCounter is true and there is a counter reset (y2 < y1), it models the
// counter as starting from 0 post-reset by setting y1 to 0.
//
// This matches Prometheus' interpolate function in promql/functions.go from
// v0.310.0 onwards. Earlier versions, including v0.308.0, instead add y1 to y2
// on the right edge, which counts the pre-reset value as increase.
func interpolateAt(left, right Sample, timestamp int64, isCounter bool) float64 {
	y1 := left.V.F
	y2 := right.V.F
	if isCounter && y2 < y1 {
		y1 = 0
	}
	return y1 + (y2-y1)*float64(timestamp-left.T)/float64(right.T-left.T)
}

// InterpolateHistograms linearly interpolates between h1 at t1 and h2 at t2 at
// time t and returns a new histogram. If isCounter is true and there is a
// counter reset, the counter is modeled as starting from zero after it. It
// mirrors interpolateHistograms in Prometheus' promql/functions.go.
func InterpolateHistograms(h1 *histogram.FloatHistogram, t1 int64, h2 *histogram.FloatHistogram, t2, t int64, isCounter bool) (*histogram.FloatHistogram, warnings.Warnings, error) {
	if t == t1 {
		return h1.Copy(), 0, nil
	}
	if t == t2 {
		return h2.Copy(), 0, nil
	}
	fraction := float64(t-t1) / float64(t2-t1)

	// DetectReset reports a change between exponential and custom buckets as
	// a reset, so reject it before the reset check.
	if h1.UsesCustomBuckets() != h2.UsesCustomBuckets() {
		return nil, 0, histogram.ErrHistogramsIncompatibleSchema
	}
	if isCounter && h2.DetectReset(h1) {
		return h2.Copy().Mul(fraction), 0, nil
	}

	// Result = h1 + (h2 - h1) * fraction.
	var warn warnings.Warnings
	result := h2.Copy()
	_, _, reconciled, err := result.Sub(h1)
	if err != nil {
		return nil, warn, err
	}
	if reconciled {
		warn |= warnings.WarnNHCBBoundsReconciled
	}
	result.Mul(fraction)
	_, _, reconciled, err = result.Add(h1)
	if err != nil {
		return nil, warn, err
	}
	if reconciled {
		warn |= warnings.WarnNHCBBoundsReconciledAdd
	}
	return result, warn, nil
}

// correctForCounterResets calculates the correction for counter resets across
// interior samples and the right boundary value. This matches Prometheus'
// correctForCounterResets in promql/functions.go.
func correctForCounterResets(left, right float64, points []Sample) float64 {
	var correction float64
	prev := left
	for _, p := range points {
		if p.V.F < prev {
			correction += prev
		}
		prev = p.V.F
	}
	if right < prev {
		correction += prev
	}
	return correction
}

// correctForCounterResetsHistogram is correctForCounterResets for histograms
// between the boundary samples first and last, whose boundary values are left
// and right. It returns the accumulated correction (nil if there is none) and
// false if combining histograms failed. It mirrors the function of the same
// name in Prometheus' promql/functions.go.
func correctForCounterResetsHistogram(samples []Sample, first, last int, left, right *histogram.FloatHistogram, rangeStart int64, smoothed bool) (*histogram.FloatHistogram, warnings.Warnings, bool) {
	// samples[first] is represented by left, so the loop starts one beyond.
	from := first + 1
	prev := left
	if smoothed && samples[first].T < rangeStart && from < len(samples) && samples[from].V.H.DetectReset(samples[first].V.H) {
		// The left interpolation spanned the reset between samples[first] and
		// samples[first+1]. It is already accounted for, so compare the next
		// sample against samples[first+1] instead.
		prev = samples[from].V.H
		from++
	}
	// samples[last] is excluded: right is either a copy of it or an
	// interpolation that inherits its counter reset hint, so it would detect a
	// reset against itself. The final check against right covers it.
	to := last - 1
	if from > to+1 {
		return nil, 0, true
	}

	var (
		correction *histogram.FloatHistogram
		warn       warnings.Warnings
	)
	addCorrection := func(h *histogram.FloatHistogram) bool {
		if correction == nil {
			correction = h.Copy()
			return true
		}
		_, _, reconciled, err := correction.Add(h)
		if err != nil {
			warn |= histogramErrorWarning(err)
			return false
		}
		if reconciled {
			warn |= warnings.WarnNHCBBoundsReconciledAdd
		}
		return true
	}

	// Only anchored boundaries are real samples with meaningful start timestamps.
	for i, p := range samples[from : to+1] {
		if (!smoothed && startTimestampReset(samples[from+i-1], p)) || p.V.H.DetectReset(prev) {
			if !addCorrection(prev) {
				return nil, warn, false
			}
		}
		prev = p.V.H
	}
	if (!smoothed && startTimestampReset(samples[last-1], samples[last])) || right.DetectReset(prev) {
		if !addCorrection(prev) {
			return nil, warn, false
		}
	}
	return correction, warn, true
}

// histogramRate is a helper function for extrapolatedRate. It requires
// points[0] to be a histogram. It returns nil if any other Point in points is
// not a histogram.
func histogramRate(points []Sample, isCounter, useStartTimestamps bool) (*histogram.FloatHistogram, warnings.Warnings, error) {
	// Calculating a rate on a single sample is not defined.
	if len(points) < 2 {
		return nil, 0, nil
	}
	var (
		prev               = points[0].V.H
		usingCustomBuckets = prev.UsesCustomBuckets()
		last               = points[len(points)-1].V.H
		warn               warnings.Warnings
	)
	if last == nil {
		return nil, warnings.WarnMixedFloatsHistograms, nil // Range contains a mix of histograms and floats.
	}

	// We check for gauge type histograms in the loop below, but the loop
	// below does not run on the first and last point, so check the first
	// and last point now.
	if isCounter && (prev.CounterResetHint == histogram.GaugeType || last.CounterResetHint == histogram.GaugeType) {
		warn |= warnings.WarnNotCounter
	}

	// Null out the 1st sample if there is a counter reset between the 1st
	// and 2nd. In this case, we want to ignore any incompatibility in the
	// bucket layout of the 1st sample because we do not need to look at it.
	if isCounter && len(points) > 1 {
		second := points[1].V.H
		if second != nil && ((useStartTimestamps && startTimestampReset(points[0], points[1])) || second.DetectReset(prev)) {
			prev = &histogram.FloatHistogram{}
			prev.Schema = second.Schema
			prev.CustomValues = second.CustomValues
			usingCustomBuckets = second.UsesCustomBuckets()
		}
	}

	if last.UsesCustomBuckets() != usingCustomBuckets {
		return nil, warnings.WarnMixedExponentialCustomBuckets, nil
	}

	minSchema := min(last.Schema, prev.Schema)

	if last.UsesCustomBuckets() != usingCustomBuckets {
		return nil, warnings.WarnMixedExponentialCustomBuckets, nil
	}

	// https://github.com/prometheus/prometheus/blob/ccea61c7bf1e6bce2196ba8189a209945a204c5b/promql/functions.go#L183
	// First iteration to find out two things:
	// - What's the smallest relevant schema?
	// - Are all data points histograms?
	//   []FloatPoint and a []HistogramPoint separately.
	for _, currPoint := range points[1 : len(points)-1] {
		curr := currPoint.V.H
		if curr == nil {
			return nil, warn | warnings.WarnMixedFloatsHistograms, nil // Range contains a mix of histograms and floats.
		}
		if !isCounter {
			continue
		}
		if curr.CounterResetHint == histogram.GaugeType {
			warn |= warnings.WarnNotCounter
		}
		if curr.Schema < minSchema {
			minSchema = curr.Schema
		}
		if curr.UsesCustomBuckets() != usingCustomBuckets {
			return nil, warn | warnings.WarnMixedExponentialCustomBuckets, nil
		}
	}

	h := last.CopyToSchema(minSchema)
	if _, _, nhcbBoundsReconciled, err := h.Sub(prev); err != nil {
		return nil, warn, err
	} else if nhcbBoundsReconciled {
		warn |= warnings.WarnNHCBBoundsReconciled
	}

	if isCounter {
		// Second iteration to deal with counter resets.
		for i, currPoint := range points[1:] {
			curr := currPoint.V.H
			if (useStartTimestamps && startTimestampReset(points[i], currPoint)) || curr.DetectReset(prev) {
				if _, _, _, err := h.Add(prev); err != nil {
					return nil, warn, err
				}
			}
			prev = curr
		}
	} else if points[0].V.H.CounterResetHint != histogram.GaugeType || points[len(points)-1].V.H.CounterResetHint != histogram.GaugeType {
		warn |= warnings.WarnNotGauge
	}

	h.CounterResetHint = histogram.GaugeType
	return h.Compact(0), warn, nil
}

func madOverTime(points []Sample) (float64, bool, warnings.Warnings) {
	values := make([]float64, 0, len(points))
	var floatsDetected bool
	var warn warnings.Warnings
	for _, f := range points {
		if f.V.H != nil {
			if floatsDetected {
				warn |= warnings.WarnHistogramIgnoredInMixedRange
			}
			continue
		} else {
			floatsDetected = true

		}
		values = append(values, f.V.F)
	}
	sort.Float64s(values)

	if len(values) == 0 {
		return 0, false, warn
	}
	if math.IsNaN(values[0]) {
		return math.NaN(), true, warn
	}
	median := compute.Quantile(0.5, values)

	for i, f := range values {
		values[i] = math.Abs(f - median)
	}
	sort.Float64s(values)

	return compute.Quantile(0.5, values), true, warn
}

func maxOverTime(points []Sample) (float64, int64, bool, warnings.Warnings) {
	resv := points[0].V.F
	rest := points[0].T

	var foundFloat, foundHist bool
	for _, v := range points {
		if v.V.H != nil {
			foundHist = true
		} else {
			foundFloat = true
		}
		if v.V.F >= resv || math.IsNaN(resv) {
			resv = v.V.F
			rest = v.T
		}
	}

	if !foundFloat {
		return 0, 0, false, 0
	}
	var warn warnings.Warnings
	if foundHist {
		warn = warnings.WarnHistogramIgnoredInMixedRange
	}
	return resv, rest, true, warn
}

func minOverTime(points []Sample) (float64, int64, bool, warnings.Warnings) {
	resv := points[0].V.F
	rest := points[0].T

	var foundFloat, foundHist bool
	for _, v := range points {
		if v.V.H != nil {
			foundHist = true
		} else {
			foundFloat = true
		}
		if v.V.F <= resv || math.IsNaN(resv) {
			resv = v.V.F
			rest = v.T
		}
	}

	if !foundFloat {
		return 0, 0, false, 0
	}
	var warn warnings.Warnings
	if foundHist {
		warn = warnings.WarnHistogramIgnoredInMixedRange
	}
	return resv, rest, true, warn
}

func countOverTime(points []Sample) float64 {
	return float64(len(points))
}

func avgOverTime(points []Sample) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
	// we sniffed a histogram average
	if points[0].V.H != nil {
		var acc compute.AvgAcc
		for _, sample := range points {
			if sample.V.H == nil {
				return 0, nil, false, warnings.WarnMixedFloatsHistograms, nil
			}
			if err := acc.Add(0, sample.V.H); err != nil {
				return 0, nil, false, acc.Warnings(), err
			}
		}
		_, mean := acc.Value()
		return 0, mean, true, acc.Warnings(), nil
	}

	// we sniffed a float average
	var (
		// Pre-set the 1st sample to start the loop with the 2nd.
		sum, count      = points[0].V.F, 1.
		mean, kahanC    float64
		incrementalMean bool
	)
	for i, p := range points[1:] {
		if p.V.H != nil {
			return 0, nil, false, warnings.WarnMixedFloatsHistograms, nil
		}
		count = float64(i + 2)
		if !incrementalMean {
			newSum, newC := compute.KahanSumInc(p.V.F, sum, kahanC)
			// Perform regular mean calculation as long as
			// the sum doesn't overflow.
			if !math.IsInf(newSum, 0) {
				sum, kahanC = newSum, newC
				continue
			}
			// Handle overflow by reverting to incremental
			// calculation of the mean value.
			incrementalMean = true
			mean = sum / (count - 1)
			kahanC /= count - 1
		}
		q := (count - 1) / count
		mean, kahanC = compute.KahanSumInc(p.V.F/count, q*mean, q*kahanC)
	}
	if incrementalMean {
		return mean + kahanC, nil, true, 0, nil
	}
	return sum/count + kahanC/count, nil, true, 0, nil
}

func sumOverTime(points []Sample) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
	// we sniffed a histogram sum
	if points[0].V.H != nil {
		var acc compute.SumAcc
		for _, v := range points {
			if v.V.H == nil {
				return 0, nil, false, warnings.WarnMixedFloatsHistograms, nil
			}
			if err := acc.Add(0, v.V.H); err != nil {
				return 0, nil, false, acc.Warnings(), err
			}
		}
		_, res := acc.Value()
		return 0, res, true, acc.Warnings(), nil
	}

	// we sniffed a float sum
	res, c := points[0].V.F, 0.
	for _, v := range points[1:] {
		if v.V.H != nil {
			return 0, nil, false, warnings.WarnMixedFloatsHistograms, nil
		}
		res, c = compute.KahanSumInc(v.V.F, res, c)
	}
	if math.IsInf(res, 0) {
		return res, nil, true, 0, nil
	}
	return res + c, nil, true, 0, nil

}

func stddevOverTime(points []Sample) (float64, bool, warnings.Warnings) {
	var count float64
	var mean, cMean float64
	var aux, cAux float64

	var foundFloat bool
	var warn warnings.Warnings
	for _, v := range points {
		if v.V.H == nil {
			foundFloat = true
		} else if foundFloat && v.V.H != nil {
			warn |= warnings.WarnHistogramIgnoredInMixedRange
			continue
		}
		count++
		delta := v.V.F - (mean + cMean)
		mean, cMean = compute.KahanSumInc(delta/count, mean, cMean)
		aux, cAux = compute.KahanSumInc(delta*(v.V.F-(mean+cMean)), aux, cAux)
	}

	if !foundFloat {
		return 0, false, warn
	}
	return math.Sqrt((aux + cAux) / count), true, warn
}

func stdvarOverTime(points []Sample) (float64, bool, warnings.Warnings) {
	var count float64
	var mean, cMean float64
	var aux, cAux float64

	var foundFloat bool
	var warn warnings.Warnings
	for _, v := range points {
		if v.V.H == nil {
			foundFloat = true
		} else if foundFloat && v.V.H != nil {
			warn |= warnings.WarnHistogramIgnoredInMixedRange
			continue
		}
		count++
		delta := v.V.F - (mean + cMean)
		mean, cMean = compute.KahanSumInc(delta/count, mean, cMean)
		aux, cAux = compute.KahanSumInc(delta*(v.V.F-(mean+cMean)), aux, cAux)
	}

	if !foundFloat {
		return 0, false, warn
	}
	return ((aux + cAux) / count), true, warn
}

// pickFirstSampleIndex returns the index of the first sample changes and
// resets consider. For anchored selectors it is the newest sample of either
// type at or before the range start, or the first sample when there is none.
// ok is false when no sample lies after the range start, as there is nothing
// to measure. Samples hold floats and histograms in one timestamp-ordered
// slice, so this matches Prometheus' pickFirstSampleIndices.
func pickFirstSampleIndex(f FunctionArgs) (int, bool) {
	if !f.Anchored {
		return 0, true
	}
	rangeStart := f.StepTime - f.Offset - f.SelectRange
	afterStart := sort.Search(len(f.Samples), func(i int) bool {
		return f.Samples[i].T > rangeStart
	})
	if afterStart == len(f.Samples) {
		return 0, false
	}
	return max(afterStart-1, 0), true
}

func changes(points []Sample) float64 {
	count := 0.

	prevSample := points[0]
	for _, curSample := range points[1:] {
		switch {
		case prevSample.V.H == nil && curSample.V.H == nil:
			if curSample.V.F != prevSample.V.F && !(math.IsNaN(curSample.V.F) && math.IsNaN(prevSample.V.F)) {
				count++
			}
		case prevSample.V.H != nil && curSample.V.H == nil, prevSample.V.H == nil && curSample.V.H != nil:
			count++
		case prevSample.V.H != nil && curSample.V.H != nil:
			if !curSample.V.H.Equals(prevSample.V.H) {
				count++
			}
		}
		prevSample = curSample
	}
	return count
}

func deriv(points []Sample) (float64, bool, warnings.Warnings) {
	var floats int
	var warn warnings.Warnings

	for _, p := range points {
		if p.V.H == nil {
			floats++
		}

		if floats > 0 && p.V.H != nil {
			warn |= warnings.WarnHistogramIgnoredInMixedRange
		}
	}

	if floats < 2 {
		return 0, false, warn
	}

	fp := make([]Sample, 0, floats)
	for _, p := range points {
		if p.V.H == nil {
			fp = append(fp, p)
		}
	}
	// We pass in an arbitrary timestamp that is near the values in use
	// to avoid floating point accuracy issues, see
	// https://github.com/prometheus/prometheus/issues/2674
	slope, _ := linearRegression(fp, fp[0].T)

	return slope, true, warn
}

func predictLinear(points []Sample, duration float64, stepTime int64) (float64, bool, warnings.Warnings) {
	var floats int
	var warn warnings.Warnings

	for _, p := range points {
		if p.V.H == nil {
			floats++
		}

		if floats > 0 && p.V.H != nil {
			warn |= warnings.WarnHistogramIgnoredInMixedRange
		}
	}

	if floats < 2 {
		return 0, false, warn
	}

	fp := make([]Sample, 0, floats)
	for _, p := range points {
		if p.V.H == nil {
			fp = append(fp, p)
		}
	}
	slope, intercept := linearRegression(fp, stepTime)
	return slope*duration + intercept, true, warn
}

// Based on https://github.com/prometheus/prometheus/blob/8baad1a73e471bd3cf3175a1608199e27484f179/promql/functions.go#L438
// doubleExponentialSmoothing calculates the smoothed out value for the given series.
// It is similar to a weighted moving average, where historical data has exponentially less influence on the current data.
// It also accounts for trends in data. The smoothing factor (0 < sf < 1), aka "alpha", affects how historical data will affect the current data.
// A lower smoothing factor increases the influence of historical data.
// The trend factor (0 < tf < 1), aka "beta", affects how trends in historical data will affect the current data.
// A higher trend factor increases the influence of trends.
// Algorithm taken from https://en.wikipedia.org/wiki/Exponential_smoothing
func doubleExponentialSmoothing(points []Sample, sf, tf float64) (float64, bool) {
	// Check that the input parameters are valid
	if sf <= 0 || sf >= 1 || tf <= 0 || tf >= 1 {
		return 0, false
	}

	// Can't do the smoothing operation with less than two points
	if len(points) < 2 {
		return 0, false
	}

	// Check for histograms in the samples
	for _, s := range points {
		if s.V.H != nil {
			return 0, false
		}
	}

	var s0, s1, b float64
	// Set initial values
	s1 = points[0].V.F
	b = points[1].V.F - points[0].V.F

	// Run the smoothing operation
	for i := 1; i < len(points); i++ {
		// Scale the raw value against the smoothing factor
		x := sf * points[i].V.F
		// Scale the last smoothed value with the trend at this point
		b = calcTrendValue(i-1, tf, s0, s1, b)
		y := (1 - sf) * (s1 + b)
		s0, s1 = s1, x+y
	}

	return s1, true
}

// calcTrendValue calculates the trend value at the given index i.
// This is somewhat analogous to the slope of the trend at the given index.
// The argument "tf" is the trend factor.
// The argument "s0" is the previous smoothed value.
// The argument "s1" is the current smoothed value.
// The argument "b" is the previous trend value.
func calcTrendValue(i int, tf, s0, s1, b float64) float64 {
	if i == 0 {
		return b
	}
	x := tf * (s1 - s0)
	y := (1 - tf) * b
	return x + y
}

func resets(points []Sample) float64 {
	var histogramPoints []Sample
	var floatPoints []Sample

	for _, p := range points {
		if p.V.H != nil {
			histogramPoints = append(histogramPoints, p)
		} else {
			floatPoints = append(floatPoints, p)
		}
	}

	count := 0
	var prevSample, curSample Sample
	for iFloat, iHistogram := 0, 0; iFloat < len(floatPoints) || iHistogram < len(histogramPoints); {
		switch {
		// Process a float sample if no histogram sample remains or its timestamp is earlier.
		// Process a histogram sample if no float sample remains or its timestamp is earlier.
		case iHistogram >= len(histogramPoints) || iFloat < len(floatPoints) && floatPoints[iFloat].T < histogramPoints[iHistogram].T:
			curSample = floatPoints[iFloat]
			iFloat++
		case iFloat >= len(floatPoints) || iHistogram < len(histogramPoints) && floatPoints[iFloat].T > histogramPoints[iHistogram].T:
			curSample = histogramPoints[iHistogram]
			iHistogram++
		}
		// Skip the comparison for the first sample, just initialize prevSample.
		if iFloat+iHistogram == 1 {
			prevSample = curSample
			continue
		}
		switch {
		case prevSample.V.H == nil && curSample.V.H == nil:
			if floatCounterReset(prevSample, curSample) {
				count++
			}
		case prevSample.V.H != nil && curSample.V.H == nil, prevSample.V.H == nil && curSample.V.H != nil:
			count++
		case prevSample.V.H != nil && curSample.V.H != nil:
			if histogramCounterReset(prevSample, curSample) {
				count++
			}
		}
		prevSample = curSample
	}

	return float64(count)
}

func floatCounterResetCorrection(samples []Sample, useStartTimestamps bool) float64 {
	var correction float64
	for i, curr := range samples[1:] {
		prev := samples[i]
		if curr.V.F < prev.V.F || (useStartTimestamps && startTimestampReset(prev, curr)) {
			correction += prev.V.F
		}
	}
	return correction
}

func floatCounterReset(prev, curr Sample) bool {
	return curr.V.F < prev.V.F || startTimestampReset(prev, curr)
}

func histogramCounterReset(prev, curr Sample) bool {
	return startTimestampReset(prev, curr) || curr.V.H.DetectReset(prev.V.H)
}

func startTimestampReset(prev, curr Sample) bool {
	st := curr.V.ST
	if st == 0 || st == prev.V.ST || st >= curr.T || st < prev.T {
		return false
	}
	// A start at the previous sample can be ambiguous if its own start was unknown.
	return st > prev.T || (prev.V.ST != 0 && prev.V.ST < prev.T)
}

func linearRegression(Samples []Sample, interceptTime int64) (slope, intercept float64) {
	var (
		n          float64
		sumX, cX   float64
		sumY, cY   float64
		sumXY, cXY float64
		sumX2, cX2 float64
		initY      float64
		constY     bool
	)
	initY = Samples[0].V.F
	constY = true
	for i, sample := range Samples {
		if sample.V.H != nil {
			// should ignore histograms
			continue
		}

		// Set constY to false if any new y values are encountered.
		if constY && i > 0 && sample.V.F != initY {
			constY = false
		}
		n += 1.0
		x := float64(sample.T-interceptTime) / 1e3
		sumX, cX = compute.KahanSumInc(x, sumX, cX)
		sumY, cY = compute.KahanSumInc(sample.V.F, sumY, cY)
		sumXY, cXY = compute.KahanSumInc(x*sample.V.F, sumXY, cXY)
		sumX2, cX2 = compute.KahanSumInc(x*x, sumX2, cX2)
	}
	if constY {
		if math.IsInf(initY, 0) {
			return math.NaN(), math.NaN()
		}
		return 0, initY
	}
	sumX = sumX + cX
	sumY = sumY + cY
	sumXY = sumXY + cXY
	sumX2 = sumX2 + cX2

	covXY := sumXY - sumX*sumY/n
	varX := sumX2 - sumX*sumX/n

	slope = covXY / varX
	intercept = sumY/n - slope*sumX/n
	return slope, intercept
}

func filterFloatOnlySamples(samples []Sample) ([]Sample, int) {
	i := 0
	histograms := 0
	for _, sample := range samples {
		if sample.V.H == nil {
			samples[i] = sample
			i++
		} else {
			histograms++
		}
	}
	samples = samples[:i]
	return samples, histograms
}
