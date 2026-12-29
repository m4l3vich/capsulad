package wakeword

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"sort"
	"sync"
)

// TrainingExample is one classifier window. Features is ContextFrames*EmbeddingDim
// float32 values (time-major embeddings). Callers build it as a view into an
// immutable embedding stream: the optimizer never copies feature windows.
type TrainingExample struct {
	Features []float32
	Positive bool
}

// FitOptions tunes FitClassifier. Zero values select the defaults: 30 epochs,
// batch size 32, learning rate 0.003, positive weight 1, the whole negative
// pool for the random draw, and no hard-negative add-on.
type FitOptions struct {
	Seed         uint64
	Epochs       int
	BatchSize    int
	LearningRate float64
	// RandomNegativesPerEpoch is how many negatives each epoch draws uniformly
	// without replacement from the whole pool. The draw is fresh every epoch, so
	// coverage never depends on an earlier selection. Zero (or a value above the
	// pool size) selects the whole pool.
	RandomNegativesPerEpoch int
	// HardNegativesPerEpoch adds a separate set of the currently highest-scoring
	// negatives on top of the random draw; it never replaces random coverage.
	// The set is refreshed every miningInterval epochs. Zero disables the add-on.
	// The effective size is capped by the number of distinct windows and by
	// miningPoolCap.
	HardNegativesPerEpoch int
	// NegativePool tells the miner which positions of negatives are distinct
	// windows. The zero value treats every position as distinct. Enrollment
	// repeats its local block to balance it against the corpus, so without the
	// shape one local window would be addressable thousands of times.
	NegativePool   NegativePoolShape
	PositiveWeight float64
	// CosineDecay anneals the learning rate along a cosine curve down to 5% of
	// LearningRate over the training epochs.
	CosineDecay bool
	// GradClip bounds the global L2 gradient norm before each Adam step.
	// Zero disables clipping.
	GradClip float64
	// EMADecay enables exponential moving averaging of weights across optimizer
	// steps (in (0, 1)); the smoothed weights are written to model on completion.
	EMADecay float64
	// FeatureNoise adds zero-mean Gaussian noise with this standard deviation to
	// input embeddings during training.
	FeatureNoise float64
	// ChannelScaleJitter multiplies each embedding channel by a uniform random
	// factor in [1-ChannelScaleJitter, 1+ChannelScaleJitter] per example.
	ChannelScaleJitter float64
	// TimeMaskProb is the probability of zeroing one random time step in a
	// training window (SpecAugment-style temporal dropout).
	TimeMaskProb float64
	// HardBatchFrac and HardBatchBoost implement in-batch hard-negative
	// upweighting (OHEM): the top HardBatchFrac fraction of highest-scoring
	// negatives in each minibatch have their loss weight multiplied by
	// HardBatchBoost (> 1).
	HardBatchFrac  float64
	HardBatchBoost float64
	// WeightDecay overrides the default L2 regularization strength (l2Decay)
	// when > 0. Higher decay keeps the small head's logits from saturating.
	WeightDecay float64
	// LabelSmoothing softens binary cross-entropy targets from {0, 1} to
	// {s, 1-s} for s in [0, 0.25), preventing overconfident logit explosion.
	LabelSmoothing float64
	// Progress is called once per epoch with a 1-based epoch number and the
	// weighted binary cross-entropy over that epoch.
	Progress func(epoch int, loss float64)
}

const (
	defaultFitEpochs       = 30
	defaultFitBatchSize    = 32
	defaultFitLearningRate = 0.003

	// l2Decay keeps the small network's weights bounded; it applies to the
	// weight matrices, not to biases.
	l2Decay = 1e-4

	adamBeta1   = 0.9
	adamBeta2   = 0.999
	adamEpsilon = 1e-8

	// Hard-negative mining re-evaluates the pool every miningInterval epochs
	// and keeps a bounded amount of work: at most miningPoolCap distinct
	// windows are scored, on at most miningWorkerCap goroutines. Windows are
	// views, so the extra memory is one score per candidate plus one bit per
	// canonical window when the sample is capped.
	miningInterval  = 5
	miningPoolCap   = 131072
	miningWorkerCap = 4

	// miningSeedSalt derives the per-round sampling stream from the training
	// seed. Each mining round gets its own stream so the sampled slice of the
	// pool changes, while the same seed still reproduces the whole run.
	miningSeedSalt = 0xa0761d6478bd642f
)

// FitClassifier trains model in place with minibatch Adam over weighted binary
// cross-entropy and L2 decay. It is deterministic for a given model, data,
// seed, and options. The model is replaced only after a complete successful
// run: cancellation or an error leaves the caller's model untouched.
//
// Each epoch trains on every positive plus RandomNegativesPerEpoch negatives
// drawn fresh and uniformly without replacement from the whole pool, so broad
// negative coverage is renewed every epoch instead of persisting from a single
// pre-selection. A separate hard set of HardNegativesPerEpoch distinct windows
// is added on top (overlap with the random draw is allowed, because the set is
// extra exposure) and refreshed every miningInterval epochs from the currently
// highest-scoring windows of a seeded sample over the pool's canonical windows.
// Mining never replaces the random draw, and a duplicated view of one window
// can occupy at most one hard slot and one sampled position per round.
func FitClassifier(ctx context.Context, model *Classifier, positives, negatives []TrainingExample, opts FitOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if model == nil {
		return errors.New("wakeword: FitClassifier: nil model")
	}
	if err := model.Validate(); err != nil {
		return err
	}
	if len(positives) == 0 {
		return errors.New("wakeword: FitClassifier: no positive examples")
	}
	if err := checkExamples("positives", positives); err != nil {
		return err
	}
	if err := checkExamples("negatives", negatives); err != nil {
		return err
	}
	epochs := opts.Epochs
	if epochs <= 0 {
		epochs = defaultFitEpochs
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultFitBatchSize
	}
	learningRate := opts.LearningRate
	if learningRate <= 0 {
		learningRate = defaultFitLearningRate
	}
	if math.IsNaN(learningRate) || math.IsInf(learningRate, 0) {
		return fmt.Errorf("wakeword: FitClassifier: learning rate %v is not finite", learningRate)
	}
	positiveWeight := opts.PositiveWeight
	if positiveWeight <= 0 {
		positiveWeight = 1
	}
	if math.IsNaN(positiveWeight) || math.IsInf(positiveWeight, 0) {
		return fmt.Errorf("wakeword: FitClassifier: positive weight %v is not finite", positiveWeight)
	}
	if err := checkFitRegularization(opts); err != nil {
		return err
	}
	weightDecay := opts.WeightDecay
	if weightDecay <= 0 {
		weightDecay = l2Decay
	}
	labelSmooth := opts.LabelSmoothing
	randomPerEpoch := opts.RandomNegativesPerEpoch
	if randomPerEpoch <= 0 || randomPerEpoch > len(negatives) {
		randomPerEpoch = len(negatives)
	}
	hardPerEpoch := opts.HardNegativesPerEpoch
	if hardPerEpoch < 0 {
		hardPerEpoch = 0
	}
	poolWidth := opts.NegativePool.width(len(negatives))
	if hardPerEpoch > poolWidth {
		hardPerEpoch = poolWidth
	}
	if hardPerEpoch > miningPoolCap {
		hardPerEpoch = miningPoolCap
	}

	trained := cloneClassifier(model)
	rng := rand.New(rand.NewPCG(opts.Seed, opts.Seed^0x9e3779b97f4a7c15))
	grads := newGradients()
	moments := newAdamMoments()
	var ema *emaWeights
	if opts.EMADecay > 0 {
		ema = newEMAWeights()
	}
	// One reusable index range and order slice: every epoch reshuffles the same
	// backing arrays instead of allocating new sampling buffers.
	indexRange := make([]int, 0, len(negatives))
	order := make([]int, 0, len(positives)+randomPerEpoch+hardPerEpoch)
	batchWeights := make([]float64, batchSize)
	type negScoreSlot struct {
		pos   int
		score float64
	}
	var negSlots []negScoreSlot
	useOHEM := opts.HardBatchFrac > 0 && opts.HardBatchBoost > 1
	if useOHEM {
		negSlots = make([]negScoreSlot, 0, batchSize)
	}
	useFeatureAug := opts.FeatureNoise > 0 || opts.ChannelScaleJitter > 0 || opts.TimeMaskProb > 0
	var channelScales [EmbeddingDim]float64
	var hard []int
	var scratch networkScratch
	step := 0
	miningRound := 0
	// Wait until after 2 warmup epochs before the first hard-negative mine so
	// mining scores a real decision boundary instead of random initial weights.
	firstMineEpoch := min(3, epochs)

	for epoch := 1; epoch <= epochs; epoch++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if hardPerEpoch > 0 && (epoch == firstMineEpoch || (epoch > firstMineEpoch && (epoch-firstMineEpoch)%miningInterval == 0)) {
			// A per-round stream keeps the sampled slice of the pool changing
			// between rounds and stays reproducible from the training seed.
			miningRNG := rand.New(rand.NewPCG(opts.Seed^miningSeedSalt, uint64(miningRound)))
			miningRound++
			hard = mineHardNegatives(ctx, trained, negatives, opts.NegativePool, miningRNG, hardPerEpoch)
			if err := ctx.Err(); err != nil {
				return err
			}
		}

		epochLR := learningRate
		if opts.CosineDecay && epochs > 1 {
			progress := float64(epoch-1) / float64(epochs-1)
			epochLR = learningRate * (0.05 + 0.95*0.5*(1+math.Cos(math.Pi*progress)))
		}

		indexRange = fillNegativeIndices(indexRange, len(negatives))
		random := sampleNegativeIndices(indexRange, randomPerEpoch, rng)
		order = order[:0]
		for i := range positives {
			order = append(order, i)
		}
		for _, index := range random {
			order = append(order, -(index + 1))
		}
		for _, index := range hard {
			order = append(order, -(index + 1))
		}
		shuffleIndices(order, rng)

		var lossSum, weightSum float64
		for start := 0; start < len(order); start += batchSize {
			end := min(start+batchSize, len(order))
			batch := order[start:end]

			for n, code := range batch {
				batchWeights[n] = exampleWeight(code, positiveWeight)
			}
			if useOHEM {
				negSlots = negSlots[:0]
				for n, code := range batch {
					if code >= 0 {
						continue
					}
					ex := trainingExample(code, positives, negatives)
					negSlots = append(negSlots, negScoreSlot{pos: n, score: trained.forward(ex.Features, &scratch)})
				}
				if k := int(math.Ceil(float64(len(negSlots)) * opts.HardBatchFrac)); k > 0 && len(negSlots) > 0 {
					sort.Slice(negSlots, func(a, b int) bool {
						if negSlots[a].score != negSlots[b].score {
							return negSlots[a].score > negSlots[b].score
						}
						return negSlots[a].pos < negSlots[b].pos
					})
					if k > len(negSlots) {
						k = len(negSlots)
					}
					for i := range k {
						batchWeights[negSlots[i].pos] *= opts.HardBatchBoost
					}
				}
			}

			batchWeight := 0.0
			for n := range batch {
				batchWeight += batchWeights[n]
			}
			if batchWeight <= 0 {
				continue
			}
			var batchLoss float64
			for n, code := range batch {
				if n%64 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				ex := trainingExample(code, positives, negatives)
				if useFeatureAug {
					ex.Features = augmentEmbeddingWindow(ex.Features, scratch.augInput[:], &channelScales, rng, opts)
				}
				weight := batchWeights[n]
				p := accumulateGradientWithSmooth(trained, ex, weight, labelSmooth, &scratch, grads)
				batchLoss += weight * smoothedBinaryCrossEntropy(p, ex.Positive, labelSmooth)
			}
			lossSum += batchLoss
			weightSum += batchWeight

			scaleGradients(grads, 1/batchWeight)
			addL2Gradients(trained, grads, weightDecay)
			if opts.GradClip > 0 {
				clipGradients(grads, opts.GradClip)
			}
			step++
			bc1 := 1 - math.Pow(adamBeta1, float64(step))
			bc2 := 1 - math.Pow(adamBeta2, float64(step))
			applyAdam(trained, grads, moments, bc1, bc2, epochLR)
			if ema != nil {
				ema.update(trained, opts.EMADecay, step == 1)
			}
			resetGradients(grads)
		}

		if opts.Progress != nil {
			loss := 0.0
			if weightSum > 0 {
				loss = lossSum / weightSum
			}
			opts.Progress(epoch, loss)
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if ema != nil && step > 0 {
		ema.applyTo(trained)
	}
	if err := trained.Validate(); err != nil {
		return err
	}
	model.W1, model.B1 = trained.W1, trained.B1
	model.W2, model.B2 = trained.W2, trained.B2
	model.W3, model.B3 = trained.W3, trained.B3
	return nil
}

func checkExamples(name string, examples []TrainingExample) error {
	for i := range examples {
		if n := len(examples[i].Features); n != ContextFrames*EmbeddingDim {
			return fmt.Errorf("wakeword: FitClassifier: %s[%d] has %d features, want %d",
				name, i, n, ContextFrames*EmbeddingDim)
		}
	}
	return nil
}

func exampleWeight(code int, positiveWeight float64) float64 {
	if code >= 0 {
		return positiveWeight
	}
	return 1
}

// trainingExample selects an example by its encoded position. The slice it came
// from is the authoritative label: the Positive flag is derived here rather than
// trusted, so a caller that leaves the redundant field at its zero value cannot
// silently train positives as negatives.
func trainingExample(code int, positives, negatives []TrainingExample) TrainingExample {
	if code >= 0 {
		ex := positives[code]
		ex.Positive = true
		return ex
	}
	ex := negatives[-code-1]
	ex.Positive = false
	return ex
}

// fillNegativeIndices resets dst to the identity range 0..n-1 in the existing
// backing array. Reusing the caller's buffer keeps the per-epoch draw free of
// allocations.
func fillNegativeIndices(dst []int, n int) []int {
	if cap(dst) < n {
		dst = make([]int, n)
	} else {
		dst = dst[:n]
	}
	for i := range dst {
		dst[i] = i
	}
	return dst
}

// sampleNegativeIndices chooses k distinct positions by partially shuffling
// indices in place. The returned slice aliases indices and stays valid until
// the caller refills it. k is clamped to the range length.
func sampleNegativeIndices(indices []int, k int, rng *rand.Rand) []int {
	if k >= len(indices) {
		return indices
	}
	for i := range k {
		j := i + rng.IntN(len(indices)-i)
		indices[i], indices[j] = indices[j], indices[i]
	}
	return indices[:k]
}

func shuffleIndices(order []int, rng *rand.Rand) {
	for i := len(order) - 1; i > 0; i-- {
		j := rng.IntN(i + 1)
		order[i], order[j] = order[j], order[i]
	}
}

// NegativePoolShape describes how a negative-pool slice aliases canonical
// windows. Enrollment balances the user's local room/speech/false windows
// against the corpus by repeating the local block, so one local window can
// occupy thousands of positions. Positions below Canonical are the distinct
// windows themselves; every later position is a repeated view of the
// Canonical-RepeatSpan .. Canonical-1 block. The shape carries identity only:
// it adds no per-window storage and copies no features. The zero value means
// every position is a distinct window.
type NegativePoolShape struct {
	Canonical  int
	RepeatSpan int
}

// width returns the number of distinct windows in a pool of length n.
func (s NegativePoolShape) width(n int) int {
	if s.Canonical <= 0 || s.RepeatSpan <= 0 {
		return n
	}
	return min(s.Canonical, n)
}

// mineHardNegatives scores a bounded sample of the pool's canonical windows
// with the current weights and returns up to k distinct canonical indices,
// highest score first. Repeated views of one window are addressable once, so
// duplicates can neither take several hard slots nor consume the sampled
// budget that other windows need; k is capped by the number of distinct
// windows. The sample is drawn with the supplied seeded stream over canonical
// indices, so the choice depends only on (pool shape, seed) and the same run
// reproduces on every platform. It scores at most miningPoolCap windows on at
// most miningWorkerCap goroutines, and the whole range when it is small enough
// to fit. The hard set is additive: it is never mixed with the fresh random
// draw and never replaces random coverage. Cancellation stops scoring early and
// returns no selection.
func mineHardNegatives(ctx context.Context, m *Classifier, negatives []TrainingExample, shape NegativePoolShape, rng *rand.Rand, k int) []int {
	if k <= 0 || len(negatives) == 0 || ctx.Err() != nil {
		return nil
	}
	canonical := shape.width(len(negatives))
	if canonical <= 0 {
		return nil
	}
	if k > canonical {
		k = canonical
	}
	candidates := canonicalCandidates(canonical, miningPoolCap, rng)
	if k > len(candidates) {
		k = len(candidates)
	}
	type scoredNegative struct {
		index int
		score float64
	}
	pool := make([]scoredNegative, len(candidates))
	for i, index := range candidates {
		pool[i].index = index
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > miningWorkerCap {
		workers = miningWorkerCap
	}
	if workers < 1 {
		workers = 1
	}
	chunk := (len(pool) + workers - 1) / workers
	var wg sync.WaitGroup
	for w := range workers {
		lo := w * chunk
		hi := min(lo+chunk, len(pool))
		if lo >= hi {
			break
		}
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			var scratch networkScratch
			for i := lo; i < hi; i++ {
				if ctx.Err() != nil {
					return
				}
				pool[i].score = m.forward(negatives[pool[i].index].Features, &scratch)
			}
		}(lo, hi)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}

	sort.Slice(pool, func(a, b int) bool {
		if pool[a].score != pool[b].score {
			return pool[a].score > pool[b].score
		}
		return pool[a].index < pool[b].index
	})
	selected := make([]int, k)
	for i := range selected {
		selected[i] = pool[i].index
	}
	return selected
}

// canonicalCandidates chooses the canonical windows to score: the whole range
// when it fits under the cap, otherwise a seeded uniform sample of distinct
// indices. Sampling canonical indices instead of pool positions keeps every
// source equally likely regardless of how many repeated views it has, and a
// bitmap keeps the extra memory at one bit per canonical window. The draw is a
// pure function of (canonical, rng), so it is reproducible across platforms.
func canonicalCandidates(canonical, limit int, rng *rand.Rand) []int {
	if canonical <= limit {
		out := make([]int, canonical)
		for i := range out {
			out[i] = i
		}
		return out
	}
	seen := make([]uint64, (canonical+63)/64)
	out := make([]int, 0, limit)
	for len(out) < limit {
		index := rng.IntN(canonical)
		word, bit := index/64, uint64(1)<<(index%64)
		if seen[word]&bit != 0 {
			continue
		}
		seen[word] |= bit
		out = append(out, index)
	}
	// Ascending order makes the scored workload cache-friendly and the
	// candidate order independent of the draw order; ranking is by score.
	sort.Ints(out)
	return out
}

func binaryCrossEntropy(p float64, positive bool) float64 {
	return smoothedBinaryCrossEntropy(p, positive, 0)
}

func smoothedBinaryCrossEntropy(p float64, positive bool, smooth float64) float64 {
	const eps = 1e-12
	target := smooth
	if positive {
		target = 1 - smooth
	}
	loss := 0.0
	if target > 0 {
		loss -= target * math.Log(max(p, eps))
	}
	if target < 1 {
		loss -= (1 - target) * math.Log(max(1-p, eps))
	}
	return loss
}

// gradients holds one float64 accumulator per parameter. Accumulating in
// float64 keeps a batch of small updates from rounding to nothing in float32.
type gradients struct {
	w1, b1, w2, b2, w3 []float64
	b3                 float64
}

func newGradients() *gradients {
	return &gradients{
		w1: make([]float64, ProjectionWidth*EmbeddingDim),
		b1: make([]float64, ProjectionWidth),
		w2: make([]float64, HiddenWidth*projectionInputs),
		b2: make([]float64, HiddenWidth),
		w3: make([]float64, HiddenWidth),
	}
}

func resetGradients(g *gradients) {
	clear(g.w1)
	clear(g.b1)
	clear(g.w2)
	clear(g.b2)
	clear(g.w3)
	g.b3 = 0
}

func scaleGradients(g *gradients, scale float64) {
	for i := range g.w1 {
		g.w1[i] *= scale
	}
	for i := range g.b1 {
		g.b1[i] *= scale
	}
	for i := range g.w2 {
		g.w2[i] *= scale
	}
	for i := range g.b2 {
		g.b2[i] *= scale
	}
	for i := range g.w3 {
		g.w3[i] *= scale
	}
	g.b3 *= scale
}

func addL2Gradients(m *Classifier, g *gradients, decay float64) {
	for i, w := range m.W1 {
		g.w1[i] += decay * float64(w)
	}
	for i, w := range m.W2 {
		g.w2[i] += decay * float64(w)
	}
	for i, w := range m.W3 {
		g.w3[i] += decay * float64(w)
	}
}

// accumulateGradient performs the forward pass and one backward pass for an
// example, adds the gradients, and returns the forward probability for the
// epoch loss.
func accumulateGradient(m *Classifier, ex TrainingExample, positiveWeight float64, s *networkScratch, g *gradients) float64 {
	weight := 1.0
	if ex.Positive {
		weight = positiveWeight
	}
	return accumulateGradientWithSmooth(m, ex, weight, 0, s, g)
}

func accumulateGradientWithSmooth(m *Classifier, ex TrainingExample, weight, smooth float64, s *networkScratch, g *gradients) float64 {
	p := m.forward(ex.Features, s)
	target := smooth
	if ex.Positive {
		target = 1 - smooth
	}
	dz := (p - target) * weight

	// Output layer and hidden-layer derivative.
	g.b3 += dz
	for j := range HiddenWidth {
		g.w3[j] += dz * s.hidden[j]
		dh := dz * float64(m.W3[j])
		if s.hiddenPre[j] <= 0 {
			dh = 0
		}
		s.dHidden[j] = dh
		g.b2[j] += dh
		if dh != 0 {
			dst := g.w2[j*projectionInputs : (j+1)*projectionInputs]
			for k := range projectionInputs {
				dst[k] += dh * s.proj[k]
			}
		}
	}
	// Back through the flattening into each projected time step using contiguous
	// row-major reads of W2, skipping dead hidden units once per unit.
	clear(s.dProj[:])
	for j := range HiddenWidth {
		dh := s.dHidden[j]
		if dh == 0 {
			continue
		}
		row := m.W2[j*projectionInputs : (j+1)*projectionInputs]
		for k := range projectionInputs {
			s.dProj[k] += float64(row[k]) * dh
		}
	}
	for k := range projectionInputs {
		if s.proj[k] <= 0 {
			s.dProj[k] = 0
		}
	}
	for t := range ContextFrames {
		base := t * EmbeddingDim
		for c := range ProjectionWidth {
			dp := s.dProj[t*ProjectionWidth+c]
			if dp == 0 {
				continue
			}
			g.b1[c] += dp
			dst := g.w1[c*EmbeddingDim : (c+1)*EmbeddingDim]
			for i := range EmbeddingDim {
				dst[i] += dp * float64(ex.Features[base+i])
			}
		}
	}
	return p
}

type adamMoments struct {
	m1, v1   []float64
	m2, v2   []float64
	m3, v3   []float64
	mb1, vb1 []float64
	mb2, vb2 []float64
	mb3, vb3 float64
}

func newAdamMoments() *adamMoments {
	return &adamMoments{
		m1:  make([]float64, ProjectionWidth*EmbeddingDim),
		v1:  make([]float64, ProjectionWidth*EmbeddingDim),
		m2:  make([]float64, HiddenWidth*projectionInputs),
		v2:  make([]float64, HiddenWidth*projectionInputs),
		m3:  make([]float64, HiddenWidth),
		v3:  make([]float64, HiddenWidth),
		mb1: make([]float64, ProjectionWidth),
		vb1: make([]float64, ProjectionWidth),
		mb2: make([]float64, HiddenWidth),
		vb2: make([]float64, HiddenWidth),
	}
}

func adamUpdate(weights []float32, grad, m, v []float64, bc1, bc2, lr float64) {
	for i := range weights {
		g := grad[i]
		m[i] = adamBeta1*m[i] + (1-adamBeta1)*g
		v[i] = adamBeta2*v[i] + (1-adamBeta2)*g*g
		step := lr * (m[i] / bc1) / (math.Sqrt(v[i]/bc2) + adamEpsilon)
		weights[i] = float32(float64(weights[i]) - step)
	}
}

func applyAdam(m *Classifier, g *gradients, a *adamMoments, bc1, bc2, lr float64) {
	adamUpdate(m.W1, g.w1, a.m1, a.v1, bc1, bc2, lr)
	adamUpdate(m.B1, g.b1, a.mb1, a.vb1, bc1, bc2, lr)
	adamUpdate(m.W2, g.w2, a.m2, a.v2, bc1, bc2, lr)
	adamUpdate(m.B2, g.b2, a.mb2, a.vb2, bc1, bc2, lr)
	adamUpdate(m.W3, g.w3, a.m3, a.v3, bc1, bc2, lr)

	a.mb3 = adamBeta1*a.mb3 + (1-adamBeta1)*g.b3
	a.vb3 = adamBeta2*a.vb3 + (1-adamBeta2)*g.b3*g.b3
	m.B3 = float32(float64(m.B3) - lr*(a.mb3/bc1)/(math.Sqrt(a.vb3/bc2)+adamEpsilon))
}

func cloneClassifier(m *Classifier) *Classifier {
	c := *m
	c.W1 = slices.Clone(m.W1)
	c.B1 = slices.Clone(m.B1)
	c.W2 = slices.Clone(m.W2)
	c.B2 = slices.Clone(m.B2)
	c.W3 = slices.Clone(m.W3)
	c.Trained = nil
	return &c
}

func checkFitRegularization(opts FitOptions) error {
	finiteNonNeg := func(name string, v float64) error {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("wakeword: FitClassifier: %s %v must be finite and non-negative", name, v)
		}
		return nil
	}
	for _, pair := range []struct {
		name string
		val  float64
	}{
		{"grad clip", opts.GradClip},
		{"feature noise", opts.FeatureNoise},
		{"channel scale jitter", opts.ChannelScaleJitter},
		{"time mask prob", opts.TimeMaskProb},
		{"ema decay", opts.EMADecay},
		{"hard batch frac", opts.HardBatchFrac},
		{"hard batch boost", opts.HardBatchBoost},
		{"weight decay", opts.WeightDecay},
		{"label smoothing", opts.LabelSmoothing},
	} {
		if err := finiteNonNeg(pair.name, pair.val); err != nil {
			return err
		}
	}
	if opts.TimeMaskProb > 1 {
		return fmt.Errorf("wakeword: FitClassifier: time mask prob %v must be in [0,1]", opts.TimeMaskProb)
	}
	if opts.EMADecay >= 1 {
		return fmt.Errorf("wakeword: FitClassifier: ema decay %v must be in [0,1)", opts.EMADecay)
	}
	if opts.HardBatchFrac > 1 {
		return fmt.Errorf("wakeword: FitClassifier: hard batch frac %v must be in [0,1]", opts.HardBatchFrac)
	}
	if opts.LabelSmoothing >= 0.25 {
		return fmt.Errorf("wakeword: FitClassifier: label smoothing %v must be in [0,0.25)", opts.LabelSmoothing)
	}
	return nil
}

// augmentEmbeddingWindow applies per-example embedding-space regularization
// (channel scaling, zero-mean variance-matched jitter, and occasional
// single-frame time masking) into dst so training allocates nothing per example.
func augmentEmbeddingWindow(src, dst []float32, scales *[EmbeddingDim]float64, rng *rand.Rand, opts FitOptions) []float32 {
	jitter := opts.ChannelScaleJitter
	noiseScale := opts.FeatureNoise * math.Sqrt(3)
	if jitter > 0 {
		for i := range EmbeddingDim {
			scales[i] = 1 + (rng.Float64()*2-1)*jitter
		}
	}
	maskStep := -1
	if opts.TimeMaskProb > 0 && rng.Float64() < opts.TimeMaskProb {
		maskStep = rng.IntN(ContextFrames)
	}
	for t := range ContextFrames {
		base := t * EmbeddingDim
		if t == maskStep {
			clear(dst[base : base+EmbeddingDim])
			continue
		}
		for i := range EmbeddingDim {
			v := float64(src[base+i])
			if jitter > 0 {
				v *= scales[i]
			}
			if noiseScale > 0 {
				v += (rng.Float64()*2 - 1) * noiseScale
			}
			dst[base+i] = float32(v)
		}
	}
	return dst
}

// clipGradients bounds the global L2 norm of g to maxNorm.
func clipGradients(g *gradients, maxNorm float64) {
	var sumSq float64
	for _, v := range g.w1 {
		sumSq += v * v
	}
	for _, v := range g.b1 {
		sumSq += v * v
	}
	for _, v := range g.w2 {
		sumSq += v * v
	}
	for _, v := range g.b2 {
		sumSq += v * v
	}
	for _, v := range g.w3 {
		sumSq += v * v
	}
	sumSq += g.b3 * g.b3
	norm := math.Sqrt(sumSq)
	if norm > maxNorm && norm > 0 {
		scaleGradients(g, maxNorm/norm)
	}
}

type emaWeights struct {
	w1, b1, w2, b2, w3 []float64
	b3                 float64
}

func newEMAWeights() *emaWeights {
	return &emaWeights{
		w1: make([]float64, ProjectionWidth*EmbeddingDim),
		b1: make([]float64, ProjectionWidth),
		w2: make([]float64, HiddenWidth*projectionInputs),
		b2: make([]float64, HiddenWidth),
		w3: make([]float64, HiddenWidth),
	}
}

func (e *emaWeights) update(m *Classifier, decay float64, init bool) {
	updateSlice := func(dst []float64, src []float32) {
		if init {
			for i, v := range src {
				dst[i] = float64(v)
			}
			return
		}
		alpha := 1 - decay
		for i, v := range src {
			dst[i] = decay*dst[i] + alpha*float64(v)
		}
	}
	updateSlice(e.w1, m.W1)
	updateSlice(e.b1, m.B1)
	updateSlice(e.w2, m.W2)
	updateSlice(e.b2, m.B2)
	updateSlice(e.w3, m.W3)
	if init {
		e.b3 = float64(m.B3)
	} else {
		e.b3 = decay*e.b3 + (1-decay)*float64(m.B3)
	}
}

func (e *emaWeights) applyTo(m *Classifier) {
	copySlice := func(dst []float32, src []float64) {
		for i, v := range src {
			dst[i] = float32(v)
		}
	}
	copySlice(m.W1, e.w1)
	copySlice(m.B1, e.b1)
	copySlice(m.W2, e.w2)
	copySlice(m.B2, e.b2)
	copySlice(m.W3, e.w3)
	m.B3 = float32(e.b3)
}
