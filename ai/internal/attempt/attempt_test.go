package attempt

import (
	"errors"
	"iter"
	"slices"
	"testing"

	"github.com/futurenestit/harness/ai"
)

var (
	errBoom   = errors.New("boom")
	metaChunk = ai.Chunk{Provider: "p", Model: "m"}
	textChunk = ai.Chunk{Index: 0, Type: ai.PartText, Text: "hi"}
	stopChunk = ai.Chunk{StopReason: ai.StopEnd, Usage: &ai.Usage{Output: 1}, Provider: "p", Model: "m"}
)

// script streams chunks, then err if it is not nil.
func script(err error, chunks ...ai.Chunk) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		for _, c := range chunks {
			if !yield(c, nil) {
				return
			}
		}
		if err != nil {
			yield(ai.Chunk{}, err)
		}
	}
}

// recorder collects what is yielded to it, stopping after stopAfter
// chunks when it is positive.
type recorder struct {
	chunks    []ai.Chunk
	err       error
	stopAfter int
}

func (r *recorder) yield(c ai.Chunk, err error) bool {
	if err != nil {
		r.err = err
		return false
	}
	r.chunks = append(r.chunks, c)
	return r.stopAfter == 0 || len(r.chunks) < r.stopAfter
}

func TestRun(t *testing.T) {
	tests := []struct {
		name        string
		seq         iter.Seq2[ai.Chunk, error]
		stopAfter   int
		wantYielded []ai.Chunk
		wantSent    bool
		wantStopped bool
		wantHeld    []ai.Chunk
		wantErr     error
	}{
		{
			name:        "metadata held until content",
			seq:         script(nil, metaChunk, textChunk, stopChunk),
			wantYielded: []ai.Chunk{metaChunk, textChunk, stopChunk},
			wantSent:    true,
		},
		{
			name:        "final chunk without content sends the held",
			seq:         script(nil, metaChunk, stopChunk),
			wantYielded: []ai.Chunk{metaChunk, stopChunk},
			wantSent:    true,
		},
		{
			name:     "failure before content keeps the held back",
			seq:      script(errBoom, metaChunk),
			wantHeld: []ai.Chunk{metaChunk},
			wantErr:  errBoom,
		},
		{
			name:     "end before content is incomplete",
			seq:      script(nil, metaChunk),
			wantHeld: []ai.Chunk{metaChunk},
			wantErr:  ai.ErrIncomplete,
		},
		{
			name:        "failure after content is passed on as it is",
			seq:         script(errBoom, textChunk),
			wantYielded: []ai.Chunk{textChunk},
			wantSent:    true,
			wantErr:     errBoom,
		},
		{
			name:        "consumer stops on a held chunk",
			seq:         script(nil, metaChunk, textChunk, stopChunk),
			stopAfter:   1,
			wantYielded: []ai.Chunk{metaChunk},
			wantSent:    true,
			wantStopped: true,
		},
		{
			name:        "consumer stops on content",
			seq:         script(nil, textChunk, stopChunk),
			stopAfter:   1,
			wantYielded: []ai.Chunk{textChunk},
			wantSent:    true,
			wantStopped: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recorder{stopAfter: tt.stopAfter}

			got := Run(tt.seq, rec.yield)

			if !slices.EqualFunc(rec.chunks, tt.wantYielded, sameChunk) {
				t.Errorf("yielded %+v, want %+v", rec.chunks, tt.wantYielded)
			}
			if rec.err != nil {
				t.Errorf("yielded error %v; Run leaves errors to the caller", rec.err)
			}
			if got.Sent != tt.wantSent || got.Stopped != tt.wantStopped {
				t.Errorf("Sent, Stopped = %t, %t, want %t, %t", got.Sent, got.Stopped, tt.wantSent, tt.wantStopped)
			}
			if !slices.EqualFunc(got.Held, tt.wantHeld, sameChunk) {
				t.Errorf("Held = %+v, want %+v", got.Held, tt.wantHeld)
			}
			if !errors.Is(got.Err, tt.wantErr) || (tt.wantErr == nil) != (got.Err == nil) {
				t.Errorf("Err = %v, want %v", got.Err, tt.wantErr)
			}
		})
	}
}

func TestResult_Fail(t *testing.T) {
	tests := []struct {
		name        string
		stopAfter   int
		wantYielded []ai.Chunk
		wantErr     error
	}{
		{name: "held chunks then the error", wantYielded: []ai.Chunk{metaChunk, metaChunk}, wantErr: errBoom},
		{name: "consumer stops on a held chunk", stopAfter: 1, wantYielded: []ai.Chunk{metaChunk}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recorder{stopAfter: tt.stopAfter}

			Result{Held: []ai.Chunk{metaChunk, metaChunk}, Err: errBoom}.Fail(rec.yield)

			if !slices.EqualFunc(rec.chunks, tt.wantYielded, sameChunk) {
				t.Errorf("yielded %+v, want %+v", rec.chunks, tt.wantYielded)
			}
			if !errors.Is(rec.err, tt.wantErr) || (tt.wantErr == nil) != (rec.err == nil) {
				t.Errorf("error = %v, want %v", rec.err, tt.wantErr)
			}
		})
	}
}

func sameChunk(a, b ai.Chunk) bool {
	return a.Index == b.Index && a.Type == b.Type && a.Text == b.Text && a.StopReason == b.StopReason &&
		a.Provider == b.Provider && a.Model == b.Model
}
