package retry

import (
	"testing"
	"time"
)

func TestPolicy_delay(t *testing.T) {
	for _, tc := range []struct {
		p    Policy
		n    int
		want time.Duration // before the random part
	}{
		{n: 1, want: 2 * time.Second},
		{n: 3, want: 8 * time.Second},
		{n: 6, want: 60 * time.Second},
		{n: 1000, want: 60 * time.Second},
		{p: Policy{BaseDelay: time.Second, MaxDelay: 3 * time.Second}, n: 2, want: 2 * time.Second},
		{p: Policy{BaseDelay: time.Second, MaxDelay: 3 * time.Second}, n: 3, want: 3 * time.Second},
		{p: Policy{BaseDelay: time.Minute, MaxDelay: time.Second}, n: 1, want: time.Second},
	} {
		for range 100 {
			if d := tc.p.delay(tc.n); d < tc.want/2 || d > tc.want {
				t.Fatalf("%+v: delay(%d) = %v, want in [%v, %v]", tc.p, tc.n, d, tc.want/2, tc.want)
			}
		}
		fixed := tc.p
		fixed.Jitter = NoJitter
		if d := fixed.delay(tc.n); d != tc.want {
			t.Fatalf("%+v: NoJitter delay(%d) = %v, want %v", tc.p, tc.n, d, tc.want)
		}
	}
}
