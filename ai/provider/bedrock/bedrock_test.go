package bedrock

import (
	"net/http"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/catalog"
	"github.com/xlanstar/harness/ai/internal/httpclient"
)

func TestNew(t *testing.T) {
	m := New("eu-west-1", "global.anthropic.claude-sonnet-4-6")
	if m.Provider != Provider || m.Region != "eu-west-1" || m.ID != "global.anthropic.claude-sonnet-4-6" ||
		m.Compat.MaxImages != maxImages {
		t.Fatalf("model = %+v", m)
	}
	if tr, ok := m.HTTPClient.Transport.(*http.Transport); !ok ||
		tr.ResponseHeaderTimeout != httpclient.ResponseHeaderTimeout {
		t.Fatalf("transport = %+v", tr)
	}
	want, ok := catalog.Lookup(Provider, ai.ModelTypeChat, "global.anthropic.claude-sonnet-4-6")
	if info := m.Info(); !ok || info.Provider != Provider || !info.Thinking || info.ContextWindow != want.ContextWindow ||
		info.MaxOutput != want.MaxOutput || info.Pricing != want.Pricing || !info.Images || !info.Documents {
		t.Fatalf("info = %+v, want the catalog's %+v", info, want)
	}
	oss, _ := catalog.Lookup(Provider, ai.ModelTypeChat, "openai.gpt-oss-20b")
	if m := New("", "openai.gpt-oss-20b"); !m.TextOnly || m.MaxOutput == 0 || m.MaxOutput != oss.MaxOutput {
		t.Fatalf("gpt-oss = %+v", m)
	}
	if m := New("", "amazon.nova-unknown"); m.MaxOutput != 0 || m.Pricing.Input != 0 {
		t.Fatalf("unknown model = %+v", m)
	}
}
