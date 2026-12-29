// Command customfetcher shows a custom web.Fetcher: web_fetch reads pages
// through Jina Reader (https://jina.ai/reader), which renders them in a
// browser, instead of the built-in direct fetcher. Jina sees every URL read.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	go run ./examples/customfetcher "Summarize https://go.dev/blog/"
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/retry"
	"github.com/xlanstar/harness/extension/web"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

// jina is a web.Fetcher: one method that turns a URL into a page of text.
type jina struct{}

func (jina) Fetch(ctx context.Context, url string) (web.Page, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://r.jina.ai/"+url, nil)
	if err != nil {
		return web.Page{}, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return web.Page{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return web.Page{}, fmt.Errorf("jina: http %s", resp.Status) // the model sees errors as the tool result
	}
	var out struct {
		Data struct {
			URL     string `json:"url"`
			Title   string `json:"title"`
			Content string `json:"content"` // Markdown
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return web.Page{}, err
	}
	return web.Page{URL: out.Data.URL, Title: out.Data.Title, Text: out.Data.Content}, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, strings.Join(os.Args[1:], " "))
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "customfetcher:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, question string) error {
	if question == "" {
		return errors.New("usage: customfetcher <question naming the pages to read>")
	}
	model, err := provider.FromEnv("", "", provider.WithRetry(retry.Policy{}))
	if err != nil {
		return err
	}
	sess, err := session.Open(ctx, memstore.New(), "",
		assistant{model: model},
		web.Tools{Fetch: jina{}}, // no Search: only web_fetch
	)
	if err != nil {
		return err
	}
	if err := sess.Do(ctx, session.Send{Msg: ai.UserText(question)}); err != nil {
		return err
	}
	for ev, err := range sess.Run(ctx) {
		if err != nil {
			return err
		}
		if ev.Kind == agent.EventToolStart {
			fmt.Fprintf(os.Stderr, "→ %s %s\n", ev.Tool, ev.Args)
		}
		if ev.Kind == agent.EventDone {
			if ev.Err != nil {
				return ev.Err
			}
			fmt.Println(ev.Text)
		}
	}
	return nil
}

type assistant struct{ model ai.ChatModel }

func (a assistant) Install(b *session.Builder) error {
	b.AddModel("main", a.model)
	b.AddSection("system", "Read the pages the user names with web_fetch, and cite the URLs you used.")
	return nil
}
