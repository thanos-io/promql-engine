// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package logicalplan

import (
	"regexp"
	"slices"
	"sort"

	"github.com/thanos-io/promql-engine/query"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/util/annotations"
)

// PropagateMatchersOptimizer implements matcher propagation between
// two vector selectors in a binary expression.
type PropagateMatchersOptimizer struct{}

func (m PropagateMatchersOptimizer) Optimize(plan Node, _ *query.Options) (Node, annotations.Annotations) {
	Traverse(&plan, func(expr *Node) {
		binOp, ok := (*expr).(*Binary)
		if !ok {
			return
		}

		// The optimizer cannot be applied to comparison operations or 'atan2'.
		if binOp.Op.IsComparisonOperator() || binOp.Op.String() == "atan2" {
			return
		}
		// Skip OR and UNLESS as their JOIN logic is different from AND and
		// other binary arithmetic operations.
		if binOp.Op == parser.LOR || binOp.Op == parser.LUNLESS {
			return
		}

		vm := binOp.VectorMatching
		if vm == nil {
			propagateMatchers(binOp)
			return
		}

		// Skip matching on metric name for now.
		if vm.On && slices.Contains(vm.MatchingLabels, labels.MetricName) {
			return
		}

		propagateMatchers(binOp)
	})

	return plan, nil
}

func propagateMatchers(binOp *Binary) {
	lhSelector, ok := binOp.LHS.(*VectorSelector)
	if !ok {
		return
	}
	rhSelector, ok := binOp.RHS.(*VectorSelector)
	if !ok {
		return
	}
	// Matchers are merged by label: a selector with several matchers on a
	// label would lose all but one of them.
	if hasRepeatedLabel(lhSelector.LabelMatchers) || hasRepeatedLabel(rhSelector.LabelMatchers) {
		return
	}
	// timestamp() drops __type__ and __unit__ before the join, so matchers on
	// them say nothing about the series of the other side.
	if (lhSelector.SelectTimestamp || rhSelector.SelectTimestamp) &&
		(matchesMetadataLabel(lhSelector.LabelMatchers) || matchesMetadataLabel(rhSelector.LabelMatchers)) {
		return
	}
	// Only handle vector selectors with equal metric name matcher now.
	lhMetricNameMatcher := extractMetricNameMatcher(lhSelector.LabelMatchers)
	if lhMetricNameMatcher == nil || lhMetricNameMatcher.Type != labels.MatchEqual {
		return
	}
	rhMetricNameMatcher := extractMetricNameMatcher(rhSelector.LabelMatchers)
	if rhMetricNameMatcher == nil || rhMetricNameMatcher.Type != labels.MatchEqual {
		return
	}

	// There are cases where VectorSelector.Name is empty when the metric name is
	// specified using {__name__="http_requests_total"} instead of http_requests_total{}.
	if lhSelector.Name == "" {
		lhSelector.Name = lhMetricNameMatcher.Value
	}
	if rhSelector.Name == "" {
		rhSelector.Name = rhMetricNameMatcher.Value
	}
	// This case is handled by MergeSelectsOptimizer.
	if lhSelector.Name == rhSelector.Name {
		return
	}

	vm := binOp.VectorMatching
	for _, matchers := range [][]*labels.Matcher{lhSelector.LabelMatchers, rhSelector.LabelMatchers} {
		// Propagation keeps one matcher per label, which would lose the
		// others of a selector with several matchers on the same label.
		if hasRepeatedLabel(matchers) {
			return
		}
		// Default and ignoring() matching never compare __type__ and
		// __unit__: series of either side match series of another type or
		// unit on the other, so a selector that matches on them cannot scope
		// the other one. Only an explicit on() makes them matching labels.
		for _, m := range matchers {
			if m.Name != labels.MetricName && schema.IsMetadataLabel(m.Name) && (vm == nil || !vm.On || !slices.Contains(vm.MatchingLabels, m.Name)) {
				return
			}
		}
	}
	labelRequired := func(label string) bool {
		if label == labels.MetricName {
			return false
		}
		if vm == nil {
			return true
		}
		if !vm.On && len(vm.MatchingLabels) == 0 {
			return true
		}

		if vm.On && slices.Contains(vm.MatchingLabels, label) {
			return true
		}
		if !vm.On && !slices.Contains(vm.MatchingLabels, label) {
			return true
		}
		return false
	}

	lhMatchers := toMatcherMap(lhSelector.LabelMatchers)
	rhMatchers := toMatcherMap(rhSelector.LabelMatchers)
	union, stop := makeUnion(lhMatchers, rhMatchers, labelRequired)
	if stop || len(union) == 0 {
		return
	}

	// Matchers to add or replace.
	matchersToChange := toSlice(union)
	updateSelectorMatchers(lhSelector, matchersToChange)
	updateSelectorMatchers(rhSelector, matchersToChange)
}

func toSlice(union map[string]*labels.Matcher) []*labels.Matcher {
	finalMatchers := make([]*labels.Matcher, 0, len(union))
	for _, m := range union {
		finalMatchers = append(finalMatchers, m)
	}

	sort.Slice(finalMatchers, func(i, j int) bool { return finalMatchers[i].Name < finalMatchers[j].Name })
	return finalMatchers
}

func makeUnion(lhMatchers map[string]*labels.Matcher, rhMatchers map[string]*labels.Matcher, labelRequired func(label string) bool) (map[string]*labels.Matcher, bool) {
	union := make(map[string]*labels.Matcher)
	for _, m := range lhMatchers {
		if !labelRequired(m.Name) {
			continue
		}
		// Add every label required from left side to the union.
		union[m.Name] = m
	}

	for _, m := range rhMatchers {
		if !labelRequired(m.Name) {
			continue
		}
		existing, ok := union[m.Name]
		if !ok {
			union[m.Name] = m
			continue
		}
		newMatcher, stop := mergeMatcher(existing, m)
		// Matchers unable to be merged, stop early.
		if stop {
			return nil, true
		}
		union[m.Name] = newMatcher
	}
	return union, false
}

// hasRepeatedLabel reports whether several matchers apply to a label.
func hasRepeatedLabel(matchers []*labels.Matcher) bool {
	seen := make(map[string]struct{}, len(matchers))
	for _, m := range matchers {
		if _, ok := seen[m.Name]; ok {
			return true
		}
		seen[m.Name] = struct{}{}
	}
	return false
}

// matchesMetadataLabel reports whether a matcher applies to __type__ or __unit__.
func matchesMetadataLabel(matchers []*labels.Matcher) bool {
	return slices.ContainsFunc(matchers, func(m *labels.Matcher) bool {
		return m.Name != labels.MetricName && schema.IsMetadataLabel(m.Name)
	})
}

func toMatcherMap(matchers []*labels.Matcher) map[string]*labels.Matcher {
	lhMatchers := make(map[string]*labels.Matcher)
	for _, m := range matchers {
		lhMatchers[m.Name] = m
	}
	return lhMatchers
}

func hasRepeatedLabel(matchers []*labels.Matcher) bool {
	for i, m := range matchers {
		for _, o := range matchers[:i] {
			if o.Name == m.Name {
				return true
			}
		}
	}
	return false
}

func extractMetricNameMatcher(matchers []*labels.Matcher) *labels.Matcher {
	for _, matcher := range matchers {
		if matcher.Name == labels.MetricName {
			return matcher
		}
	}
	return nil
}

func updateSelectorMatchers(selector *VectorSelector, matchers []*labels.Matcher) {
	selectorMatchersMap := toMatcherMap(selector.LabelMatchers)
	for _, m := range matchers {
		selectorMatchersMap[m.Name] = m
	}
	selectorMatchers := make([]*labels.Matcher, 0, len(selectorMatchersMap))
	for _, m := range selectorMatchersMap {
		selectorMatchers = append(selectorMatchers, m)
	}
	selector.LabelMatchers = selectorMatchers
	sort.Slice(selector.LabelMatchers, func(i, j int) bool {
		return selector.LabelMatchers[i].Name < selector.LabelMatchers[j].Name
	})
}

func matcherEqual(a, b *labels.Matcher) bool {
	return a.Name == b.Name && a.Type == b.Type && a.Value == b.Value
}

// mergeMatcher returns the matcher that matches the values both matchers
// match, which replaces them on both sides, or stops if it cannot.
func mergeMatcher(existingMatcher *labels.Matcher, newMatcher *labels.Matcher) (*labels.Matcher, bool) {
	// Same matcher.
	if matcherEqual(existingMatcher, newMatcher) {
		return existingMatcher, false
	}
	// Different matchers.

	// A matcher that matches nothing overrides any other matcher.
	if matchesNothing(existingMatcher) {
		return existingMatcher, false
	}
	if matchesNothing(newMatcher) {
		return newMatcher, false
	}
	// A matcher that matches everything gives way to any other matcher.
	if matchesEverything(existingMatcher) {
		return newMatcher, false
	}
	if matchesEverything(newMatcher) {
		return existingMatcher, false
	}
	// A matcher that matches only the empty value, like {label=""}, overrides
	// another matcher that matches the empty value too.
	if matchesEmptyValue(existingMatcher) || matchesEmptyValue(newMatcher) {
		emptyMatcher, otherMatcher := existingMatcher, newMatcher
		if !matchesEmptyValue(emptyMatcher) {
			emptyMatcher, otherMatcher = newMatcher, existingMatcher
		}
		if otherMatcher.Matches("") {
			return emptyMatcher, false
		}
		return nil, true
	}
	// A matcher that matches all non-empty values, like {label!=""}, gives way
	// to another matcher that does not match the empty value.
	if matchesAllValues(existingMatcher) || matchesAllValues(newMatcher) {
		otherMatcher := newMatcher
		if !matchesAllValues(existingMatcher) {
			otherMatcher = existingMatcher
		}
		if !otherMatcher.Matches("") {
			return otherMatcher, false
		}
		return nil, true
	}

	if existingMatcher.Type == labels.MatchNotEqual && newMatcher.Type == labels.MatchNotEqual {
		value := regexp.QuoteMeta(existingMatcher.Value) + "|" + regexp.QuoteMeta(newMatcher.Value)
		// The values may not make a valid regexp, such as invalid UTF-8.
		m, err := labels.NewMatcher(labels.MatchNotRegexp, existingMatcher.Name, value)
		if err != nil {
			return nil, true
		}
		return m, false
	}
	// One equal matcher with another matcher type. Always use equal matcher to scope down.
	if existingMatcher.Type == labels.MatchEqual || newMatcher.Type == labels.MatchEqual {
		var equalMatcher *labels.Matcher
		var otherMatcher *labels.Matcher
		if existingMatcher.Type == labels.MatchEqual {
			equalMatcher = existingMatcher
			otherMatcher = newMatcher
		} else {
			equalMatcher = newMatcher
			otherMatcher = existingMatcher
		}
		if otherMatcher.Matches(equalMatcher.Value) {
			return equalMatcher, false
		}
	}

	return nil, true
}

func matchesEmptyValue(matcher *labels.Matcher) bool {
	if matcher.Value == "" && (matcher.Type == labels.MatchEqual || matcher.Type == labels.MatchRegexp) {
		return true
	}
	if matcher.Value == ".+" && matcher.Type == labels.MatchNotRegexp {
		return true
	}
	return false
}

func matchesAllValues(matcher *labels.Matcher) bool {
	if matcher.Value == ".+" && matcher.Type == labels.MatchRegexp {
		return true
	}
	if matcher.Value == "" && (matcher.Type == labels.MatchNotEqual || matcher.Type == labels.MatchNotRegexp) {
		return true
	}
	return false
}

func matchesEverything(matcher *labels.Matcher) bool {
	return matcher.Value == ".*" && matcher.Type == labels.MatchRegexp
}

func matchesNothing(matcher *labels.Matcher) bool {
	return matcher.Value == ".*" && matcher.Type == labels.MatchNotRegexp
}
