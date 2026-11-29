package typesafe_test

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/xlanstar/harness/ai/api/systemone"
	"github.com/xlanstar/harness/ai/internal/httpclient"
	"github.com/xlanstar/harness/ai/provider/typesafe"
)

func TestNew(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "env")
	tests := []struct {
		name       string
		apiKey     string
		wantAPIKey string
	}{
		{name: "key given", apiKey: "k", wantAPIKey: "k"},
		{name: "key from the environment", apiKey: "", wantAPIKey: "env"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := typesafe.New(tt.apiKey, "jev-latest")

			if tr, ok := m.HTTPClient.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != httpclient.ResultTimeout {
				t.Fatalf("transport = %+v", tr)
			}
			want := systemone.Model{
				Provider: typesafe.Provider, BaseURL: typesafe.BaseURL, APIKey: tt.wantAPIKey, ID: "jev-latest",
				ImageInput: systemone.ImageInputAssets, HTTPClient: m.HTTPClient,
			}
			if !reflect.DeepEqual(*m, want) {
				t.Errorf("New() = %+v, want %+v", *m, want)
			}
		})
	}
}
