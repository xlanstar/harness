package bedrock

import (
	"net/http"
	"testing"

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
	if info := m.Info(); info.Provider != Provider || !info.Thinking || info.ContextWindow != 1_000_000 ||
		info.MaxOutput != 64_000 || info.Pricing.Input != 3 || !info.Images || !info.Documents {
		t.Fatalf("info = %+v", info)
	}
	if m := New("", "openai.gpt-oss-20b"); !m.TextOnly || m.MaxOutput != 16_384 {
		t.Fatalf("gpt-oss = %+v", m)
	}
	if m := New("", "amazon.nova-unknown"); m.MaxOutput != 0 || m.Pricing.Input != 0 {
		t.Fatalf("unknown model = %+v", m)
	}
}
