// Copyright (c) The Thanos Community Authors.
// Licensed under the Apache License 2.0.

package binary

import (
	"context"
	"fmt"
	"math"
	"sync"

	"github.com/thanos-io/promql-engine/execution/model"
	"github.com/thanos-io/promql-engine/execution/telemetry"
	"github.com/thanos-io/promql-engine/extlabels"
	"github.com/thanos-io/promql-engine/query"
	"github.com/thanos-io/promql-engine/warnings"

	"github.com/cespare/xxhash/v2"
	"github.com/efficientgo/core/errors"
	prommodel "github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/schema"
	"golang.org/x/exp/slices"
)

type joinBucket struct {
	ats, bts     int64
	sid          uint64
	val          float64
	histogramVal *histogram.FloatHistogram
}

// vectorOperator evaluates an expression between two step vectors.
type vectorOperator struct {
	lhs        model.VectorOperator
	rhs        model.VectorOperator
	matching   *parser.VectorMatching
	opType     parser.ItemType
	returnBool bool
	stepsBatch int
	sigFunc    func(labels.Labels) uint64

	once         sync.Once
	series       []labels.Labels
	lhsSampleIDs []labels.Labels
	rhsSampleIDs []labels.Labels

	// output series indices, keyed by input series id.
	// "and", "or" and "unless": output is hcOutputBase[hc]; "or" gives the
	// rhs lcOutputBase. Arithmetic and comparisons: the pairing of hc with lc
	// is pair hcOutputBase[hc]+lcOutputOffset[lc] (offset is 0 without
	// group_left/group_right includes), and its output is pairOutput[pair].
	// High card series of a match group that give the same result labels
	// share their pairs.
	hcOutputBase   []uint64
	lcOutputBase   []uint64
	lcOutputOffset []uint64
	pairOutput     []uint64

	// The step at which each pair last matched, for group_left and
	// group_right when several high card series share pairs. Nil otherwise.
	pairTs []int64
	// The step at which each output last got a result, when several pairs
	// of different match groups give it. Nil otherwise.
	outputTs []int64

	lcJoinBuckets []*joinBucket
	hcJoinBuckets []*joinBucket

	lhsBuf []model.StepVector
	rhsBuf []model.StepVector
}

func NewVectorOperator(
	lhs model.VectorOperator,
	rhs model.VectorOperator,
	matching *parser.VectorMatching,
	opType parser.ItemType,
	returnBool bool,
	opts *query.Options,
) (model.VectorOperator, error) {
	op := &vectorOperator{
		lhs:        lhs,
		rhs:        rhs,
		matching:   matching,
		opType:     opType,
		returnBool: returnBool,
		sigFunc:    signatureFunc(matching.On, matching.MatchingLabels...),
		stepsBatch: opts.NumStepsPerBatch(),
	}

	return telemetry.NewOperator(telemetry.NewTelemetry(op, opts), op), nil
}

func (o *vectorOperator) String() string {
	if o.matching.On {
		return fmt.Sprintf("[vectorBinary] %s - %v, on: %v, group: %v", parser.ItemTypeStr[o.opType], o.matching.Card.String(), o.matching.MatchingLabels, o.matching.Include)
	}
	return fmt.Sprintf("[vectorBinary] %s - %v, ignoring: %v, group: %v", parser.ItemTypeStr[o.opType], o.matching.Card.String(), o.matching.On, o.matching.Include)
}

func (o *vectorOperator) Explain() (next []model.VectorOperator) {
	return []model.VectorOperator{o.lhs, o.rhs}
}

func (o *vectorOperator) Series(ctx context.Context) ([]labels.Labels, error) {
	if err := o.initOnce(ctx); err != nil {
		return nil, err
	}
	return o.series, nil
}

func (o *vectorOperator) Next(ctx context.Context, buf []model.StepVector) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	default:
	}

	// Some operators do not call Series of all their children.
	if err := o.initOnce(ctx); err != nil {
		return 0, err
	}

	var lhsN int
	var lerrChan = make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				lerrChan <- errors.Newf("unexpected panic: %v", r)
			}
			close(lerrChan)
		}()
		var err error
		lhsN, err = o.lhs.Next(ctx, o.lhsBuf)
		if err != nil {
			lerrChan <- err
		}
	}()

	rhsN, rerr := o.rhs.Next(ctx, o.rhsBuf)
	lerr := <-lerrChan
	if rerr != nil {
		return 0, rerr
	}
	if lerr != nil {
		return 0, lerr
	}

	// TODO(fpetkovski): When one operator becomes empty,
	// we might want to drain or close the other one.
	// We don't have a concept of closing an operator yet.
	if lhsN == 0 || rhsN == 0 {
		return 0, nil
	}

	n := 0
	minN := min(rhsN, lhsN)

	for i := 0; i < minN && n < len(buf); i++ {
		if err := o.execBinaryOperation(ctx, o.lhsBuf[i], o.rhsBuf[i], &buf[n]); err != nil {
			return 0, err
		}
		n++
	}

	return n, nil
}

func (o *vectorOperator) initOnce(ctx context.Context) error {
	var err error
	o.once.Do(func() { err = o.init(ctx) })
	return err
}

func (o *vectorOperator) init(ctx context.Context) error {
	// Cancel the other side when one fails, then wait for it, so that it no
	// longer runs when the query returns. The context is not canceled on
	// success: operators may keep the one they get in Series for Next.
	initCtx, cancel := context.WithCancelCause(ctx)
	var highCardSide []labels.Labels
	var errChan = make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				err := errors.Newf("unexpected panic: %v", r)
				cancel(err)
				errChan <- err
			}
			close(errChan)
		}()
		var err error
		highCardSide, err = o.lhs.Series(initCtx)
		if err != nil {
			cancel(err)
			errChan <- err
		}
	}()

	lowCardSide, err := o.rhs.Series(initCtx)
	if err != nil {
		cancel(err)
	}
	if lerr := <-errChan; err != nil || lerr != nil {
		// The first error, not the cancellation it caused on the other side.
		return context.Cause(initCtx)
	}
	o.lhsSampleIDs = highCardSide
	o.rhsSampleIDs = lowCardSide

	if o.matching.Card == parser.CardOneToMany {
		highCardSide, lowCardSide = lowCardSide, highCardSide
	}

	o.initJoinTables(highCardSide, lowCardSide)

	// Pre-allocate buffers with appropriate inner slice capacities
	// based on series counts from each side.
	lhsSeriesCount := len(o.lhsSampleIDs)
	rhsSeriesCount := len(o.rhsSampleIDs)

	o.lhsBuf = make([]model.StepVector, o.stepsBatch)
	o.rhsBuf = make([]model.StepVector, o.stepsBatch)

	// Pre-allocate float sample slices; histogram slices will grow on demand.
	for i := range o.lhsBuf {
		o.lhsBuf[i].SampleIDs = make([]uint64, 0, lhsSeriesCount)
		o.lhsBuf[i].Samples = make([]float64, 0, lhsSeriesCount)
	}
	for i := range o.rhsBuf {
		o.rhsBuf[i].SampleIDs = make([]uint64, 0, rhsSeriesCount)
		o.rhsBuf[i].Samples = make([]float64, 0, rhsSeriesCount)
	}

	return nil
}

func (o *vectorOperator) execBinaryOperation(ctx context.Context, lhs, rhs model.StepVector, step *model.StepVector) error {
	switch o.opType {
	case parser.LAND:
		return o.execBinaryAnd(lhs, rhs, step)
	case parser.LOR:
		return o.execBinaryOr(lhs, rhs, step)
	case parser.LUNLESS:
		return o.execBinaryUnless(lhs, rhs, step)
	default:
		return o.execBinaryArithmetic(ctx, lhs, rhs, step)
	}
}

func (o *vectorOperator) execBinaryAnd(lhs, rhs model.StepVector, step *model.StepVector) error {
	ts := lhs.T
	step.Reset(ts)

	for _, sampleID := range rhs.SampleIDs {
		jp := o.lcJoinBuckets[sampleID]
		jp.ats = ts
	}

	for _, histogramID := range rhs.HistogramIDs {
		jp := o.lcJoinBuckets[histogramID]
		jp.ats = ts
	}

	sampleHint := len(lhs.Samples)
	for i, sampleID := range lhs.SampleIDs {
		if jp := o.hcJoinBuckets[sampleID]; jp.ats == ts {
			step.AppendSampleWithSizeHint(o.hcOutputBase[sampleID], lhs.Samples[i], sampleHint)
		}
	}

	histogramHint := len(lhs.Histograms)
	for i, histogramID := range lhs.HistogramIDs {
		if jp := o.hcJoinBuckets[histogramID]; jp.ats == ts {
			step.AppendHistogramWithSizeHint(o.hcOutputBase[histogramID], lhs.Histograms[i], histogramHint)
		}
	}
	return nil
}

func (o *vectorOperator) execBinaryOr(lhs, rhs model.StepVector, step *model.StepVector) error {
	ts := lhs.T
	step.Reset(ts)

	sampleHint := len(lhs.Samples) + len(rhs.Samples)
	for i, sampleID := range lhs.SampleIDs {
		jp := o.hcJoinBuckets[sampleID]
		jp.ats = ts
		step.AppendSampleWithSizeHint(o.hcOutputBase[sampleID], lhs.Samples[i], sampleHint)
	}

	histogramHint := len(lhs.Histograms) + len(rhs.Histograms)
	for i, histogramID := range lhs.HistogramIDs {
		jp := o.hcJoinBuckets[histogramID]
		jp.ats = ts
		step.AppendHistogramWithSizeHint(o.hcOutputBase[histogramID], lhs.Histograms[i], histogramHint)
	}

	for i, sampleID := range rhs.SampleIDs {
		if jp := o.lcJoinBuckets[sampleID]; jp.ats != ts {
			step.AppendSampleWithSizeHint(o.lcOutputBase[sampleID], rhs.Samples[i], sampleHint)
		}
	}

	for i, histogramID := range rhs.HistogramIDs {
		if jp := o.lcJoinBuckets[histogramID]; jp.ats != ts {
			step.AppendHistogramWithSizeHint(o.lcOutputBase[histogramID], rhs.Histograms[i], histogramHint)
		}
	}

	return nil
}

func (o *vectorOperator) execBinaryUnless(lhs, rhs model.StepVector, step *model.StepVector) error {
	ts := lhs.T
	step.Reset(ts)

	for _, sampleID := range rhs.SampleIDs {
		jp := o.lcJoinBuckets[sampleID]
		jp.ats = ts
	}
	for _, histogramID := range rhs.HistogramIDs {
		jp := o.lcJoinBuckets[histogramID]
		jp.ats = ts
	}

	sampleHint := len(lhs.Samples)
	for i, sampleID := range lhs.SampleIDs {
		if jp := o.hcJoinBuckets[sampleID]; jp.ats != ts {
			step.AppendSampleWithSizeHint(o.hcOutputBase[sampleID], lhs.Samples[i], sampleHint)
		}
	}
	histogramHint := len(lhs.Histograms)
	for i, histogramID := range lhs.HistogramIDs {
		if jp := o.hcJoinBuckets[histogramID]; jp.ats != ts {
			step.AppendHistogramWithSizeHint(o.hcOutputBase[histogramID], lhs.Histograms[i], histogramHint)
		}
	}
	return nil
}

func (o *vectorOperator) computeBinaryPairing(hval, lval float64, hhist, lhist *histogram.FloatHistogram) (float64, *histogram.FloatHistogram, bool, warnings.Warnings, error) {
	// operand is not commutative so we need to address potential swapping
	if o.matching.Card == parser.CardOneToMany {
		return binOp(o.opType, lval, hval, lhist, hhist)
	}
	return binOp(o.opType, hval, lval, hhist, lhist)
}

func (o *vectorOperator) execBinaryArithmetic(ctx context.Context, lhs, rhs model.StepVector, step *model.StepVector) error {
	ts := lhs.T
	step.Reset(ts)

	var (
		hcs, lcs model.StepVector
		h        *histogram.FloatHistogram
		keep     bool
		err      error
	)

	switch o.matching.Card {
	case parser.CardManyToOne, parser.CardOneToOne:
		hcs, lcs = lhs, rhs
	case parser.CardOneToMany:
		hcs, lcs = rhs, lhs
	default:
		return errors.Newf("Unexpected matching cardinality: %s", o.matching.Card.String())
	}

	// shortcut: if we have no samples and histograms on the high card side we cannot compute pairings
	if len(hcs.Samples) == 0 && len(hcs.Histograms) == 0 {
		return nil
	}
	for i, sampleID := range lcs.SampleIDs {
		jp := o.lcJoinBuckets[sampleID]
		// Hash collisions on the low-card-side would imply a many-to-many relation.
		if jp.ats == ts {
			return o.newManyToManyMatchErrorOnLowCardSide(jp.sid, sampleID)
		}
		jp.sid = sampleID
		jp.val = lcs.Samples[i]
		jp.histogramVal = nil
		jp.ats = ts
	}

	for i, histogramID := range lcs.HistogramIDs {
		jp := o.lcJoinBuckets[histogramID]
		// Hash collisions on the low-card-side would imply a many-to-many relation.
		if jp.ats == ts {
			return o.newManyToManyMatchErrorOnLowCardSide(jp.sid, histogramID)
		}
		jp.sid = histogramID
		jp.histogramVal = lcs.Histograms[i]
		jp.ats = ts
	}

	sampleHint := len(hcs.Samples) + len(hcs.Histograms)
	histogramHint := len(hcs.Samples) + len(hcs.Histograms)
	// Like Prometheus, results with the same labels are an error once the
	// whole step matched: a match error of the step comes first.
	var duplicate bool

	for i, histogramID := range hcs.HistogramIDs {
		jp := o.hcJoinBuckets[histogramID]
		if jp.ats != ts {
			continue
		}

		var warn warnings.Warnings
		if jp.histogramVal != nil {
			_, h, keep, warn, err = o.computeBinaryPairing(0, 0, hcs.Histograms[i], jp.histogramVal)
		} else {
			_, h, keep, warn, err = o.computeBinaryPairing(0, jp.val, hcs.Histograms[i], nil)
		}
		if err != nil {
			warnings.AddToContext(err, ctx)
			continue
		}
		if warn != 0 {
			emitBinaryOpWarnings(ctx, warn, o.opType)
			if warn&dropPairWarnings != 0 {
				continue
			}
		}
		pair := o.hcOutputBase[histogramID] + o.lcOutputOffset[jp.sid]
		// Like Prometheus, check that matches are unique after dropping
		// pairs that give no result but before filtering comparisons.
		if err := o.checkUniqueMatch(jp, pair, ts); err != nil {
			return err
		}
		if o.returnBool {
			v := 0.0
			if keep {
				v = 1.0
			}
			out := o.output(pair, ts, &duplicate)
			step.AppendSampleWithSizeHint(out, v, sampleHint)
			continue
		}
		if !keep || h == nil {
			continue
		}
		out := o.output(pair, ts, &duplicate)
		step.AppendHistogramWithSizeHint(out, h, histogramHint)
	}

	for i, sampleID := range hcs.SampleIDs {
		jp := o.hcJoinBuckets[sampleID]
		if jp.ats != ts {
			continue
		}
		var val float64
		var warn warnings.Warnings

		if jp.histogramVal != nil {
			_, h, keep, warn, err = o.computeBinaryPairing(hcs.Samples[i], 0, nil, jp.histogramVal)
		} else {
			val, _, keep, warn, err = o.computeBinaryPairing(hcs.Samples[i], jp.val, nil, nil)
			h = nil
		}
		if err != nil {
			warnings.AddToContext(err, ctx)
			continue
		}
		if warn != 0 {
			emitBinaryOpWarnings(ctx, warn, o.opType)
			if warn&dropPairWarnings != 0 {
				continue
			}
		}
		pair := o.hcOutputBase[sampleID] + o.lcOutputOffset[jp.sid]
		if err := o.checkUniqueMatch(jp, pair, ts); err != nil {
			return err
		}

		if jp.histogramVal != nil {
			if !keep {
				continue
			}
			out := o.output(pair, ts, &duplicate)
			step.AppendHistogramWithSizeHint(out, h, histogramHint)
			continue
		}
		if o.returnBool {
			val = 0
			if keep {
				val = 1
			}
		} else if !keep {
			continue
		}
		out := o.output(pair, ts, &duplicate)
		step.AppendSampleWithSizeHint(out, val, sampleHint)
	}
	if duplicate {
		return extlabels.ErrDuplicateLabelSet
	}
	return nil
}

// dropPairWarnings are the warnings of pairs that give no result: Prometheus
// returns them as errors and drops the pair, before checking that matches
// are unique.
const dropPairWarnings = warnings.WarnIncompatibleTypesInBinOp | warnings.WarnCounterResetCollision

func (o *vectorOperator) newManyToManyMatchErrorOnLowCardSide(originalSampleId, duplicateSampleId uint64) error {
	side := rhBinOpSide
	labels := o.rhsSampleIDs

	if o.matching.Card == parser.CardOneToMany {
		side = lhBinOpSide
		labels = o.lhsSampleIDs
	}
	return newManyToManyMatchError(o.matching, labels[duplicateSampleId], labels[originalSampleId], side)
}

func (o *vectorOperator) newImplicitManyToOneError() error {
	return errors.New("multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)")
}

func (o *vectorOperator) includedLabelsHash(lset labels.Labels, b *labels.ScratchBuilder) uint64 {
	b.Reset()
	for _, name := range o.matching.Include {
		if v := lset.Get(name); v != "" {
			b.Add(name, v)
		}
	}
	b.Sort()
	return b.Labels().Hash()
}

func (o *vectorOperator) initJoinTables(highCardSide, lowCardSide []labels.Labels) {
	var (
		joinBucketsByHash     = make(map[uint64]*joinBucket)
		lcJoinBuckets         = make([]*joinBucket, len(lowCardSide))
		hcJoinBuckets         = make([]*joinBucket, len(highCardSide))
		lcHashToSeriesIDs     = make(map[uint64][]uint64, len(lowCardSide))
		lcSampleIdToSignature = make([]uint64, len(lowCardSide))
		hcSampleIdToSignature = make([]uint64, len(highCardSide))
	)

	// initialize join bucket mappings
	for i := range lowCardSide {
		sig := o.sigFunc(lowCardSide[i])
		lcSampleIdToSignature[i] = sig
		lcHashToSeriesIDs[sig] = append(lcHashToSeriesIDs[sig], uint64(i))
		if jb, ok := joinBucketsByHash[sig]; ok {
			lcJoinBuckets[i] = jb
		} else {
			jb := joinBucket{ats: math.MinInt64, bts: math.MinInt64}
			joinBucketsByHash[sig] = &jb
			lcJoinBuckets[i] = &jb
		}
	}
	for i := range highCardSide {
		sig := o.sigFunc(highCardSide[i])
		hcSampleIdToSignature[i] = sig
		if jb, ok := joinBucketsByHash[sig]; ok {
			hcJoinBuckets[i] = jb
		} else {
			jb := joinBucket{ats: math.MinInt64, bts: math.MinInt64}
			joinBucketsByHash[sig] = &jb
			hcJoinBuckets[i] = &jb
		}
	}

	// initialize series
	h := &joinHelper{seen: make(map[uint64]int)}
	hcOutputBase := make([]uint64, len(highCardSide))
	switch o.opType {
	case parser.LAND:
		// "and" can only have matches if lhs and rhs have collision, so we only need to populate
		// the output index for lhs series that have corresponding hash collision
		for i := range highCardSide {
			if len(lcHashToSeriesIDs[hcSampleIdToSignature[i]]) == 0 {
				continue
			}
			hcOutputBase[i] = uint64(h.append(highCardSide[i]))
		}
	case parser.LOR:
		for i := range highCardSide {
			hcOutputBase[i] = uint64(h.append(highCardSide[i]))
		}
		lcOutputBase := make([]uint64, len(lowCardSide))
		for i := range lowCardSide {
			lcOutputBase[i] = uint64(h.append(lowCardSide[i]))
		}
		o.lcOutputBase = lcOutputBase
	case parser.LUNLESS:
		for i := range highCardSide {
			hcOutputBase[i] = uint64(h.append(highCardSide[i]))
		}
	default:
		// rank low card series sharing a signature by their distinct included
		// labels (a single rank 0 without includes).
		b := labels.NewBuilder(labels.EmptyLabels())
		lcOutputOffset := make([]uint64, len(lowCardSide))
		rankByHashBySig := make(map[uint64]map[uint64]uint64, len(lcHashToSeriesIDs))
		repsBySig := make(map[uint64][]uint64, len(lcHashToSeriesIDs))
		var includeLabels labels.ScratchBuilder
		for i := range lowCardSide {
			sig := lcSampleIdToSignature[i]
			rankByHash, ok := rankByHashBySig[sig]
			if !ok {
				rankByHash = make(map[uint64]uint64)
				rankByHashBySig[sig] = rankByHash
			}
			includeHash := o.includedLabelsHash(lowCardSide[i], &includeLabels)
			rank, ok := rankByHash[includeHash]
			if !ok {
				rank = uint64(len(repsBySig[sig]))
				rankByHash[includeHash] = rank
				repsBySig[sig] = append(repsBySig[sig], uint64(i))
			}
			lcOutputOffset[i] = rank
		}

		// The result labels of a pair are the high card labels without the
		// included ones, which the low card series of the rank then sets.
		// High card series of a match group that are the same without their
		// included labels therefore give the same results, and share a
		// contiguous block of pairs, one per rank. Within a match group,
		// distinct pairs give distinct result labels.
		var (
			pairOutput []uint64
			blocks     = make(map[[2]uint64]uint64)
			// Whether a block has several high card series, and an output
			// several pairs.
			sharedBlocks  bool
			outputPairs   []uint32
			sharedOutputs bool
		)
		for i := range highCardSide {
			sig := hcSampleIdToSignature[i]
			reps, ok := repsBySig[sig]
			if !ok {
				continue
			}
			base := o.resultMetric(b, highCardSide[i], labels.EmptyLabels())
			key := [2]uint64{sig, base.Hash()}
			if block, ok := blocks[key]; ok {
				hcOutputBase[i] = block
				sharedBlocks = true
				continue
			}
			hcOutputBase[i] = uint64(len(pairOutput))
			blocks[key] = hcOutputBase[i]
			for _, lc := range reps {
				ls := base
				if len(o.matching.Include) > 0 {
					ls = o.resultMetric(b, highCardSide[i], lowCardSide[lc])
				}
				out := h.append(ls)
				if out == len(outputPairs) {
					outputPairs = append(outputPairs, 0)
				}
				if outputPairs[out]++; outputPairs[out] > 1 {
					sharedOutputs = true
				}
				pairOutput = append(pairOutput, uint64(out))
			}
		}
		if sharedBlocks && o.matching.Card != parser.CardOneToOne {
			o.pairTs = newStepTable(len(pairOutput))
		}
		if sharedOutputs {
			o.outputTs = newStepTable(len(h.ls))
		}
		o.lcOutputOffset = lcOutputOffset
		o.pairOutput = pairOutput
	}
	o.series = h.ls
	o.hcOutputBase = hcOutputBase
	o.lcJoinBuckets = lcJoinBuckets
	o.hcJoinBuckets = hcJoinBuckets
}

// checkUniqueMatch returns an error if, at step ts, pair p of join bucket jp
// is not a unique match. Like Prometheus, one-to-one matching allows a single
// pair per match group, and with group_left or group_right the grouping labels
// must ensure the pairs of a match group give distinct result labels: as
// distinct pairs of a match group do, two high card series must not match
// with the same pair.
func (o *vectorOperator) checkUniqueMatch(jp *joinBucket, p uint64, ts int64) error {
	if o.matching.Card == parser.CardOneToOne {
		// Hash collisions on the high card side are expected except if a one-to-one
		// matching was requested and we have an implicit many-to-one match instead.
		if jp.bts == ts {
			return o.newImplicitManyToOneError()
		}
		jp.bts = ts
		return nil
	}
	if o.pairTs == nil {
		return nil
	}
	if o.pairTs[p] == ts {
		return errors.New("multiple matches for labels: grouping labels must ensure unique matches")
	}
	o.pairTs[p] = ts
	return nil
}

// output returns the output series of pair p, which has a result at step ts.
// Like Prometheus, a step must not have two results with the same labels:
// unique matches ensure it within a match group, but distinct match groups
// may give the same labels. output sets duplicate when they do.
func (o *vectorOperator) output(p uint64, ts int64, duplicate *bool) uint64 {
	out := o.pairOutput[p]
	if o.outputTs != nil {
		if o.outputTs[out] == ts {
			*duplicate = true
		}
		o.outputTs[out] = ts
	}
	return out
}

// newStepTable returns n steps that come before any timestamp.
func newStepTable(n int) []int64 {
	t := make([]int64, n)
	for i := range t {
		t[i] = math.MinInt64
	}
	return t
}

type joinHelper struct {
	seen map[uint64]int
	ls   []labels.Labels
	n    int
}

func (h *joinHelper) append(ls labels.Labels) int {
	hash := ls.Hash()
	if n, ok := h.seen[hash]; ok {
		return n
	}
	h.ls = append(h.ls, ls)
	h.seen[hash] = h.n
	h.n++

	return h.n - 1
}

func (o *vectorOperator) resultMetric(b *labels.Builder, highCard, lowCard labels.Labels) labels.Labels {
	base := highCard
	if shouldDropMetricName(o.opType, o.returnBool) {
		base = base.DropReserved(schema.IsMetadataLabel)
	}
	b.Reset(base)

	if o.matching.Card == parser.CardOneToOne {
		if o.matching.On {
			b.Keep(o.matching.MatchingLabels...)
		} else {
			// Del counts against the output size estimate whether or not the label
			// is there, so only delete the ones that are.
			for _, ln := range o.matching.MatchingLabels {
				if base.Has(ln) {
					b.Del(ln)
				}
			}
		}
	}
	for _, ln := range o.matching.Include {
		if v := lowCard.Get(ln); v != "" {
			b.Set(ln, v)
		} else if base.Has(ln) {
			b.Del(ln)
		}
	}
	return b.Labels()
}

func signatureFunc(on bool, names ...string) func(labels.Labels) uint64 {
	b := make([]byte, 256)
	if on {
		slices.Sort(names)
		return func(lset labels.Labels) uint64 {
			return xxhash.Sum64(lset.BytesWithLabels(b, names...))
		}
	}
	// Like __name__, the __type__ and __unit__ metadata labels never take part in matching.
	names = append([]string{labels.MetricName, prommodel.MetricTypeLabel, prommodel.MetricUnitLabel}, names...)
	slices.Sort(names)
	return func(lset labels.Labels) uint64 {
		return xxhash.Sum64(lset.BytesWithoutLabels(b, names...))
	}
}
