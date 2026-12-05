// Command customsearcher shows a custom web.Searcher: web_search backed by
// the Tavily search API instead of a built-in provider.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	export TAVILY_API_KEY=tvly-...
//	go run ./examples/customsearcher "What changed in the latest Go release?"
package main

import (
	"bytes"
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
	"github.com/xlanstar/harness/extension/web"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

// tavily is a web.Searcher: one method that turns a query into hits.
type tavily struct{ apiKey string }

func (t tavily) Search(ctx context.Context, q web.Query) ([]web.Hit, error) {
	body, err := json.Marshal(map[string]any{"query": q.Text, "max_results": q.Limit})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+t.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tavily: HTTP %s", resp.Status) // the model sees errors as the tool result
	}
	var out struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	hits := make([]web.Hit, 0, len(out.Results))
	for _, r := range out.Results {
		hits = append(hits, web.Hit{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return hits, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, strings.Join(os.Args[1:], " "))
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "customsearcher:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, question string) error {
	apiKey := os.Getenv("TAVILY_API_KEY")
	if question == "" || apiKey == "" {
		return errors.New("usage: TAVILY_API_KEY=... customsearcher <question>")
	}
	model, err := provider.FromEnv("", "")
	if err != nil {
		return err
	}
	sess, err := session.Open(ctx, memstore.New(), "",
		assistant{model: model},
		web.Tools{Search: tavily{apiKey: apiKey}}, // web_fetch uses the default fetcher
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
	b.AddSection("system", "Answer with web_search and web_fetch, and cite the URLs you used.")
	return nil
}
