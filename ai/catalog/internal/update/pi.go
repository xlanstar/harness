package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/xlanstar/harness/ai"
)

// origin is where a provider's entries come from in pi's data, in the
// table's order.
type origin struct {
	provider string
	// file is pi's data file, in dist/providers/data of the package.
	file string
	// includes picks the models of the file to take; nil takes them all.
	includes func(id string) bool
	// hasClassifiers takes the classifier models too.
	hasClassifiers bool
	// comment heads the provider's entries in the table, one line per
	// line of the comment.
	comment string
}

// The aggregators serve hundreds of models; only the families whose rules
// harness knows (ai/internal/claude, ai/internal/gpt) are taken, and on
// OpenRouter not the ":batch", ":free"… variants.
var (
	origins = []origin{
		{provider: "anthropic", file: "anthropic.json", comment: "Anthropic."},
		{provider: "openai", file: "openai.json", hasClassifiers: true, comment: "OpenAI."},
		{
			provider: "openai-codex", file: "openai-codex.json",
			comment: "OpenAI Codex: ChatGPT subscriptions are not billed by the token; the\nprices are the API's.",
		},
		{
			provider: "openrouter", file: "openrouter.json", includes: isOpenRouterModel,
			comment: "OpenRouter: it reports the cost it charged, so the prices only fill in\nfor replies that lack it.",
		},
		{provider: "bedrock", file: "amazon-bedrock.json", includes: bedrockModel.MatchString, comment: "Amazon Bedrock."},
		{provider: "google", file: "google.json", comment: "Google."},
		{provider: "deepseek", file: "deepseek.json", comment: "DeepSeek: the peak-hour prices, which off-peak hours halve."},
	}
	bedrockModel = regexp.MustCompile(`^(?:[a-z-]+\.)?(?:anthropic|openai)\.`)
)

// retained holds the models pi no longer lists that are known to be still
// served at these values, each with its evidence. Without an entry here a
// model pi drops leaves the table (see merge); pi's own data wins again
// once it lists the model.
var retained = []ai.ModelInfo{}

func isOpenRouterModel(id string) bool {
	isFamily := strings.HasPrefix(id, "anthropic/") || strings.HasPrefix(id, "openai/")
	return isFamily && !strings.Contains(id, ":")
}

func providerRank(provider string) int {
	return slices.IndexFunc(origins, func(o origin) bool { return o.provider == provider })
}

const (
	registryURL = "https://registry.npmjs.org/@earendil-works/pi-ai/latest"
	// tarballPrefix keeps the download on the registry the version came from.
	tarballPrefix = "https://registry.npmjs.org/@earendil-works/pi-ai/-/"
	dataDir       = "package/dist/providers/data/"
	maxDownload   = 256 << 20
)

// source is pi's data: the content of each origin's file.
type source struct {
	version string
	files   map[string][]byte
}

func loadSource(ctx context.Context, dir string) (source, error) {
	if dir == "" {
		return fetchSource(ctx)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return source{}, err
	}
	defer func() { _ = root.Close() }()
	src := source{version: "from " + dir, files: map[string][]byte{}}
	for _, o := range origins {
		b, err := root.ReadFile(o.file)
		if err != nil {
			return source{}, err
		}
		src.files[o.file] = b
	}
	return src, nil
}

func fetchSource(ctx context.Context) (source, error) {
	meta, err := download(ctx, registryURL)
	if err != nil {
		return source{}, err
	}
	var latest struct {
		Version string `json:"version"`
		Dist    struct {
			Tarball   string `json:"tarball"`
			Integrity string `json:"integrity"`
		} `json:"dist"`
	}
	if err := json.Unmarshal(meta, &latest); err != nil {
		return source{}, fmt.Errorf("%s: %w", registryURL, err)
	}
	if !strings.HasPrefix(latest.Dist.Tarball, tarballPrefix) {
		return source{}, fmt.Errorf("tarball %q is not on %s", latest.Dist.Tarball, tarballPrefix)
	}
	tgz, err := download(ctx, latest.Dist.Tarball)
	if err != nil {
		return source{}, err
	}
	if err := checkIntegrity(tgz, latest.Dist.Integrity); err != nil {
		return source{}, fmt.Errorf("%s: %w", latest.Dist.Tarball, err)
	}
	files, err := extractData(tgz)
	if err != nil {
		return source{}, fmt.Errorf("%s: %w", latest.Dist.Tarball, err)
	}
	return source{version: latest.Version, files: files}, nil
}

func download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxDownload+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	if len(b) > maxDownload {
		return nil, fmt.Errorf("%s: larger than %d bytes", url, maxDownload)
	}
	return b, nil
}

// checkIntegrity checks b against an npm integrity string (Subresource
// Integrity, "sha512-<base64>").
func checkIntegrity(b []byte, integrity string) error {
	want, isSHA512 := strings.CutPrefix(integrity, "sha512-")
	if !isSHA512 {
		return fmt.Errorf("integrity %q is not sha512", integrity)
	}
	sum := sha512.Sum512(b)
	got := base64.StdEncoding.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return errors.New("integrity mismatch")
	}
	return nil
}

func extractData(tgz []byte) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, o := range origins {
		wanted[dataDir+o.file] = true
	}
	files := map[string][]byte{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !wanted[h.Name] {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, maxDownload+1))
		if err != nil {
			return nil, err
		}
		if len(b) > maxDownload {
			return nil, fmt.Errorf("%s: larger than %d bytes", h.Name, maxDownload)
		}
		files[strings.TrimPrefix(h.Name, dataDir)] = b
	}
	for name := range wanted {
		if _, ok := files[strings.TrimPrefix(name, dataDir)]; !ok {
			return nil, fmt.Errorf("%s: not in the package", name)
		}
	}
	return files, nil
}

// piModel is a model of pi's data files, which group them by API:
// {"<api>": {"<type>:<id>": model}}.
type piModel struct {
	ID            string   `json:"id"`
	Type          string   `json:"type"`
	Reasoning     bool     `json:"reasoning"`
	Input         []string `json:"input"`
	ContextWindow int      `json:"contextWindow"`
	MaxTokens     int      `json:"maxTokens"`
	Cost          piCost   `json:"cost"`
}

type piPrices struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

type piCost struct {
	piPrices
	Tiers []piTier `json:"tiers"`
}

type piTier struct {
	piPrices
	InputTokensAbove int `json:"inputTokensAbove"`
}

// models returns the entries of every origin, and why the models left out
// were.
func (s source) models() ([]ai.ModelInfo, []string, error) {
	var (
		entries []ai.ModelInfo
		skipped []string
	)
	seen := map[key]bool{}
	for _, o := range origins {
		var groups map[string]map[string]piModel
		if err := json.Unmarshal(s.files[o.file], &groups); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", o.file, err)
		}
		// Sorted, so that a model listed under two APIs resolves the same
		// way on every run.
		for _, api := range slices.Sorted(maps.Keys(groups)) {
			for _, name := range slices.Sorted(maps.Keys(groups[api])) {
				m := groups[api][name]
				typ, isTaken := o.takes(m)
				if !isTaken {
					continue
				}
				info, err := modelInfo(o.provider, typ, m)
				k := key{provider: o.provider, typ: typ, id: m.ID}
				switch {
				case seen[k]:
					continue
				case err != nil:
					skipped = append(skipped, fmt.Sprintf("`%v`: %v", k, err))
					continue
				}
				seen[k] = true
				entries = append(entries, info)
			}
		}
	}
	slices.Sort(skipped)
	return entries, skipped, nil
}

func (o origin) takes(m piModel) (ai.ModelType, bool) {
	if o.includes != nil && !o.includes(m.ID) {
		return "", false
	}
	switch {
	case m.Type == "chat":
		return ai.ModelTypeChat, true
	case m.Type == "classifier" && o.hasClassifiers:
		return ai.ModelTypeClassifier, true
	}
	return "", false
}

func modelInfo(provider string, typ ai.ModelType, m piModel) (ai.ModelInfo, error) {
	pricing, err := m.Cost.pricing()
	if err != nil {
		return ai.ModelInfo{}, err
	}
	info := ai.ModelInfo{
		Provider: provider, ID: m.ID, Type: typ, ContextWindow: m.ContextWindow, MaxOutput: m.MaxTokens,
		Thinking: m.Reasoning, Images: slices.Contains(m.Input, "image"), Tools: typ == ai.ModelTypeChat,
		Pricing: pricing,
	}
	applyDepartures(&info)
	if err := check(info); err != nil {
		return ai.ModelInfo{}, err
	}
	return info, nil
}

func (c piCost) pricing() (ai.Pricing, error) {
	p := c.piPrices.pricing()
	switch len(c.Tiers) {
	case 0:
	case 1:
		long := c.Tiers[0].pricing()
		p.LongContext, p.LongContextThreshold = &long, c.Tiers[0].InputTokensAbove
	default:
		return ai.Pricing{}, fmt.Errorf("%d price tiers, ai.Pricing has one", len(c.Tiers))
	}
	return p, nil
}

func (p piPrices) pricing() ai.Pricing {
	return ai.Pricing{Input: p.Input, Output: p.Output, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite}
}

// applyDepartures corrects pi's data where it does not match what the
// adapters are billed.
func applyDepartures(info *ai.ModelInfo) {
	// One-hour cache writes cost twice the input price, as pi prices them
	// without listing it.
	if isClaude := strings.Contains(info.ID, "claude-"); isClaude {
		info.Pricing.CacheWriteLong = 2 * info.Pricing.Input
		if long := info.Pricing.LongContext; long != nil {
			long.CacheWriteLong = 2 * long.Input
		}
	}
	// Sonnet 4.5 reaches 1M only with the context-1m beta header, which the
	// Anthropic adapter does not send, so its long-context price never
	// applies either.
	if info.Provider == "anthropic" && strings.HasPrefix(info.ID, "claude-sonnet-4-5") {
		info.ContextWindow = min(info.ContextWindow, 200_000)
		info.Pricing.LongContext, info.Pricing.LongContextThreshold = nil, 0
	}
	// The Decisions API bills input tokens only; pi lists the input price
	// as the cache prices too.
	if info.Type == ai.ModelTypeClassifier {
		info.Pricing = inputPricing(info.Pricing)
	}
}

func inputPricing(p ai.Pricing) ai.Pricing {
	only := ai.Pricing{Input: p.Input, LongContextThreshold: p.LongContextThreshold}
	if p.LongContext != nil {
		only.LongContext = &ai.Pricing{Input: p.LongContext.Input}
	}
	return only
}

// check leaves out what the table must not hold: a free or unpriced model
// (a zero price is harder to notice than a missing model) and limits that
// cannot be right.
func check(info ai.ModelInfo) error {
	switch {
	case info.Pricing.Input <= 0:
		return errors.New("no input price")
	case info.ContextWindow <= 0:
		return errors.New("no context window")
	case info.Type == ai.ModelTypeChat && info.MaxOutput <= 0:
		return errors.New("no output limit")
	case info.MaxOutput > info.ContextWindow:
		return fmt.Errorf("output limit %d above the context window %d", info.MaxOutput, info.ContextWindow)
	}
	return nil
}
