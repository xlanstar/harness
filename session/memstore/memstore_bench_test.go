package memstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
)

// BenchmarkPath reads the Path from the root to the last step of a chain,
// as every Open of a session does.
func BenchmarkPath(b *testing.B) {
	ctx := context.Background()
	for _, steps := range []int{100, 1_600} {
		s := memstore.New()
		var parent string
		for i := range steps {
			id := fmt.Sprint("s", i)
			step := session.Step{
				ID:       id,
				ParentID: parent,
				Kind:     session.KindCustom,
				Body:     json.RawMessage(`{}`),
				Time:     time.Unix(0, 0).UTC(),
			}
			if err := s.Append(ctx, step); err != nil {
				b.Fatal(err)
			}
			parent = id
		}
		b.Run(fmt.Sprintf("steps=%d", steps), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := s.Path(ctx, session.Latest); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
