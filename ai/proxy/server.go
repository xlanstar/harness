package proxy

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/xlanstar/harness/ai"
)

const headerContentType = "Content-Type"

// WriteError replies with status and an error Frame: the reply to a call
// refused before its stream starts, and to a failed classifier, image or
// embedding call. Headers the status calls for (such as WWW-Authenticate)
// are the caller's to set first.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteFailure(w, status, &Error{Code: code, Message: message})
}

// WriteFailure is WriteError with the whole Error, for a failed
// classifier, image or embedding call that was billed: its Usage, Provider
// and Model reach the client's result.
//
// An e with a RetryAfter sets the Retry-After header too, in whole seconds
// rounded up, for gateways and clients that read only the header.
func WriteFailure(w http.ResponseWriter, status int, e *Error) {
	if e.RetryAfter > 0 {
		secs := int64(e.RetryAfter / time.Second)
		if e.RetryAfter%time.Second > 0 {
			secs++
		}
		w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
	}
	w.Header().Set(headerContentType, "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(Frame{Error: e}) // the client may be gone
}

// WriteResult replies with the result of a classifier, image or embedding
// call. A
// result that does not encode (a NaN probability, say) is the model's
// failure: the reply is then a 502 error Frame with CodeUpstream, and
// WriteResult returns the encoding error. Any other error means the client
// is gone.
func WriteResult[T ai.ClassifierResult | ai.ImageResult | ai.EmbeddingResult](w http.ResponseWriter, result T) error {
	// Encoded before the status is sent, so that a failure can still be
	// reported as one.
	body, err := json.Marshal(result)
	if err != nil {
		WriteError(w, http.StatusBadGateway, CodeUpstream, "the model's result does not encode: "+err.Error())
		return err
	}
	w.Header().Set(headerContentType, "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(body)
	return err
}

// StreamWriter writes a stream reply. Each Frame is flushed as it is
// written, so that chunks reach the client as they arrive.
type StreamWriter struct {
	enc *json.Encoder
	rc  *http.ResponseController
	// frame and chunk hold the frame Send encodes: encoding a pointer to
	// them, rather than a Frame value, saves copying every chunk to the
	// heap.
	frame Frame
	chunk ai.Chunk
}

// NewStreamWriter starts a stream reply. It sends the headers at once, so
// that the client's response header timeout covers the proxy, not the
// provider it calls next.
func NewStreamWriter(w http.ResponseWriter) *StreamWriter {
	w.Header().Set(headerContentType, "application/x-ndjson")
	w.Header().Set("X-Accel-Buffering", "no") // do not let a reverse proxy buffer the stream
	w.WriteHeader(http.StatusOK)
	s := &StreamWriter{enc: json.NewEncoder(w), rc: http.NewResponseController(w)}
	_ = s.rc.Flush() // a failure shows on the first Send
	return s
}

// Send writes a chunk. An error means the client is gone.
func (s *StreamWriter) Send(c ai.Chunk) error {
	s.chunk = c
	s.frame = Frame{Chunk: &s.chunk}
	err := s.enc.Encode(&s.frame)
	s.chunk = ai.Chunk{} // do not hold an image's data until the next chunk
	if err != nil {
		return err
	}
	return s.rc.Flush()
}

// SendError ends the stream with an error. An error means the client is
// gone.
func (s *StreamWriter) SendError(code, message string) error {
	return s.SendFailure(&Error{Code: code, Message: message})
}

// SendFailure is SendError with the whole Error, such as ErrorOf's for the
// model's failure, which carries the wait the provider asked for.
func (s *StreamWriter) SendFailure(e *Error) error {
	if err := s.enc.Encode(Frame{Error: e}); err != nil {
		return err
	}
	return s.rc.Flush()
}
