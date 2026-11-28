package typesafe_test

import (
	"reflect"
	"testing"

	"github.com/futurenestit/harness/ai/api/systemone"
	"github.com/futurenestit/harness/ai/provider/typesafe"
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

			want := systemone.Model{
				Provider: typesafe.Provider, BaseURL: typesafe.BaseURL, APIKey: tt.wantAPIKey, ID: "jev-latest",
				ImageInput: systemone.ImageInputAssets,
			}
			if !reflect.DeepEqual(*m, want) {
				t.Errorf("New() = %+v, want %+v", *m, want)
			}
		})
	}
}
