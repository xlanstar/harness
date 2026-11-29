// Package httpclient builds the HTTP clients the provider constructors
// default to. Without a bound on the wait for a response to start, a stuck
// connection hangs until the caller's own deadline, if it has one.
package httpclient

import (
	"net/http"
	"time"
)

// ResponseHeaderTimeout bounds the wait for a chat model's response to
// start. There is no overall timeout: a streamed reply may legitimately
// take minutes.
const ResponseHeaderTimeout = 2 * time.Minute

// ResultTimeout bounds the wait for a classifier, image or embedding
// model's response to start. Their responses are not streamed: they start
// only once the whole result is ready, and generating images may take
// minutes.
const ResultTimeout = 10 * time.Minute

// New returns a client whose responses must start within headerTimeout,
// on a copy of http.DefaultTransport.
func New(headerTimeout time.Duration) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = headerTimeout
	return &http.Client{Transport: t}
}
