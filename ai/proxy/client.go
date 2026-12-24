package proxy

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/internal/transient"
)

// DefaultResponseHeaderTimeout is how long the default HTTP client waits for
// a reply's headers. A proxy sends them before it calls the provider, so
// the wait does not include the provider's.
const DefaultResponseHeaderTimeout = 30 * time.Second

// DefaultMaxFrameBytes is the default Client.MaxFrameBytes: room for a
// chunk that carries a whole image.
const DefaultMaxFrameBytes = 64 << 20

// maxErrorReplyBytes bounds how much of an error reply is read.
const maxErrorReplyBytes = 64 << 10

// Client calls an LLM proxy. It is safe for concurrent use; sessions may
// share it.
type Client struct {
	// URL is the proxy's base URL, to which the protocol paths are appended.
	URL string
	// Token is sent as a bearer token. Other headers, such as a trace
	// context or credentials that change per call, belong in HTTPClient's
	// Transport.
	Token string
	// HTTPClient sends the requests. The default waits at most
	// DefaultResponseHeaderTimeout for headers and has no overall timeout,
	// since a streamed reply may legitimately take minutes.
	HTTPClient *http.Client
	// MaxFrameBytes is the longest stream frame read (default
	// DefaultMaxFrameBytes). A longer one fails the call, so that a faulty
	// proxy cannot exhaust the client's memory. It bounds one frame, as the
	// providers' SDKs bound one event, not a reply: a reply's size follows
	// from its request (MaxTokens, the questions, Count), so classifier and
	// image results are not capped either.
	MaxFrameBytes int
}

// defaultHTTPClient is shared, like http.DefaultClient, so that clients
// without their own share its connections.
var defaultHTTPClient = newDefaultHTTPClient()

func newDefaultHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = DefaultResponseHeaderTimeout
	return &http.Client{Transport: transport}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return defaultHTTPClient
}

func (c *Client) maxFrameBytes() int {
	if c.MaxFrameBytes > 0 {
		return c.MaxFrameBytes
	}
	return DefaultMaxFrameBytes
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	url := strings.TrimRight(c.URL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return req, nil
}

// Models returns the catalog: the models the token may use.
func (c *Client) Models(ctx context.Context) ([]ai.ModelInfo, error) {
	req, err := c.newRequest(ctx, http.MethodGet, ModelsPath, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, transportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, readError(resp)
	}
	catalog, err := decode[Catalog](resp, "the models")
	return catalog.Models, err
}

// Model returns the logical chat model info.ID, described by info: the
// proxy's catalog entry, or what the application's control plane froze for
// the session.
func (c *Client) Model(info ai.ModelInfo) *Model {
	return &Model{client: c, info: info}
}

// ClassifierModel returns the logical classifier model info.ID, described
// by info as for Model.
func (c *Client) ClassifierModel(info ai.ModelInfo) *ClassifierModel {
	return &ClassifierModel{client: c, info: info}
}

// ImageModel returns the logical image model info.ID, described by info as
// for Model.
func (c *Client) ImageModel(info ai.ModelInfo) *ImageModel {
	return &ImageModel{client: c, info: info}
}

// EmbeddingModel returns the logical embedding model info.ID, described by
// info as for Model.
func (c *Client) EmbeddingModel(info ai.ModelInfo) *EmbeddingModel {
	return &EmbeddingModel{client: c, info: info}
}

var (
	_ ai.ChatModel       = (*Model)(nil)
	_ ai.ClassifierModel = (*ClassifierModel)(nil)
	_ ai.ImageModel      = (*ImageModel)(nil)
	_ ai.EmbeddingModel  = (*EmbeddingModel)(nil)
)

// Model is a chat model served by the proxy.
type Model struct {
	// Key returns the idempotency key of the call made with ctx; nil, or an
	// empty key, sends none. A key must name the call and nothing else:
	// the proxy answers a reused key with the same request from its record.
	// It must not exceed MaxKeyBytes.
	Key func(ctx context.Context) string

	client *Client
	info   ai.ModelInfo
}

// Info implements ai.ChatModel.
func (m *Model) Info() ai.ModelInfo { return m.info }

// Stream implements ai.ChatModel. It sends only the logical model; the
// proxy picks the provider. A failed call is not retried here: the caller
// decides, and a retry with the same ctx carries the same key.
func (m *Model) Stream(ctx context.Context, req ai.ChatRequest) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if m.client == nil {
			yield(ai.Chunk{}, errors.New("llm proxy: model not made by Client.Model"))
			return
		}
		if err := req.Validate(); err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		req.Model = m.info.ID
		resp, err := m.client.post(ctx, StreamPath, req, m.Key)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			yield(ai.Chunk{}, readError(resp))
			return
		}
		limit := m.client.maxFrameBytes()
		frames := bufio.NewScanner(resp.Body)
		frames.Buffer(nil, limit)
		// One Frame for the stream, reset per line: decoding into it moves it
		// to the heap, once rather than for every chunk.
		var f Frame
		for frames.Scan() {
			line := frames.Bytes()
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			f = Frame{}
			if err := json.Unmarshal(line, &f); err != nil {
				yield(ai.Chunk{}, fmt.Errorf("llm proxy: %w", err))
				return
			}
			switch {
			case f.Error != nil:
				yield(ai.Chunk{}, f.Error.apiError(0))
				return
			case f.Chunk != nil:
				if !yield(*f.Chunk, nil) || f.Chunk.IsFinal() {
					return
				}
			}
		}
		yield(ai.Chunk{}, unfinishedStreamError(frames.Err(), limit))
	}
}

// unfinishedStreamError is the error of a stream that ended before its
// final chunk, given the error reading it.
func unfinishedStreamError(err error, limit int) error {
	switch {
	case err == nil:
		return ai.ErrIncomplete // the proxy ended the reply without finishing it
	case errors.Is(err, bufio.ErrTooLong):
		return fmt.Errorf("llm proxy: a frame is longer than %d bytes", limit)
	}
	return transportError(err)
}

// ClassifierModel is a classifier model served by the proxy.
type ClassifierModel struct {
	// Key is as Model.Key.
	Key func(ctx context.Context) string

	client *Client
	info   ai.ModelInfo
}

// Info implements ai.ClassifierModel.
func (m *ClassifierModel) Info() ai.ModelInfo { return m.info }

// Classify implements ai.ClassifierModel. It sends only the logical model,
// and does not retry, as Model.Stream. A failed call's result holds what
// the proxy reports it was billed (see Error).
func (m *ClassifierModel) Classify(ctx context.Context, req ai.ClassifierRequest) (ai.ClassifierResult, error) {
	if m.client == nil {
		return ai.ClassifierResult{}, errors.New("llm proxy: model not made by Client.ClassifierModel")
	}
	if err := req.Validate(); err != nil {
		return ai.ClassifierResult{}, err
	}
	req.Model = m.info.ID
	result, err := call[ai.ClassifierResult](ctx, m.client, ClassifyPath, req, m.Key)
	if e, ok := errors.AsType[*Error](err); ok {
		result.Usage, result.Provider, result.Model = e.billed()
	}
	return result, err
}

// ImageModel is an image model served by the proxy.
type ImageModel struct {
	// Key is as Model.Key.
	Key func(ctx context.Context) string

	client *Client
	info   ai.ModelInfo
}

// Info implements ai.ImageModel.
func (m *ImageModel) Info() ai.ModelInfo { return m.info }

// Generate implements ai.ImageModel. It sends only the logical model, and
// does not retry, as Model.Stream. A failed call's result holds what the
// proxy reports it was billed (see Error).
func (m *ImageModel) Generate(ctx context.Context, req ai.ImageRequest) (ai.ImageResult, error) {
	if m.client == nil {
		return ai.ImageResult{}, errors.New("llm proxy: model not made by Client.ImageModel")
	}
	if err := req.Validate(); err != nil {
		return ai.ImageResult{}, err
	}
	req.Model = m.info.ID
	result, err := call[ai.ImageResult](ctx, m.client, ImagesPath, req, m.Key)
	if e, ok := errors.AsType[*Error](err); ok {
		result.Usage, result.Provider, result.Model = e.billed()
	}
	return result, err
}

// EmbeddingModel is an embedding model served by the proxy.
type EmbeddingModel struct {
	// Key is as Model.Key.
	Key func(ctx context.Context) string

	client *Client
	info   ai.ModelInfo
}

// Info implements ai.EmbeddingModel.
func (m *EmbeddingModel) Info() ai.ModelInfo { return m.info }

// Embed implements ai.EmbeddingModel. It sends only the logical model, and
// does not retry, as Model.Stream. A failed call's result holds what the
// proxy reports it was billed (see Error).
func (m *EmbeddingModel) Embed(ctx context.Context, req ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
	if m.client == nil {
		return ai.EmbeddingResult{}, errors.New("llm proxy: model not made by Client.EmbeddingModel")
	}
	if err := req.Validate(); err != nil {
		return ai.EmbeddingResult{}, err
	}
	req.Model = m.info.ID
	result, err := call[ai.EmbeddingResult](ctx, m.client, EmbeddingsPath, req, m.Key)
	if e, ok := errors.AsType[*Error](err); ok {
		result.Usage, result.Provider, result.Model = e.billed()
	}
	return result, err
}

func (c *Client) post(
	ctx context.Context,
	path string,
	body any,
	key func(context.Context) string,
) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := c.newRequest(ctx, http.MethodPost, path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set(headerContentType, "application/json")
	if key != nil {
		if k := key(ctx); k != "" {
			req.Header.Set(IdempotencyKeyHeader, k)
		}
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, transportError(err)
	}
	return resp, nil
}

func call[T any](ctx context.Context, c *Client, path string, body any, key func(context.Context) string) (T, error) {
	var zero T
	resp, err := c.post(ctx, path, body, key)
	if err != nil {
		return zero, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return zero, readError(resp)
	}
	return decode[T](resp, "the result")
}

// decode reads the whole body before decoding it, so that a dropped
// connection (transient) is told apart from a malformed reply (not).
func decode[T any](resp *http.Response, what string) (T, error) {
	var v T
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return v, transportError(fmt.Errorf("read %s: %w", what, err))
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return v, fmt.Errorf("llm proxy: read %s: %w", what, err)
	}
	return v, nil
}

// billed returns what a failed call was billed, and by whom.
func (e *Error) billed() (usage ai.Usage, provider, model string) {
	if e.Usage == nil {
		return ai.Usage{}, e.Provider, e.Model
	}
	return *e.Usage, e.Provider, e.Model
}

// readError returns the ai.APIError of a reply with an error status. The
// proxy's own Error decides, whatever the status: a quota's 429 is not
// transient. A reply without one is not the proxy's but that of a gateway
// in front of it, and is classified by its status and body as a
// provider's would be.
func readError(resp *http.Response) error {
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorReplyBytes))
	var f Frame
	if json.Unmarshal(body, &f) == nil && f.Error != nil {
		apiErr := f.Error.apiError(resp.StatusCode)
		apiErr.RetryAfter = cmp.Or(apiErr.RetryAfter, transient.RetryAfter(resp.Header))
		return apiErr
	}
	err := fmt.Errorf("llm proxy: http %s", resp.Status)
	if readErr != nil {
		err = fmt.Errorf("%w (reading the reply: %w)", err, readErr)
	}
	apiErr := &ai.APIError{
		Status: resp.StatusCode, Message: strings.TrimSpace(string(body)),
		RetryAfter: transient.RetryAfter(resp.Header), Err: err,
	}
	return transient.Wrap(apiErr, resp.StatusCode, string(body))
}

// transportError reports a failure to reach the proxy or to read its
// reply. A dropped connection or a timeout is transient, as for a
// provider; the caller's cancellation is not.
func transportError(err error) error {
	wrapped := fmt.Errorf("llm proxy: %w", err)
	// A connection closed before the reply ended reads as EOF, which
	// transient's patterns, written for providers' messages, do not match.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", ai.ErrTransient, wrapped)
	}
	return transient.Wrap(wrapped, 0, err.Error())
}
