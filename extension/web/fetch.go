package web

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

// Page is a web page read as text.
type Page struct {
	URL   string `json:"url"` // after redirects
	Title string `json:"title,omitempty"`
	// Text is Markdown for HTML pages, and the body as is for other text.
	Text string `json:"text"`
}

// Fetcher reads web pages for the web_fetch tool. Implement it to read
// pages another way, for example through a rendering service for pages
// built by scripts. It must honor ctx; errors are reported to the model.
type Fetcher interface {
	Fetch(ctx context.Context, url string) (Page, error)
}

// FetcherFunc adapts a function to a Fetcher.
type FetcherFunc func(ctx context.Context, url string) (Page, error)

// Fetch implements Fetcher.
func (f FetcherFunc) Fetch(ctx context.Context, url string) (Page, error) { return f(ctx, url) }

// StatusError is a response with an error status, as returned by HTTP and
// the searchers. A Fetcher wrapping HTTP can use the code to decide what to
// try next, for example another way to read a page that refuses bots.
type StatusError struct {
	Code   int
	Status string // as in http.Response, for example "404 Not Found"
	Body   string // the start of the body when it may say why; often empty
}

func (e *StatusError) Error() string {
	if e.Body == "" {
		return "http " + e.Status
	}
	return "http " + e.Status + ": " + e.Body
}

// DefaultMaxBodyBytes is how much of a response HTTP reads by default.
const DefaultMaxBodyBytes = 2 << 20

const defaultUserAgent = "Mozilla/5.0 (compatible; futurenestit-ai-web/1.0)"

// HTTP is the Fetcher that reads pages directly. HTML becomes Markdown;
// other text (plain, Markdown, JSON, XML) is returned as is, decoded to
// UTF-8; binary content such as images and PDFs is refused.
type HTTP struct {
	// Client sends the requests. Nil uses a PublicClient shared by every
	// HTTP fetcher; set it to reach private addresses or to use a proxy.
	Client *http.Client
	// MaxBodyBytes caps how much of a response is read; the rest is
	// dropped. Zero means DefaultMaxBodyBytes.
	MaxBodyBytes int64
	// UserAgent is sent with every request; empty sends a generic one.
	UserAgent string
}

var sharedPublicClient = sync.OnceValue(PublicClient)

// acceptHeader asks for Markdown first: sites that serve it to agents
// (for example through Cloudflare) skip the HTML conversion.
const acceptHeader = "text/markdown, text/html;q=0.9, text/plain;q=0.8, application/json;q=0.8, */*;q=0.5"

// Fetch implements Fetcher.
func (h HTTP) Fetch(ctx context.Context, rawURL string) (Page, error) {
	u, err := parseWebURL(rawURL)
	if err != nil {
		return Page{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Page{}, err
	}
	req.Header.Set("Accept", acceptHeader)
	req.Header.Set("User-Agent", cmp.Or(h.UserAgent, defaultUserAgent))
	client := h.Client
	if client == nil {
		client = sharedPublicClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		return Page{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return Page{}, fmt.Errorf("%s: %w", rawURL, &StatusError{Code: resp.StatusCode, Status: resp.Status})
	}
	maxBodyBytes := h.MaxBodyBytes
	if maxBodyBytes <= 0 {
		maxBodyBytes = DefaultMaxBodyBytes
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return Page{}, fmt.Errorf("%s: %w", rawURL, err)
	}
	finalURL := resp.Request.URL
	page, err := decode(body, resp.Header.Get("Content-Type"), finalURL)
	if err != nil {
		return Page{}, fmt.Errorf("%s: %w", rawURL, err)
	}
	page.URL = finalURL.String()
	return page, nil
}

func parseWebURL(rawURL string) (*url.URL, error) {
	// url.Parse lowercases the scheme, so HTTPS://... is accepted too.
	u, err := url.Parse(rawURL)
	isWebURL := err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
	if !isWebURL {
		return nil, fmt.Errorf("%q is not an http or https url", rawURL)
	}
	return u, nil
}

// decode turns a response body into a Page, by media type.
func decode(body []byte, contentType string, base *url.URL) (Page, error) {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch {
	case mediaType == "text/html", mediaType == "application/xhtml+xml":
		r, err := charset.NewReader(bytes.NewReader(body), contentType)
		if err != nil {
			return Page{}, err
		}
		doc, err := html.Parse(r)
		if err != nil {
			return Page{}, err
		}
		title, text := pageMarkdown(doc, base)
		return Page{Title: title, Text: text}, nil
	case isText(mediaType, body):
		r, err := charset.NewReader(bytes.NewReader(body), contentType)
		if err != nil {
			return Page{}, err
		}
		text, err := io.ReadAll(r)
		if err != nil {
			return Page{}, err
		}
		return Page{Text: strings.ToValidUTF8(string(text), "\uFFFD")}, nil
	}
	if mediaType == "" {
		return Page{}, errors.New("binary content, not text")
	}
	return Page{}, fmt.Errorf("%s content, not text", mediaType)
}

// isText reports whether a body of mediaType can be read as text. Without
// a media type, the body is sniffed for the NUL bytes of binary data.
func isText(mediaType string, body []byte) bool {
	switch {
	case strings.HasPrefix(mediaType, "text/"):
		return true
	case mediaType == "":
		return bytes.IndexByte(body[:min(len(body), 8000)], 0) < 0
	}
	subtype, _ := strings.CutPrefix(mediaType, "application/")
	isTextual := subtype == "json" || subtype == "xml" || subtype == "javascript" ||
		subtype == "x-yaml" || subtype == "yaml" ||
		strings.HasSuffix(subtype, "+json") || strings.HasSuffix(subtype, "+xml")
	return subtype != mediaType && isTextual
}

// PublicClient returns an HTTP client that connects only to public
// addresses, so that a model cannot make the agent read internal services
// (SSRF). The check is on the resolved address of every connection,
// redirects included, so DNS tricks do not get around it. Proxies from the
// environment are not used: a proxy would connect on the client's behalf,
// bypassing the check. Requests time out after 30 seconds.
func PublicClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:        10 * time.Second,
		ControlContext: refuseNonPublic,
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = dialer.DialContext
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}

func refuseNonPublic(_ context.Context, _, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	if ip := addrPort.Addr().Unmap(); !isPublic(ip) {
		return fmt.Errorf("refusing to connect to non-public address %s", ip)
	}
	return nil
}

// sharedAddressSpace is carrier-grade NAT (RFC 6598): not routable on the
// internet, but not covered by IsPrivate.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

func isPublic(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !sharedAddressSpace.Contains(ip)
}
