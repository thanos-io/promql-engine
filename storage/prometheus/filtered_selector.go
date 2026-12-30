// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package prometheus

import (
	"context"
	"sync"

	"github.com/prometheus/prometheus/model/labels"
)

type filteredSelector struct {
	selector *seriesSelector
	filter   Filter

	once   sync.Once
	series []SignedSeries
	// err is the error of loading the series, returned to every shard.
	err error
}

func NewFilteredSelector(selector *seriesSelector, filter Filter) SeriesSelector {
	return &filteredSelector{
		selector: selector,
		filter:   filter,
	}
}

func (f *filteredSelector) Matchers() []*labels.Matcher {
	return append(f.selector.matchers, f.filter.Matchers()...)
}

func (f *filteredSelector) GetSeries(ctx context.Context, shard, numShards int) ([]SignedSeries, error) {
	f.once.Do(func() { f.err = f.loadSeries(ctx) })
	return seriesShard(f.series, shard, numShards), f.err
}

func (f *filteredSelector) loadSeries(ctx context.Context) error {
	// On error, keep the series read before it, like the selector does.
	series, err := f.selector.GetSeries(ctx, 0, 1)

	var i uint64
	f.series = make([]SignedSeries, 0, len(series))
	for _, s := range series {
		if f.filter.Matches(s) {
			f.series = append(f.series, SignedSeries{
				Series:    s.Series,
				Signature: i,
			})
			i++
		}
	}

	return err
}
