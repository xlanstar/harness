// Command llmproxy is an LLM proxy and an agent that uses it: the agent
// holds no provider key, the proxy holds them all.
//
// The split keeps provider keys out of the agent: the proxy (serve) is the
// backend's LLM proxy, and the agent (chat) is a separate agent service.
//
//   - serve holds the provider keys and maps logical model names to
//     provider models. A provider that fails before answering is retried
//     briefly (ai/retry), then the call fails over to the next one
//     (ai/fallback). It serves the four kinds of the protocol: chat
//     (POST /v1/stream), classifier (POST /v1/classify), image
//     (POST /v1/images) and embedding models (POST /v1/embeddings), and
//     lists those a client may use on GET /v1/models. Each client has a
//     token and an optional monthly token quota; every call is checked
//     against the quota, forwarded, and recorded in an append-only ledger
//     before its answer is sent (a chat reply's last chunk, another call's
//     result).
//   - chat is a terminal chat agent whose model is the proxy. It sends only
//     a logical model name and its token.
//
// The protocol is ai/proxy's: the framework's own ai types as JSON, so
// nothing is lost in translation (thinking signatures, tool calls, typed
// classifier answers, image bytes, the provider and model that actually
// answered, usage, ai.ErrContextOverflow, ai.ErrTransient and
// ai.ErrRefused). serve builds its replies with ai/proxy; chat registers
// the proxy's chat models with extension/llmproxy.
//
// A call may carry an idempotency key. The agent sends the conversation ID
// and the step the call follows, which the framework keeps stable across
// recovery: when the agent crashes after the proxy answered but before it
// recorded the answer, the same call is answered again from the ledger,
// without calling the provider or counting the tokens twice.
//
// Configuration (proxy.json), with the provider keys in the environment as
// in the other examples (ANTHROPIC_API_KEY, OPENAI_API_KEY, GEMINI_API_KEY, TYPESAFE_API_KEY, AWS…):
//
//	{
//	  "models": {
//	    "default": [
//	      {"provider": "anthropic", "model": "claude-sonnet-5-5"},
//	      {"provider": "openai", "model": "gpt-6-astra"}
//	    ]
//	  },
//	  "classifierModels": {
//	    "judge": [
//	      {"provider": "typesafe", "model": "jev-latest"},
//	      {"provider": "openai", "model": "gpt-6-luna"}
//	    ]
//	  },
//	  "imageModels": {
//	    "images": [{"provider": "openai", "model": "gpt-image-1"}]
//	  },
//	  "embeddingModels": {
//	    "embeddings": [{"provider": "openai", "model": "text-embedding-3-small"}]
//	  },
//	  "clients": {
//	    "agent-service": {"tokenSHA256": "…", "monthlyTokens": 5000000, "models": ["default", "judge"]}
//	  }
//	}
//
// "models" are the chat models, "classifierModels", "imageModels" and
// "embeddingModels" the other kinds (optional; OpenAI, TypeSafe and
// OpenRouter serve classifier models, OpenAI alone image and embedding
// models). Each logical model is a list of targets in failover order (an
// embedding model's must serve the same model, since vectors of different
// models do not compare), and its name is unique across the kinds: a
// client's "models" names any of them, and a call names a model of its
// endpoint's kind. The configuration holds token hashes, not tokens:
// "llmproxy token" prints a new token and its hash. A client without
// "models" may use them all; "monthlyTokens" 0 means no quota. The quota
// counts input, cache and output tokens of every kind per UTC month from
// the ledger, so start a new ledger at the start of a month. Calls running
// at the same time may overshoot it by one call each. A call of another kind
// than chat that failed after it was billed is recorded and counted too.
//
// The ledger keeps the answers of calls with a key for replay, image bytes
// included (base64 in JSON, megabytes per image): paying twice for an image
// costs more than the disk. Calls without a key are recorded without their
// content, and an answer of 64 MiB or more without it too, which leaves it
// not replayable. Only where the answers are is held in memory.
//
// Usage:
//
//	go run ./examples/llmproxy token
//	go run ./examples/llmproxy serve [-addr :8080] [-config proxy.json] [-ledger $TMPDIR/harness/llmproxy/ledger.jsonl]
//
//	export LLMPROXY_TOKEN=...   # the token whose hash is in proxy.json
//	go run ./examples/llmproxy chat [-url http://localhost:8080] [-model default] [-dir $TMPDIR/harness/llmproxy/chat]
//
// In chat, Enter sends a message and Ctrl-D quits. Ctrl-C stops a reply in
// progress, records it as aborted, and quits. Use one process per -dir.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	xterm "golang.org/x/term"
	"golang.org/x/text/width"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/fallback"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/proxy"
	"github.com/xlanstar/harness/ai/retry"
	"github.com/xlanstar/harness/extension/compact"
	"github.com/xlanstar/harness/extension/llmproxy"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/filestore"
)

const usage = `usage:
  llmproxy token                 print a new client token and its hash
  llmproxy serve [flags]         run the proxy
  llmproxy chat [flags]          chat with an agent whose model is the proxy
Run "llmproxy serve -h" or "llmproxy chat -h" for the flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "token":
		err = printNewToken()
	case "serve":
		err = serve(ctx, args)
	case "chat":
		err = chat(ctx, args)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "llmproxy:", err)
		os.Exit(1)
	}
}

func printNewToken() error {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret) // crypto/rand.Read never fails
	token := "llmp_" + hex.EncodeToString(secret)
	_, err := fmt.Printf("token:       %s\ntokenSHA256: %s\n", token, sha256Hex([]byte(token)))
	return err
}

// sha256Hex takes bytes, not a string: request bodies of up to
// maxRequestBytes are hashed as read, without being copied.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// codeLedger reports a call that was answered but could not be recorded,
// whose answer is withheld (see handleStream), or a recorded answer that
// could not be read back.
const codeLedger = "ledger_error"

// ---- serve: the proxy ----

const (
	maxRequestBytes = 32 << 20 // requests carry the whole conversation, images included
	// maxRecordBytes bounds a ledger line, so that the ledger can always be
	// read back: a larger answer is recorded without its content.
	maxRecordBytes = 64 << 20
	// replayWindow is how long an answered call can be answered again from
	// the ledger: longer than any recovery should take.
	replayWindow = 24 * time.Hour
)

// config is proxy.json. Models holds the chat models, as it did before the
// other kinds; all logical names share one namespace, which the clients'
// allow-lists name.
type config struct {
	Models           map[string][]target     `json:"models"`
	ClassifierModels map[string][]target     `json:"classifierModels"`
	ImageModels      map[string][]target     `json:"imageModels"`
	EmbeddingModels  map[string][]target     `json:"embeddingModels"`
	Clients          map[string]clientConfig `json:"clients"`
}

type target struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type clientConfig struct {
	TokenSHA256   string   `json:"tokenSHA256"`
	MonthlyTokens int      `json:"monthlyTokens,omitempty"`
	Models        []string `json:"models,omitempty"` // default: all
}

// route is a logical model: its providers in failover order, and what the
// clients are told about it. Only the model of info.Type is set.
type route struct {
	info       ai.ModelInfo
	chat       *fallback.Model
	classifier *fallback.ClassifierModel
	image      *fallback.ImageModel
	embedding  *fallback.EmbeddingModel
}

type client struct {
	name         string
	monthlyQuota int             // 0: no quota
	models       map[string]bool // nil: all
}

func (c *client) allows(model string) bool { return c.models == nil || c.models[model] }

func serve(ctx context.Context, args []string) (err error) {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := flags.String("addr", ":8080", "address to listen on")
	configPath := flags.String("config", "proxy.json", "models and clients")
	// Outside the working directory, which is often a repository.
	ledgerPath := flags.String("ledger", filepath.Join(os.TempDir(), "harness", "llmproxy", "ledger.jsonl"),
		"append-only record of every answered call")
	drain := flags.Duration("drain", 5*time.Minute, "time given to running calls on shutdown")
	_ = flags.Parse(args) // ExitOnError

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	routes, clients, err := loadConfig(*configPath, log)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*ledgerPath), 0o750); err != nil {
		return err
	}
	l, err := openLedger(*ledgerPath, time.Now())
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.close()) }()

	s := &server{routes: routes, clients: clients, ledger: l, log: log, running: map[clientKey]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET "+proxy.ModelsPath, s.handleModels)
	mux.HandleFunc("POST "+proxy.StreamPath, s.handleStream)
	mux.HandleFunc("POST "+proxy.ClassifyPath, func(w http.ResponseWriter, r *http.Request) {
		serveResult(s, w, r, classifierCalls)
	})
	mux.HandleFunc("POST "+proxy.ImagesPath, func(w http.ResponseWriter, r *http.Request) {
		serveResult(s, w, r, imageCalls)
	})
	mux.HandleFunc("POST "+proxy.EmbeddingsPath, func(w http.ResponseWriter, r *http.Request) {
		serveResult(s, w, r, embeddingCalls)
	})
	// No WriteTimeout: a streamed reply, or an image, may legitimately take
	// minutes.
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Info("listening", "addr", *addr, "models", slices.Sorted(maps.Keys(routes)), "clients", len(clients))
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down", "drain", drain.String())
	// ctx is already cancelled; the drain needs a deadline of its own.
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), *drain)
	defer cancel()
	if err := srv.Shutdown(drainCtx); err != nil {
		return errors.Join(err, srv.Close())
	}
	return nil
}

func loadConfig(path string, log *slog.Logger) (map[string]*route, map[string]*client, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the configuration the operator chose
	if err != nil {
		return nil, nil, err
	}
	var cfg config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	routes, err := newRoutes(cfg, log)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(routes) == 0 || len(cfg.Clients) == 0 {
		return nil, nil, fmt.Errorf("%s: needs models and clients", path)
	}
	clients, err := newClients(cfg.Clients, routes)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return routes, clients, nil
}

func newRoutes(cfg config, log *slog.Logger) (map[string]*route, error) {
	routes := map[string]*route{}
	for _, kind := range []struct {
		typ    ai.ModelType
		models map[string][]target
	}{
		{typ: ai.ModelTypeChat, models: cfg.Models},
		{typ: ai.ModelTypeClassifier, models: cfg.ClassifierModels},
		{typ: ai.ModelTypeImage, models: cfg.ImageModels},
		{typ: ai.ModelTypeEmbedding, models: cfg.EmbeddingModels},
	} {
		for _, name := range slices.Sorted(maps.Keys(kind.models)) {
			if other := routes[name]; other != nil {
				return nil, fmt.Errorf("model %s is declared as both %s and %s models",
					name, kindName(other.info.Type), kindName(kind.typ))
			}
			targets := kind.models[name]
			if len(targets) == 0 {
				return nil, fmt.Errorf("model %s has no targets", name)
			}
			rt, err := newRoute(name, kind.typ, targets, log)
			if err != nil {
				return nil, fmt.Errorf("model %s: %w", name, err)
			}
			routes[name] = rt
		}
	}
	return routes, nil
}

// newClients returns the clients by token hash.
func newClients(specs map[string]clientConfig, routes map[string]*route) (map[string]*client, error) {
	clients := map[string]*client{}
	for name, spec := range specs {
		tokenHash := strings.ToLower(spec.TokenSHA256)
		if digest, err := hex.DecodeString(tokenHash); err != nil || len(digest) != sha256.Size {
			return nil, fmt.Errorf("client %s: tokenSHA256 is not a sha-256 hex digest", name)
		}
		if other, isDup := clients[tokenHash]; isDup {
			return nil, fmt.Errorf("clients %s and %s have the same token", other.name, name)
		}
		models, err := allowedModels(spec.Models, routes)
		if err != nil {
			return nil, fmt.Errorf("client %s: %w", name, err)
		}
		clients[tokenHash] = &client{name: name, monthlyQuota: spec.MonthlyTokens, models: models}
	}
	return clients, nil
}

// allowedModels returns the set of names, or nil (all models) for nil.
func allowedModels(names []string, routes map[string]*route) (map[string]bool, error) {
	if names == nil {
		return nil, nil
	}
	models := map[string]bool{}
	for _, name := range names {
		if routes[name] == nil {
			return nil, fmt.Errorf("unknown model %s", name)
		}
		models[name] = true
	}
	return models, nil
}

// kindName names a model type in messages: the chat type is the empty
// string.
func kindName(t ai.ModelType) string { return cmp.Or(string(t), "chat") }

func newRoute(name string, kind ai.ModelType, targets []target, log *slog.Logger) (*route, error) {
	policy := func(t target) retry.Policy { return retryPolicy(name, t, log) }
	shouldSwitch := func(from ai.ModelInfo, err error) bool {
		log.Warn("failing over", "model", name, "provider", from.Provider, "upstream", from.ID, "err", err)
		return true
	}
	rt := &route{}
	switch kind {
	case ai.ModelTypeChat:
		models, err := targetModels(targets, policy, provider.FromEnv)
		if err != nil {
			return nil, err
		}
		rt.chat = &fallback.Model{Models: models, ShouldSwitch: shouldSwitch}
		rt.info = rt.chat.Info()
	case ai.ModelTypeClassifier:
		models, err := targetModels(targets, policy, provider.ClassifierFromEnv)
		if err != nil {
			return nil, err
		}
		rt.classifier = &fallback.ClassifierModel{Models: models, ShouldSwitch: shouldSwitch}
		rt.info = rt.classifier.Info()
	case ai.ModelTypeImage:
		models, err := targetModels(targets, policy, provider.ImageFromEnv)
		if err != nil {
			return nil, err
		}
		rt.image = &fallback.ImageModel{Models: models, ShouldSwitch: shouldSwitch}
		rt.info = rt.image.Info()
	case ai.ModelTypeEmbedding:
		models, err := targetModels(targets, policy, provider.EmbeddingFromEnv)
		if err != nil {
			return nil, err
		}
		rt.embedding = &fallback.EmbeddingModel{Models: models, ShouldSwitch: shouldSwitch}
		rt.info = rt.embedding.Info()
	default:
		return nil, fmt.Errorf("unknown model type %q", kind)
	}
	// What every target can do, so that failing over never meets a request
	// the target cannot take. With targets of several providers, the
	// provider is empty: the agent then keeps thinking of every provider,
	// and the proxy normalizes the history for the target it calls. Type
	// is the kind the route was declared as, since it picks the endpoint
	// that serves it.
	rt.info.ID, rt.info.Type = name, kind
	return rt, nil
}

// retryPolicy rides out a short failure of t, which keeps its prompt
// cache. It is brief because failing over beats waiting on the same
// provider: one that asks for a longer wait than MaxDelay is left at once.
func retryPolicy(model string, t target, log *slog.Logger) retry.Policy {
	return retry.Policy{
		MaxRetries: 2,
		BaseDelay:  500 * time.Millisecond,
		MaxDelay:   5 * time.Second,
		OnRetry: func(_ context.Context, n int, delay time.Duration, err error) {
			log.Warn("retrying", "model", model, "provider", t.Provider, "upstream", t.Model,
				"retry", n, "delay", delay.String(), "err", err)
		},
	}
}

// targetModels builds the models of targets, each retried under its policy,
// with fromEnv, the provider constructor of their kind.
func targetModels[M any](
	targets []target,
	policy func(target) retry.Policy,
	fromEnv func(name, id string, opts ...provider.Option) (M, error),
) ([]M, error) {
	models := make([]M, 0, len(targets))
	for _, t := range targets {
		m, err := fromEnv(t.Provider, t.Model, provider.WithRetry(policy(t)))
		if err != nil {
			return nil, err
		}
		models = append(models, m)
	}
	return models, nil
}

type server struct {
	routes  map[string]*route
	clients map[string]*client // by token hash
	ledger  *ledger
	log     *slog.Logger

	mu      sync.Mutex
	running map[clientKey]bool
}

// clientKey scopes an idempotency key to its client, so that two clients
// using the same key do not block each other.
type clientKey struct{ client, key string }

// authenticate has already replied when it returns nil.
func (s *server) authenticate(w http.ResponseWriter, r *http.Request) *client {
	// The scheme is case-insensitive (RFC 9110, section 11.1).
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	ok = ok && strings.EqualFold(scheme, "Bearer")
	// Looking up the hash leaks nothing about the token through timing.
	if c := s.clients[sha256Hex([]byte(token))]; ok && c != nil {
		return c
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="llmproxy"`)
	proxy.WriteError(w, http.StatusUnauthorized, proxy.CodeUnauthorized, "missing or unknown token")
	return nil
}

func (s *server) handleModels(w http.ResponseWriter, r *http.Request) {
	c := s.authenticate(w, r)
	if c == nil {
		return
	}
	var out proxy.Catalog
	for _, name := range slices.Sorted(maps.Keys(s.routes)) {
		if c.allows(name) {
			out.Models = append(out.Models, s.routes[name].info)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// claim returns false if a call with k is running.
func (s *server) claim(k clientKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[k] {
		return false
	}
	s.running[k] = true
	return true
}

func (s *server) release(k clientKey) {
	s.mu.Lock()
	delete(s.running, k)
	s.mu.Unlock()
}

// call is a model call the proxy accepted: authenticated, decoded and
// routed, with its idempotency key, if any, claimed until end.
type call struct {
	client      *client
	route       *route
	model       string
	key         string
	requestHash string // SHA-256 of the body, with key
}

// begin accepts a call to a model of kind, decoding the body into req,
// whose logical model field is model. It has replied when it returns
// false; otherwise the caller must end the call.
func (s *server) begin(
	w http.ResponseWriter,
	r *http.Request,
	kind ai.ModelType,
	req any,
	model *string,
) (*call, bool) {
	cl := s.authenticate(w, r)
	if cl == nil {
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		proxy.WriteError(w, http.StatusBadRequest, proxy.CodeBadRequest, err.Error())
		return nil, false
	}
	if err := json.Unmarshal(body, req); err != nil {
		typeName := strings.TrimPrefix(fmt.Sprintf("%T", req), "*")
		proxy.WriteError(w, http.StatusBadRequest, proxy.CodeBadRequest, "body is not an "+typeName+": "+err.Error())
		return nil, false
	}
	// A model of another kind is unknown here: its endpoint is another.
	rt := s.routes[*model]
	isOfKind := rt != nil && rt.info.Type == kind
	if !isOfKind || !cl.allows(*model) {
		proxy.WriteError(w, http.StatusNotFound, proxy.CodeUnknownModel,
			"no "+kindName(kind)+" model "+*model+" for this client")
		return nil, false
	}
	key := r.Header.Get(proxy.IdempotencyKeyHeader)
	if len(key) > proxy.MaxKeyBytes {
		proxy.WriteError(w, http.StatusBadRequest, proxy.CodeBadRequest, proxy.IdempotencyKeyHeader+" is too long")
		return nil, false
	}
	c := &call{client: cl, route: rt, model: *model, key: key}
	if key == "" {
		return c, true
	}
	// A key answers again only the same request: a reused key with another
	// request is a new call.
	c.requestHash = sha256Hex(body)
	if !s.claim(c.clientKey()) {
		proxy.WriteError(
			w,
			http.StatusConflict,
			proxy.CodeInProgress,
			"a call with this "+proxy.IdempotencyKeyHeader+" is running",
		)
		return nil, false
	}
	return c, true
}

func (s *server) end(c *call) {
	if c.key != "" {
		s.release(c.clientKey())
	}
}

func (c *call) clientKey() clientKey { return clientKey{client: c.client.name, key: c.key} }

func (c *call) replayKey() replayKey {
	return replayKey{client: c.client.name, key: c.key, requestHash: c.requestHash}
}

// newRecord returns the ledger record of c, without its answer.
func (c *call) newRecord() record {
	return record{Time: time.Now().UTC(), Client: c.client.name, Model: c.model, Key: c.key, RequestHash: c.requestHash}
}

func (c *call) logAttrs() []any {
	return []any{"client", c.client.name, "model", c.model, "key", c.key}
}

// recorded returns the answer the ledger holds for c, if c has a key. It
// has replied when ok is false: a recorded answer that cannot be read is
// not paid for again.
func (s *server) recorded(w http.ResponseWriter, c *call) (rec record, isFound, ok bool) {
	if c.key == "" {
		return record{}, false, true
	}
	rec, isFound, err := s.ledger.replay(c.replayKey(), time.Now())
	if err != nil {
		proxy.WriteError(w, http.StatusInternalServerError, codeLedger, "the recorded answer could not be read")
		s.log.Error("ledger", append(c.logAttrs(), "err", err)...)
		return record{}, false, false
	}
	return rec, isFound, true
}

// isOverQuota has replied when it returns true.
func (s *server) isOverQuota(w http.ResponseWriter, c *call) bool {
	if c.client.monthlyQuota > 0 && s.ledger.usedTokens(c.client.name, time.Now()) >= c.client.monthlyQuota {
		proxy.WriteError(w, http.StatusTooManyRequests, proxy.CodeQuotaExceeded, "the monthly token quota is used up")
		return true
	}
	return false
}

func (s *server) handleStream(w http.ResponseWriter, r *http.Request) {
	var req ai.ChatRequest
	c, ok := s.begin(w, r, ai.ModelTypeChat, &req, &req.Model)
	if !ok {
		return
	}
	defer s.end(c)
	// Every target would fail it: it is the client's fault, not theirs.
	if err := req.Validate(); err != nil {
		proxy.WriteError(w, http.StatusBadRequest, proxy.CodeBadRequest, err.Error())
		return
	}
	rec, isFound, ok := s.recorded(w, c)
	if !ok {
		return
	}
	if isFound && rec.Message != nil {
		out := proxy.NewStreamWriter(w)
		for _, ch := range replayChunks(*rec.Message) {
			if out.Send(ch) != nil {
				break
			}
		}
		s.log.Info("call", append(c.logAttrs(), "replayed", true)...)
		return
	}
	if s.isOverQuota(w, c) {
		return
	}

	start := time.Now()
	out := proxy.NewStreamWriter(w)
	msg, final, err := forward(r.Context(), c.route.chat, req, out)
	attrs := append(c.logAttrs(), "provider", msg.Provider, "upstream", msg.Model, "ms", time.Since(start).Milliseconds())
	if err != nil {
		// Without a final chunk there is no usage to record.
		_ = out.SendFailure(proxy.ErrorOf(err)) // the client may be gone
		s.log.Warn("call failed", append(attrs, "err", err)...)
		return
	}
	// Recorded before the last chunk: a call is answered only once it is
	// counted. When the ledger cannot be written, the answer is withheld.
	rec = c.newRecord()
	rec.Message = &msg
	if c.key == "" {
		// Without a key the call cannot be replayed: only the usage matters.
		rec = rec.withoutAnswer()
	}
	if err := s.ledger.append(rec); err != nil {
		_ = out.SendError(codeLedger, "the call could not be recorded") // the client may be gone
		s.log.Error("ledger", append(attrs, "err", err)...)
		return
	}
	_ = out.Send(final) // the client may be gone; the call is recorded either way
	s.log.Info("call", append(attrs, "tokens", totalTokens(rec.usage()))...)
}

// forward sends all chunks but the final one, which it returns so that the
// caller can record the call first. m is the route's ai/fallback model: it
// moves to the next target only while nothing has been sent, ctx is not
// done and the request itself is not at fault (a context overflow would
// overflow the next one too). A client that leaves cancels the provider
// call, which is then not recorded: its usage is unknown.
func forward(
	ctx context.Context,
	m ai.ChatModel,
	req ai.ChatRequest,
	out *proxy.StreamWriter,
) (ai.Message, ai.Chunk, error) {
	var (
		acc   ai.Accumulator
		final ai.Chunk
	)
	for ch, err := range m.Stream(ctx, req) {
		if err != nil {
			return acc.Message(), final, err
		}
		acc.Add(ch)
		if ch.IsFinal() {
			final = ch
			continue
		}
		if err := out.Send(ch); err != nil {
			return acc.Message(), final, err // the client is gone
		}
	}
	if !acc.IsComplete() {
		return acc.Message(), final, ai.ErrIncomplete
	}
	return acc.Message(), final, nil
}

// replayChunks sends each content part as a single chunk: the original
// deltas are not recorded.
func replayChunks(m ai.Message) []ai.Chunk {
	chunks := make([]ai.Chunk, 0, len(m.Content)+1)
	for i, part := range m.Content {
		c := ai.Chunk{
			Index: i, Type: part.Type, Text: part.Text, Signature: part.Signature,
			Redacted: part.Redacted, MediaType: part.MediaType, Data: part.Data,
		}
		if part.ToolCall != nil {
			c.ToolCallID, c.ToolName, c.Args = part.ToolCall.ID, part.ToolCall.Name, string(part.ToolCall.Args)
		}
		chunks = append(chunks, c)
	}
	final := ai.Chunk{StopReason: cmp.Or(m.StopReason, ai.StopEnd), Usage: m.Usage, Provider: m.Provider, Model: m.Model}
	return append(chunks, final)
}

// resultCalls is what serveResult needs to know of a kind of model whose
// call is answered as a whole: classifier, image or embedding.
type resultCalls[Req interface{ Validate() error }, Res result] struct {
	kind ai.ModelType
	// model returns the request's logical model field.
	model func(req *Req) *string
	call  func(ctx context.Context, rt *route, req Req) (Res, error)
	// answer returns the record's field for the result.
	answer func(rec *record) **Res
}

var (
	classifierCalls = resultCalls[ai.ClassifierRequest, ai.ClassifierResult]{
		kind:  ai.ModelTypeClassifier,
		model: func(req *ai.ClassifierRequest) *string { return &req.Model },
		call: func(ctx context.Context, rt *route, req ai.ClassifierRequest) (ai.ClassifierResult, error) {
			return rt.classifier.Classify(ctx, req)
		},
		answer: func(rec *record) **ai.ClassifierResult { return &rec.ClassifierResult },
	}
	imageCalls = resultCalls[ai.ImageRequest, ai.ImageResult]{
		kind:  ai.ModelTypeImage,
		model: func(req *ai.ImageRequest) *string { return &req.Model },
		call: func(ctx context.Context, rt *route, req ai.ImageRequest) (ai.ImageResult, error) {
			return rt.image.Generate(ctx, req)
		},
		answer: func(rec *record) **ai.ImageResult { return &rec.ImageResult },
	}
	embeddingCalls = resultCalls[ai.EmbeddingRequest, ai.EmbeddingResult]{
		kind:  ai.ModelTypeEmbedding,
		model: func(req *ai.EmbeddingRequest) *string { return &req.Model },
		call: func(ctx context.Context, rt *route, req ai.EmbeddingRequest) (ai.EmbeddingResult, error) {
			return rt.embedding.Embed(ctx, req)
		},
		answer: func(rec *record) **ai.EmbeddingResult { return &rec.EmbeddingResult },
	}
)

// result is the result of a call answered as a whole.
type result interface {
	ai.ClassifierResult | ai.ImageResult | ai.EmbeddingResult
}

// serveResult serves a call answered as a whole as handleStream serves a
// chat call. The result is recorded before it is sent, and a failed call
// that was billed is recorded too, so that the quota counts it.
func serveResult[Req interface{ Validate() error }, Res result](
	s *server,
	w http.ResponseWriter,
	r *http.Request,
	calls resultCalls[Req, Res],
) {
	var req Req
	c, ok := s.begin(w, r, calls.kind, &req, calls.model(&req))
	if !ok {
		return
	}
	defer s.end(c)
	// Every target would fail it: it is the client's fault, not theirs.
	if err := req.Validate(); err != nil {
		proxy.WriteError(w, http.StatusBadRequest, proxy.CodeBadRequest, err.Error())
		return
	}
	rec, isFound, ok := s.recorded(w, c)
	if !ok {
		return
	}
	if answer := *calls.answer(&rec); isFound && answer != nil {
		_ = proxy.WriteResult(w, *answer) // the client may be gone
		s.log.Info("call", append(c.logAttrs(), "replayed", true)...)
		return
	}
	if s.isOverQuota(w, c) {
		return
	}

	start := time.Now()
	// A client that leaves cancels the provider call; what it was billed
	// is then unknown, as for a chat call.
	res, err := calls.call(r.Context(), c.route, req)
	if err == nil {
		// Checked before the result is recorded: one that does not encode
		// (a NaN probability) is the model's failure, though it was billed.
		if _, encodeErr := json.Marshal(res); encodeErr != nil {
			err = fmt.Errorf("the model's result does not encode: %w", encodeErr)
		}
	}
	rec = c.newRecord()
	*calls.answer(&rec) = &res
	answeredBy, upstream := rec.answeredBy()
	attrs := append(c.logAttrs(), "provider", answeredBy, "upstream", upstream,
		"ms", time.Since(start).Milliseconds(), "tokens", totalTokens(rec.usage()))
	if err != nil {
		s.failResult(w, rec, err, attrs)
		return
	}
	if c.key == "" {
		// Without a key the call cannot be replayed: only the usage matters.
		rec = rec.withoutAnswer()
	}
	// As in handleStream: a call is answered only once it is counted.
	if err := s.ledger.append(rec); err != nil {
		notRecorded := &proxy.Error{Code: codeLedger, Message: "the call could not be recorded"}
		proxy.WriteFailure(w, http.StatusInternalServerError, failure(notRecorded, rec))
		s.log.Error("ledger", append(attrs, "err", err)...)
		return
	}
	_ = proxy.WriteResult(w, res) // the client may be gone; the call is recorded either way
	s.log.Info("call", attrs...)
}

// failResult replies to a call answered as a whole that failed with err,
// recording it first if it was billed: never replayed, but counted.
func (s *server) failResult(w http.ResponseWriter, rec record, err error, attrs []any) {
	e := proxy.ErrorOf(err) // with the provider's Retry-After
	rec = rec.withoutAnswer()
	rec.Error = e.Code
	if !rec.usage().IsZero() {
		if err := s.ledger.append(rec); err != nil {
			s.log.Error("ledger", append(attrs, "err", err)...)
		}
	}
	proxy.WriteFailure(w, failureStatus(e.Code), failure(e, rec)) // the client may be gone
	s.log.Warn("call failed", append(attrs, "err", err)...)
}

// failure is e, the error reply to the call recorded as rec, with what it
// was billed, and who answered it, when it was billed.
func failure(e *proxy.Error, rec record) *proxy.Error {
	if u := rec.usage(); !u.IsZero() {
		e.Usage = &u
		e.Provider, e.Model = rec.answeredBy()
	}
	return e
}

// failureStatus is the HTTP status of a call answered as a whole that
// failed with code.
func failureStatus(code string) int {
	switch code {
	case proxy.CodeContextOverflow:
		return http.StatusRequestEntityTooLarge // the request is at fault, on any target
	case proxy.CodeRefused:
		// Not a 5xx, which reverse proxies and clients may retry: retrying
		// a refusal gets the same refusal.
		return http.StatusUnprocessableEntity
	case proxy.CodeTransient:
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

func totalTokens(u ai.Usage) int { return u.Input + u.CacheRead + u.CacheWrite + u.Output }

// ---- The ledger ----

// record is one answered call, or a failed call that was billed: one of
// Message, ClassifierResult, ImageResult and EmbeddingResult holds the
// answer with the provider, model and usage that answered, by the model's
// kind. The answer's content is kept only for calls that can be answered
// again: those with a key, which have RequestHash.
//
// Image results are kept with their bytes, although they make the ledger
// grow by megabytes per image: they are the most expensive calls to pay
// twice for. Only their place in the file is kept in memory.
type record struct {
	Time             time.Time            `json:"time"`
	Client           string               `json:"client"`
	Model            string               `json:"model"`
	Key              string               `json:"key,omitempty"`
	RequestHash      string               `json:"request,omitempty"` // SHA-256 of the request body, with Key
	Message          *ai.Message          `json:"message,omitempty"`
	ClassifierResult *ai.ClassifierResult `json:"classifierResult,omitempty"`
	ImageResult      *ai.ImageResult      `json:"imageResult,omitempty"`
	EmbeddingResult  *ai.EmbeddingResult  `json:"embeddingResult,omitempty"`
	// Error is the code of a failed call: counted, never replayed.
	Error string `json:"error,omitempty"`
}

// isComplete reports whether r has an answer: a line cut off by a crash
// has none, or does not decode at all.
func (r record) isComplete() bool {
	return r.Message != nil || r.ClassifierResult != nil || r.ImageResult != nil || r.EmbeddingResult != nil
}

func (r record) isReplayable() bool { return r.RequestHash != "" && r.Error == "" }

func (r record) usage() ai.Usage {
	switch {
	case r.Message != nil && r.Message.Usage != nil:
		return *r.Message.Usage
	case r.ClassifierResult != nil:
		return r.ClassifierResult.Usage
	case r.ImageResult != nil:
		return r.ImageResult.Usage
	case r.EmbeddingResult != nil:
		return r.EmbeddingResult.Usage
	}
	return ai.Usage{}
}

// answeredBy returns the provider and model that answered.
func (r record) answeredBy() (provider, model string) {
	switch {
	case r.Message != nil:
		return r.Message.Provider, r.Message.Model
	case r.ClassifierResult != nil:
		return r.ClassifierResult.Provider, r.ClassifierResult.Model
	case r.ImageResult != nil:
		return r.ImageResult.Provider, r.ImageResult.Model
	case r.EmbeddingResult != nil:
		return r.EmbeddingResult.Provider, r.EmbeddingResult.Model
	}
	return "", ""
}

// withoutAnswer keeps of r what is counted and audited: the usage, and who
// answered. Without its content, r answers no request again.
func (r record) withoutAnswer() record {
	switch {
	case r.Message != nil:
		m := r.Message
		r.Message = &ai.Message{
			Role: m.Role, Provider: m.Provider, Model: m.Model, StopReason: m.StopReason, Usage: m.Usage,
		}
	case r.ClassifierResult != nil:
		res := r.ClassifierResult
		r.ClassifierResult = &ai.ClassifierResult{Usage: res.Usage, Provider: res.Provider, Model: res.Model}
	case r.ImageResult != nil:
		res := r.ImageResult
		r.ImageResult = &ai.ImageResult{Usage: res.Usage, Provider: res.Provider, Model: res.Model}
	case r.EmbeddingResult != nil:
		res := r.EmbeddingResult
		r.EmbeddingResult = &ai.EmbeddingResult{Usage: res.Usage, Provider: res.Provider, Model: res.Model}
	}
	r.RequestHash = ""
	return r
}

// replayKey identifies the calls a record answers: those of its client with
// its key and the same request. A struct key needs no separator that a
// client name could contain, and no string built per lookup.
type replayKey struct{ client, key, requestHash string }

func (r record) replayKey() replayKey {
	return replayKey{client: r.Client, key: r.Key, requestHash: r.RequestHash}
}

type usageKey struct{ client, month string }

func monthOf(t time.Time) string { return t.UTC().Format("2006-01") }

// span is where a record's line is in the ledger file, without its
// newline.
type span struct{ offset, length int64 }

// answered is a replayable record, in time order to expire it.
type answered struct {
	time time.Time
	key  replayKey
}

// ledger is an append-only JSON Lines file of records, and what is derived
// from it: the tokens used per client and month, and where the answers that
// can be replayed are. The answers stay in the file: images would hold
// gigabytes in memory.
type ledger struct {
	mu      sync.Mutex
	f       *os.File
	end     int64 // where the next record starts
	err     error // set when a failed write could not be undone
	usage   map[usageKey]int
	answers map[replayKey]span // within replayWindow
	order   []answered
}

func openLedger(path string, now time.Time) (*ledger, error) {
	openFlags := os.O_RDWR | os.O_CREATE | os.O_APPEND
	f, err := os.OpenFile(path, openFlags, 0o600) //nolint:gosec // G304: the path the operator chose
	if err != nil {
		return nil, err
	}
	l := &ledger{f: f, usage: map[usageKey]int{}, answers: map[replayKey]span{}}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), maxRecordBytes)
	sc.Split(scanLines)
	for sc.Scan() {
		line := sc.Bytes()
		s := span{offset: l.end, length: int64(len(line))}
		l.end += int64(len(line)) + 1
		var rec record
		if json.Unmarshal(line, &rec) != nil || !rec.isComplete() {
			continue // a write cut off by a crash; only the last line can be
		}
		l.add(rec, s, now)
	}
	if err := sc.Err(); err != nil {
		return nil, errors.Join(fmt.Errorf("read %s: %w", path, err), f.Close())
	}
	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if l.end > info.Size() {
		// The last line lacks its newline, cut off by a crash: end it, so
		// that the next record starts on its own line.
		if _, err := f.WriteString("\n"); err != nil {
			return nil, errors.Join(err, f.Close())
		}
	}
	return l, nil
}

// scanLines is bufio.ScanLines without dropping a "\r", so that the lines'
// lengths add up to their offsets.
func scanLines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func (l *ledger) close() error { return l.f.Close() }

// add updates what is derived from the records. l.mu is held, or l is not
// shared yet.
func (l *ledger) add(rec record, s span, now time.Time) {
	l.usage[usageKey{client: rec.Client, month: monthOf(rec.Time)}] += totalTokens(rec.usage())
	if rec.isReplayable() && now.Sub(rec.Time) < replayWindow {
		l.answers[rec.replayKey()] = s
		l.order = append(l.order, answered{time: rec.Time, key: rec.replayKey()})
	}
}

func (l *ledger) expire(now time.Time) {
	var expired int
	for expired < len(l.order) && now.Sub(l.order[expired].time) >= replayWindow {
		delete(l.answers, l.order[expired].key)
		expired++
	}
	l.order = l.order[expired:]
}

func (l *ledger) append(rec record) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if len(line) >= maxRecordBytes {
		// Too large to read back: the usage is what must be kept.
		rec = rec.withoutAnswer()
		if line, err = json.Marshal(rec); err != nil {
			return err
		}
	}
	length := int64(len(line))
	line = append(line, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return l.err
	}
	if _, err := l.f.Write(line); err != nil {
		return l.undo(err)
	}
	if err := l.f.Sync(); err != nil {
		return l.undo(err)
	}
	s := span{offset: l.end, length: length}
	l.end += int64(len(line))
	l.expire(rec.Time)
	l.add(rec, s, rec.Time)
	return nil
}

// undo removes what a failed append wrote: its call is not answered, and
// the next record must start where l.end says.
func (l *ledger) undo(err error) error {
	if truncErr := l.f.Truncate(l.end); truncErr != nil {
		l.err = fmt.Errorf("the ledger is damaged, restart the proxy: %w", errors.Join(err, truncErr))
		return l.err
	}
	return err
}

func (l *ledger) usedTokens(client string, now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.usage[usageKey{client: client, month: monthOf(now)}]
}

// replay returns the record that answered k, read back from the file.
func (l *ledger) replay(k replayKey, now time.Time) (record, bool, error) {
	l.mu.Lock()
	l.expire(now)
	s, ok := l.answers[k]
	l.mu.Unlock()
	if !ok {
		return record{}, false, nil
	}
	line := make([]byte, s.length)
	// Safe beside appends: the file is only ever appended to, past s.
	if _, err := l.f.ReadAt(line, s.offset); err != nil {
		return record{}, false, fmt.Errorf("read the ledger at %d: %w", s.offset, err)
	}
	var rec record
	if err := json.Unmarshal(line, &rec); err != nil {
		return record{}, false, fmt.Errorf("read the ledger at %d: %w", s.offset, err)
	}
	if rec.replayKey() != k {
		return record{}, false, fmt.Errorf("read the ledger at %d: another call's record", s.offset)
	}
	return rec, true, nil
}

// ---- chat: the agent ----

func chat(ctx context.Context, args []string) (err error) {
	flags := flag.NewFlagSet("chat", flag.ExitOnError)
	url := flags.String("url", cmp.Or(os.Getenv("LLMPROXY_URL"), "http://localhost:8080"), "proxy URL")
	modelName := flags.String("model", "", "logical model (default: the first the proxy offers)")
	// Outside the working directory, which is often a repository.
	dir := flags.String("dir", filepath.Join(os.TempDir(), "harness", "llmproxy", "chat"),
		"directory where the conversation is stored")
	system := flags.String("system", "You are a concise, friendly assistant.", "system instructions")
	_ = flags.Parse(args) // ExitOnError

	// The agent's only secret: a token for the proxy, never a provider key.
	token := os.Getenv("LLMPROXY_TOKEN")
	if token == "" {
		return errors.New("LLMPROXY_TOKEN is not set")
	}
	client := &proxy.Client{URL: *url, Token: token}
	catalog, err := client.Models(ctx)
	if err != nil {
		return err
	}
	catalog, err = defaultFirst(catalog, *modelName)
	if err != nil {
		return err
	}
	models := llmproxy.Models{
		Client: client,
		Models: catalog,
		// The conversation ID is on the Path, so it is read per call.
		Key: func(ctx context.Context) string {
			id, _ := conversationOf(session.StateFrom(ctx)) // a malformed ID stopped chat at start
			return llmproxy.Key(ctx, id)
		},
	}
	store, err := filestore.Open(*dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	sess, err := session.Open(ctx, store, session.Latest,
		models,
		instructions(*system),
		compact.Compactor{Compact: compact.Model(models.Model(catalog[0]))},
	)
	if err != nil {
		return err
	}
	if err := startConversation(ctx, sess); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := &term{w: os.Stdout, input: newLineReader(ctx, os.Stdin, os.Stdout)}
	t.printf("Model %s via %s.\n", catalog[0].ID, *url)
	// Recovery is just Run: it finishes an interrupted turn.
	if err := t.turn(ctx, sess); err != nil {
		return err
	}
	for {
		text, ok := t.ask(ctx, "> ")
		if !ok {
			return nil
		}
		if text == "" {
			continue
		}
		if err := sess.Do(ctx, session.Send{Msg: ai.UserText(text)}); err != nil {
			return err
		}
		if err := t.turn(ctx, sess); err != nil {
			return err
		}
	}
}

// conversationType is the Custom step naming the conversation. Step IDs are
// content addressed, so two conversations that start alike share them; the
// ID keeps their idempotency keys apart. It is on the Path, so it survives
// restarts.
const conversationType = "llmproxy.conversation"

type conversation struct {
	ID string `json:"id"`
}

// conversationOf returns the ID of the conversation; empty before
// startConversation wrote it.
func conversationOf(st session.State) (string, error) {
	stored := st.Custom(conversationType)
	if len(stored) == 0 {
		return "", nil
	}
	var c conversation
	if err := json.Unmarshal(stored[0], &c); err != nil {
		return "", fmt.Errorf("read the conversation id: %w", err)
	}
	return c.ID, nil
}

// startConversation gives a new conversation its ID, before its first model
// call.
func startConversation(ctx context.Context, sess *session.Session) error {
	id, err := conversationOf(sess.State())
	if err != nil || id != "" {
		return err
	}
	return sess.Do(ctx, session.AppendCustom{Type: conversationType, Data: agent.JSON(conversation{ID: rand.Text()})})
}

type instructions string

func (instructions) Name() string { return "instructions" }

func (i instructions) Install(b *session.Builder) error {
	b.AddSection("system", string(i))
	return nil
}

// defaultFirst moves the chat model called name to the front of the
// catalog, to be the session's default; an empty name picks the proxy's
// first chat model.
func defaultFirst(catalog []ai.ModelInfo, name string) ([]ai.ModelInfo, error) {
	i := slices.IndexFunc(catalog, func(info ai.ModelInfo) bool {
		return info.Type == ai.ModelTypeChat && (name == "" || info.ID == name)
	})
	if i < 0 {
		return nil, fmt.Errorf("llm proxy: no chat model %q for this token", name)
	}
	return slices.Concat(catalog[i:i+1], catalog[:i], catalog[i+1:]), nil
}

// term renders a session on a terminal and reads the user's messages.
type term struct {
	w         io.Writer
	input     *lineReader
	isMidLine bool
}

func (t *term) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(t.w, format, args...) // nowhere to report a broken terminal
}

func (t *term) endLine() {
	if t.isMidLine {
		t.printf("\n")
		t.isMidLine = false
	}
}

// ask prints prompt and waits for a line; false when the user leaves (end
// of input or Ctrl-C).
func (t *term) ask(ctx context.Context, prompt string) (string, bool) {
	if line, ok := t.input.readLine(ctx, prompt); ok {
		return strings.TrimSpace(line), true
	}
	t.printf("\n")
	return "", false
}

// turn runs the agent until the turn ends, streaming the reply. A failed
// model call (the proxy refusing it included) ends the turn but not the
// program; a failed store write does.
func (t *term) turn(ctx context.Context, sess *session.Session) error {
	for ev, err := range sess.Run(ctx) {
		if err != nil {
			t.endLine()
			if errors.As(err, new(*session.StoreError)) {
				return err
			}
			t.printf("error: %v\n", err)
			return nil
		}
		switch ev.Kind {
		case agent.EventTextDelta:
			if !ev.Thinking && ev.Text != "" {
				t.printf("%s", ev.Text)
				t.isMidLine = !strings.HasSuffix(ev.Text, "\n")
			}
		case agent.EventModelDone:
			if msg := ev.Message; msg != nil && msg.Usage != nil {
				t.endLine()
				t.printf("  [%s/%s · %d tokens]\n", msg.Provider, msg.Model, totalTokens(*msg.Usage))
			}
		case agent.EventCompacted:
			t.endLine()
			t.printf("  (older messages summarized to fit the context window)\n")
		case agent.EventDone:
			t.endLine()
			switch ev.Reason {
			case session.ReasonAborted:
				t.printf("  (stopped)\n")
			case session.ReasonError:
				t.printf("error: %v\n", ev.Err)
			}
		}
	}
	return nil
}

// lineReader reads the user's lines. On a terminal it edits each line
// itself, in raw mode: the terminal's own editing erases one column per
// character, so Backspace leaves half of a wide (CJK) character on screen
// and the cursor out of place. The terminal is raw only while a line is
// read, so output printed in between keeps its newline translation and
// Ctrl-C its signal.
type lineReader struct {
	w       io.Writer
	inFd    int
	outFd   int
	isTTY   bool
	prompts chan string
	lines   chan string
	done    chan struct{} // closed at end of input

	mu        sync.Mutex
	cooked    *xterm.State // set while the terminal is raw
	isStopped bool         // readLine gave up: the terminal must stay cooked
}

// newLineReader reads lines from in until ctx ends; prompts and the line
// being edited are written to out.
func newLineReader(ctx context.Context, in, out *os.File) *lineReader {
	l := &lineReader{
		w:       out,
		inFd:    int(in.Fd()),
		outFd:   int(out.Fd()),
		prompts: make(chan string),
		lines:   make(chan string),
		done:    make(chan struct{}),
	}
	l.isTTY = xterm.IsTerminal(l.inFd) && xterm.IsTerminal(l.outFd)
	go l.serve(ctx, in)
	return l
}

// readLine prints prompt and waits for a line; false at end of input,
// Ctrl-D or Ctrl-C on the terminal, or when ctx ends.
func (l *lineReader) readLine(ctx context.Context, prompt string) (string, bool) {
	select {
	case l.prompts <- prompt:
	case <-l.done:
		return "", false
	case <-ctx.Done():
		return "", false
	}
	select {
	case line := <-l.lines:
		return line, true
	case <-l.done:
		return "", false
	case <-ctx.Done():
		l.stop() // the key that ends the edit may never come
		return "", false
	}
}

// serve reads a line for each prompt. The reader is kept between lines, so
// keys typed ahead or pasted after a newline go to the next line.
func (l *lineReader) serve(ctx context.Context, in io.Reader) {
	defer close(l.done)
	keys := bufio.NewReader(in)
	for {
		var prompt string
		select {
		case prompt = <-l.prompts:
		case <-ctx.Done():
			return
		}
		line, err := l.read(keys, prompt)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				fmt.Fprintln(os.Stderr, "llmproxy: read input:", err)
			}
			return
		}
		select {
		case l.lines <- line:
		case <-ctx.Done():
			return
		}
	}
}

func (l *lineReader) read(keys *bufio.Reader, prompt string) (string, error) {
	if l.isTTY {
		return l.edit(keys, prompt)
	}
	_, _ = io.WriteString(l.w, prompt)
	line, err := keys.ReadString('\n')
	if errors.Is(err, io.EOF) && line != "" {
		err = nil // the last line has no newline
	}
	return strings.TrimSuffix(line, "\n"), err
}

// Control characters a raw terminal sends for these keys.
const (
	keyCtrlC     = 0x03
	keyCtrlD     = 0x04
	keyCtrlU     = 0x15
	keyCtrlW     = 0x17
	keyEscape    = 0x1b
	keyBackspace = 0x7f
)

// edit reads keys until Enter. Ctrl-D on an empty line and Ctrl-C end the
// input as io.EOF.
func (l *lineReader) edit(keys *bufio.Reader, prompt string) (string, error) {
	if err := l.makeRaw(); err != nil {
		return "", err
	}
	defer l.restore()
	var line []rune
	var row int
	var isDrawn bool
	for {
		// A paste arrives in one read: draw once it is all in, not per key.
		if !isDrawn && keys.Buffered() == 0 {
			row = l.draw(prompt, line, row)
			isDrawn = true
		}
		key, _, err := keys.ReadRune()
		if err != nil {
			return "", err
		}
		length := len(line)
		switch key {
		case '\r', '\n':
			l.draw(prompt, line, row)
			_, _ = io.WriteString(l.w, "\r\n") // raw mode does not turn "\n" into "\r\n"
			return string(line), nil
		case keyBackspace, '\b':
			line = line[:max(len(line)-1, 0)]
		case keyCtrlW:
			line = []rune(strings.TrimRightFunc(strings.TrimRightFunc(string(line), unicode.IsSpace), isNotSpace))
		case keyCtrlU:
			line = nil
		case keyCtrlC:
			l.draw(prompt, line, row)
			return "", io.EOF
		case keyCtrlD:
			if len(line) == 0 {
				l.draw(prompt, line, row)
				return "", io.EOF
			}
		case keyEscape: // an arrow key, for instance: ignored
			skipEscape(keys)
		default:
			if unicode.IsPrint(key) {
				line = append(line, key)
			}
		}
		if len(line) != length {
			isDrawn = false
		}
	}
}

func isNotSpace(r rune) bool { return !unicode.IsSpace(r) }

// skipEscape reads the rest of an escape sequence ("\x1b[A", "\x1bOP"…).
func skipEscape(keys *bufio.Reader) {
	key, _, err := keys.ReadRune()
	isIntroducer := key == '[' || key == 'O'
	if err != nil || !isIntroducer {
		return
	}
	for {
		key, _, err = keys.ReadRune()
		isFinalByte := key >= 0x40 && key <= 0x7e
		if err != nil || isFinalByte {
			return
		}
	}
}

// draw rewrites the prompt and line, starting row rows above the cursor,
// and returns the row the cursor ends on. The rows are counted because a
// long line wraps, and "\r" alone returns only to the start of the last row.
func (l *lineReader) draw(prompt string, line []rune, row int) int {
	var b strings.Builder
	b.WriteByte('\r')
	if row > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", row)
	}
	b.WriteString("\x1b[J") // clear to the end of the screen
	b.WriteString(prompt)
	b.WriteString(string(line))
	_, _ = io.WriteString(l.w, b.String()) // nowhere to report a broken terminal
	cols, _, err := xterm.GetSize(l.outFd)
	if err != nil {
		cols = 80
	}
	return cursorRow(prompt+string(line), cols)
}

// cursorRow returns the row the cursor is on after s is written from the
// start of a row cols columns wide. A character that does not fit wraps
// whole, and the cursor stays on a full row until the next character.
func cursorRow(s string, cols int) int {
	var row, col int
	for _, r := range s {
		w := runeWidth(r)
		if col > 0 && col+w > cols {
			row++
			col = 0
		}
		col += w
	}
	return row
}

// runeWidth returns the columns r takes on a terminal: two for wide (CJK)
// characters, none for combining marks.
func runeWidth(r rune) int {
	if unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	}
	return 1
}

func (l *lineReader) makeRaw() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.isStopped {
		return io.EOF
	}
	cooked, err := xterm.MakeRaw(l.inFd)
	if err != nil {
		return err
	}
	l.cooked = cooked
	return nil
}

func (l *lineReader) restore() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.restoreLocked()
}

func (l *lineReader) restoreLocked() {
	if l.cooked != nil {
		_ = xterm.Restore(l.inFd, l.cooked) // nowhere to report a broken terminal
		l.cooked = nil
	}
}

// stop restores the terminal for good, even while serve waits for a key.
func (l *lineReader) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.isStopped = true
	l.restoreLocked()
}
