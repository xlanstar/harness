// Command hello is the smallest agent: it answers one message and exits.
//
// Usage:
//
//	export ANTHROPIC_API_KEY=...   # or OPENAI_API_KEY (and OPENAI_BASE_URL), OPENROUTER_API_KEY,
//	                               # AZURE_OPENAI_API_KEY, GEMINI_API_KEY…
//	go run ./examples/hello "Why is the sky blue?"
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/provider"
	"github.com/xlanstar/harness/ai/retry"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, strings.Join(os.Args[1:], " "))
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "hello:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, prompt string) error {
	if prompt == "" {
		return errors.New("usage: hello <message>")
	}
	model, err := provider.FromEnv("", "", provider.WithRetry(retry.Policy{}))
	if err != nil {
		return err
	}
	sess, err := session.Open(ctx, memstore.New(), "", assistant{model: model})
	if err != nil {
		return err
	}
	if err := sess.Do(ctx, session.Send{Msg: ai.UserText(prompt)}); err != nil {
		return err
	}
	for ev, err := range sess.Run(ctx) {
		if err != nil {
			return err
		}
		if ev.Kind == agent.EventTextDelta && !ev.Thinking {
			fmt.Print(ev.Text)
		}
		if ev.Kind == agent.EventDone && ev.Err != nil {
			return ev.Err
		}
	}
	fmt.Println()
	return nil
}

// assistant is the whole configuration: one model.
type assistant struct{ model ai.ChatModel }

func (a assistant) Install(b *session.Builder) error {
	b.AddModel("main", a.model)
	return nil
}
