// Package fallback serves a model call from the first of several models
// that answers: Model for chat, ClassifierModel, ImageModel and
// EmbeddingModel for the other kinds.
//
// A call moves to the next model only while ctx is not done and not on a
// context overflow, which the next model would meet too since Info promises
// the smallest window. A chat call also moves on only while the consumer
// has seen nothing of it (see ai/retry): before the first chunk with
// content. A classifier, image or embedding call fails as a whole, before
// any reply, so it may move on after any failure; an image call that timed
// out may still have been generated and billed by the model left behind.
//
// An EmbeddingModel's list must serve one model (say, through two
// providers): vectors of different models are not comparable, and a store
// of vectors would mix them silently.
//
// Each model is sent the request with Model set to its ID, and a chat
// history normalized for its provider (ai.Normalize). Its answer is passed
// on as it is, so the provider and model that answered are reported
// truthfully. When no model answers, the error is the last model's, with
// its result for the unary kinds (a billed failure reports its Usage).
//
// Moving to a model of another provider starts without its prompt cache,
// so the call costs more and starts slower.
//
// To retry a model before moving on, wrap each one:
//
//	fallback.New(retry.Wrap(a, p), retry.Wrap(b, p))
//
// while retry.Wrap(fallback.New(a, b), p) goes through the whole list again
// for each retry. The same holds for retry.WrapClassifier,
// retry.WrapImage and retry.WrapEmbedding.
package fallback

import (
	"cmp"
	"context"
	"errors"
	"iter"

	"github.com/futurenestit/harness/ai"
	"github.com/futurenestit/harness/ai/internal/attempt"
)

// Model is an ai.ChatModel that tries Models in order.
type Model struct {
	Models []ai.ChatModel
	// ShouldSwitch reports whether to try the next model after the model
	// described by from failed with err. Nil means every error: another
	// provider has its own keys, quotas and limits. It is not asked when
	// the call cannot move on (see the package documentation) or after the
	// last model, so it is also where to log a switch.
	ShouldSwitch func(from ai.ModelInfo, err error) bool
}

// New returns a Model that tries models in order.
func New(models ...ai.ChatModel) *Model { return &Model{Models: models} }

var errNoModels = errors.New("fallback: no models")

// Info describes what every model can do, so that no model meets a request
// it cannot take: the smallest ContextWindow and MaxOutput (the kernel
// compacts for the window and asks for MaxOutput tokens), the capabilities
// all of them have, and the highest price of each kind, so that estimates
// do not fall short. Zero sizes are unknown and do not count.
//
// ID and Type are the first model's, the one that normally answers. Provider is the
// models' common provider, or empty when they differ: the kernel then keeps
// the history of every provider, and each model gets it normalized for its
// own.
func (m *Model) Info() ai.ModelInfo { return mergeInfo(m.Models) }

// Stream implements ai.ChatModel. When no model answers, the error is the last
// one's.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if len(m.Models) == 0 {
			yield(ai.Chunk{}, errNoModels)
			return
		}
		for i, target := range m.Models {
			info := target.Info()
			targetReq := req
			targetReq.Model = cmp.Or(info.ID, req.Model)
			targetReq.Messages = ai.Normalize(req.Messages, info.Provider)
			res := attempt.Run(target.Stream(ctx, targetReq), yield)
			if res.Stopped || res.Err == nil {
				return
			}
			canMoveOn := i < len(m.Models)-1 && !res.Sent && ctx.Err() == nil &&
				!errors.Is(res.Err, ai.ErrContextOverflow)
			if !canMoveOn || !shouldSwitch(m.ShouldSwitch, info, res.Err) {
				res.Fail(yield)
				return
			}
		}
	}
}

// ClassifierModel is an ai.ClassifierModel that tries Models in order.
type ClassifierModel struct {
	Models []ai.ClassifierModel
	// ShouldSwitch is as in Model.
	ShouldSwitch func(from ai.ModelInfo, err error) bool
}

// NewClassifierModel returns a ClassifierModel that tries models in order.
func NewClassifierModel(models ...ai.ClassifierModel) *ClassifierModel {
	return &ClassifierModel{Models: models}
}

// Info merges the models' infos as Model.Info does.
func (m *ClassifierModel) Info() ai.ModelInfo { return mergeInfo(m.Models) }

// Classify implements ai.ClassifierModel. When no model answers, the result
// and error are the last one's.
func (m *ClassifierModel) Classify(ctx context.Context, req ai.ClassifierRequest) (ai.ClassifierResult, error) {
	return tryInOrder(ctx, m.Models, m.ShouldSwitch,
		func(target ai.ClassifierModel, info ai.ModelInfo) (ai.ClassifierResult, error) {
			targetReq := req
			targetReq.Model = cmp.Or(info.ID, req.Model)
			return target.Classify(ctx, targetReq)
		})
}

// ImageModel is an ai.ImageModel that tries Models in order.
type ImageModel struct {
	Models []ai.ImageModel
	// ShouldSwitch is as in Model.
	ShouldSwitch func(from ai.ModelInfo, err error) bool
}

// NewImageModel returns an ImageModel that tries models in order.
func NewImageModel(models ...ai.ImageModel) *ImageModel { return &ImageModel{Models: models} }

// Info merges the models' infos as Model.Info does.
func (m *ImageModel) Info() ai.ModelInfo { return mergeInfo(m.Models) }

// Generate implements ai.ImageModel. When no model answers, the result and
// error are the last one's.
func (m *ImageModel) Generate(ctx context.Context, req ai.ImageRequest) (ai.ImageResult, error) {
	return tryInOrder(ctx, m.Models, m.ShouldSwitch,
		func(target ai.ImageModel, info ai.ModelInfo) (ai.ImageResult, error) {
			targetReq := req
			targetReq.Model = cmp.Or(info.ID, req.Model)
			return target.Generate(ctx, targetReq)
		})
}

// EmbeddingModel is an ai.EmbeddingModel that tries Models in order. The
// models must serve the same model: see the package documentation.
type EmbeddingModel struct {
	Models []ai.EmbeddingModel
	// ShouldSwitch is as in Model.
	ShouldSwitch func(from ai.ModelInfo, err error) bool
}

// NewEmbeddingModel returns an EmbeddingModel that tries models in order.
func NewEmbeddingModel(models ...ai.EmbeddingModel) *EmbeddingModel {
	return &EmbeddingModel{Models: models}
}

// Info merges the models' infos as Model.Info does.
func (m *EmbeddingModel) Info() ai.ModelInfo { return mergeInfo(m.Models) }

// Embed implements ai.EmbeddingModel. When no model answers, the result
// and error are the last one's.
func (m *EmbeddingModel) Embed(ctx context.Context, req ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
	return tryInOrder(ctx, m.Models, m.ShouldSwitch,
		func(target ai.EmbeddingModel, info ai.ModelInfo) (ai.EmbeddingResult, error) {
			targetReq := req
			targetReq.Model = cmp.Or(info.ID, req.Model)
			return target.Embed(ctx, targetReq)
		})
}

var (
	_ ai.ChatModel       = (*Model)(nil)
	_ ai.ClassifierModel = (*ClassifierModel)(nil)
	_ ai.ImageModel      = (*ImageModel)(nil)
	_ ai.EmbeddingModel  = (*EmbeddingModel)(nil)
)

type describer interface{ Info() ai.ModelInfo }

// tryInOrder is Model.Stream's loop for a call that fails as a whole: no
// reply was passed on, so it never matters how far the call got.
func tryInOrder[M describer, R any](
	ctx context.Context,
	models []M,
	switchFn func(from ai.ModelInfo, err error) bool,
	call func(target M, info ai.ModelInfo) (R, error),
) (R, error) {
	var res R
	err := errNoModels
	for i, target := range models {
		info := target.Info()
		res, err = call(target, info)
		canMoveOn := err != nil && i < len(models)-1 && ctx.Err() == nil &&
			!errors.Is(err, ai.ErrContextOverflow)
		if !canMoveOn || !shouldSwitch(switchFn, info, err) {
			break
		}
	}
	return res, err
}

func shouldSwitch(f func(from ai.ModelInfo, err error) bool, from ai.ModelInfo, err error) bool {
	return f == nil || f(from, err)
}

// mergeInfo implements Model.Info for every kind. Type is the first
// model's: a list mixes no kinds.
func mergeInfo[M describer](models []M) ai.ModelInfo {
	if len(models) == 0 {
		return ai.ModelInfo{}
	}
	info := models[0].Info()
	for _, other := range models[1:] {
		o := other.Info()
		if o.Provider != info.Provider {
			info.Provider = ""
		}
		info.ContextWindow = minKnown(info.ContextWindow, o.ContextWindow)
		info.MaxOutput = minKnown(info.MaxOutput, o.MaxOutput)
		info.Thinking = info.Thinking && o.Thinking
		info.Images = info.Images && o.Images
		info.Documents = info.Documents && o.Documents
		info.Tools = info.Tools && o.Tools
		info.Pricing = mergePricing(info.Pricing, o.Pricing)
	}
	return info
}

// mergePricing returns the highest of each price of a and b. The long
// context prices start at the lower threshold, where either may already
// charge them.
func mergePricing(a, b ai.Pricing) ai.Pricing {
	p := ai.Pricing{
		Input:      max(a.Input, b.Input),
		Output:     max(a.Output, b.Output),
		CacheRead:  max(a.CacheRead, b.CacheRead),
		CacheWrite: max(a.CacheWrite, b.CacheWrite),
	}
	if a.CacheWriteLong != 0 || b.CacheWriteLong != 0 {
		p.CacheWriteLong = max(cmp.Or(a.CacheWriteLong, a.CacheWrite), cmp.Or(b.CacheWriteLong, b.CacheWrite))
	}
	switch {
	case a.LongContext != nil && b.LongContext != nil:
		p.LongContextThreshold = min(a.LongContextThreshold, b.LongContextThreshold)
	case a.LongContext != nil:
		p.LongContextThreshold = a.LongContextThreshold
	case b.LongContext != nil:
		p.LongContextThreshold = b.LongContextThreshold
	default:
		return p
	}
	long := mergePricing(longContextPricing(a), longContextPricing(b))
	p.LongContext = &long
	return p
}

// longContextPricing returns the prices p charges above its long context
// threshold, which are its base prices when it has no long context prices.
func longContextPricing(p ai.Pricing) ai.Pricing {
	if p.LongContext != nil {
		p = *p.LongContext
	}
	p.LongContext, p.LongContextThreshold = nil, 0
	return p
}

// minKnown ignores zero, which means unknown.
func minKnown(a, b int) int {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}
