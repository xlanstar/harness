// Package attempt streams one attempt of a model call for the wrappers that
// may make the call again (ai/retry, ai/fallback).
//
// A call can be made again only while the consumer has seen nothing of it:
// once content is passed on, the kernel's Accumulator and the UI already
// show it. Chunks without content (metadata such as the provider or early
// usage) are held back until the first chunk with content or the final
// chunk, so that a failure before it leaves the consumer untouched.
package attempt

import (
	"iter"

	"github.com/xlanstar/harness/ai"
)

// Result is how an attempt ended.
type Result struct {
	// Sent reports that a chunk was passed on: the call cannot be made again.
	Sent bool
	// Stopped reports that the consumer stopped; nothing more may be yielded.
	Stopped bool
	// Held are the chunks without content held back; nil once Sent.
	Held []ai.Chunk
	// Err is the stream's error. A stream that ends before anything was
	// sent fails with ai.ErrIncomplete; one that ends after is passed on as
	// it is, for the consumer to judge.
	Err error
}

// Run passes seq on to yield as described in the package documentation.
func Run(seq iter.Seq2[ai.Chunk, error], yield func(ai.Chunk, error) bool) Result {
	var r Result
	for c, err := range seq {
		if err != nil {
			r.Err = err
			return r
		}
		isMetadata := !c.HasContent() && !c.IsFinal()
		if !r.Sent && isMetadata {
			r.Held = append(r.Held, c)
			continue
		}
		if !r.Sent {
			r.Sent = true
			held := r.Held
			r.Held = nil
			for _, h := range held {
				if !yield(h, nil) {
					r.Stopped = true
					return r
				}
			}
		}
		if !yield(c, nil) {
			r.Stopped = true
			return r
		}
	}
	if !r.Sent {
		r.Err = ai.ErrIncomplete
	}
	return r
}

// Fail passes on the held chunks and the error, as the stream would have
// without the wrapper.
func (r Result) Fail(yield func(ai.Chunk, error) bool) {
	for _, h := range r.Held {
		if !yield(h, nil) {
			return
		}
	}
	yield(ai.Chunk{}, r.Err)
}
