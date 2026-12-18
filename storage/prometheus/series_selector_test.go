// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package prometheus

import (
	"context"
	"testing"

	"github.com/efficientgo/core/errors"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/stretchr/testify/require"
)

// oneThenErrSeriesSet returns one series, then an error.
type oneThenErrSeriesSet struct {
	series storage.Series
	read   bool
}

func (s *oneThenErrSeriesSet) Next() bool {
	if s.read {
		return false
	}
	s.read = true
	return true
}

func (s *oneThenErrSeriesSet) At() storage.Series                { return s.series }
func (s *oneThenErrSeriesSet) Err() error                        { return errors.New("read failed") }
func (s *oneThenErrSeriesSet) Warnings() annotations.Annotations { return nil }

// TestGetSeriesErrorReachesEveryShard checks that every shard of a selector
// that failed to load its series gets the error, and not only the shard that
// loaded them.
func TestGetSeriesErrorReachesEveryShard(t *testing.T) {
	t.Parallel()
	querier := &storage.MockQuerier{
		SelectMockFunction: func(bool, *storage.SelectHints, ...*labels.Matcher) storage.SeriesSet {
			return &oneThenErrSeriesSet{series: storage.MockSeries(nil, []int64{0}, []float64{1}, []string{labels.MetricName, "m"})}
		},
	}
	matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, labels.MetricName, "m")}
	filter := labels.MustNewMatcher(labels.MatchEqual, "p", "1")

	for name, selector := range map[string]SeriesSelector{
		"series selector":   newSeriesSelector(querier, matchers, storage.SelectHints{}),
		"filtered selector": NewFilteredSelector(newSeriesSelector(querier, matchers, storage.SelectHints{}), NewFilter([]*labels.Matcher{filter})),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			for _, shard := range []int{0, 1, 1} {
				_, err := selector.GetSeries(ctx, shard, 2)
				require.Error(t, err, "shard %d", shard)
			}
		})
	}
}
