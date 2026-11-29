package httpclient

import (
	"net/http"
	"testing"
	"time"
)

func TestNew(t *testing.T) {
	c := New(time.Minute)
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout != time.Minute {
		t.Fatalf("transport = %+v", c.Transport)
	}
	if tr == http.DefaultTransport || http.DefaultTransport.(*http.Transport).ResponseHeaderTimeout != 0 {
		t.Fatal("the default transport was changed")
	}
}
