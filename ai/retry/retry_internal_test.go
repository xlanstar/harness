package retry

import (
	"testing"
	"time"
)

func TestDelay(t *testing.T) {
	for _, tc := range []struct {
		p    Policy
		n    int
		want time.Duration // before the random part
	}{
		{Policy{}, 1, 2 * time.Second},
		{Policy{}, 3, 8 * time.Second},
		{Policy{}, 6, 60 * time.Second},
		{Policy{}, 1000, 60 * time.Second},
		{Policy{BaseDelay: time.Second, MaxDelay: 3 * time.Second}, 2, 2 * time.Second},
		{Policy{BaseDelay: time.Second, MaxDelay: 3 * time.Second}, 3, 3 * time.Second},
		{Policy{BaseDelay: time.Minute, MaxDelay: time.Second}, 1, time.Second},
	} {
		for range 100 {
			if d := tc.p.delay(tc.n); d < tc.want/2 || d > tc.want {
				t.Fatalf("%+v: delay(%d) = %v, want in [%v, %v]", tc.p, tc.n, d, tc.want/2, tc.want)
			}
		}
	}
}
