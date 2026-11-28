package codemode_test

import (
	"fmt"
	"testing"

	. "github.com/futurenestit/harness/ai/aitest"
	"github.com/futurenestit/harness/extension/codemode"
	"github.com/futurenestit/harness/session"
	"github.com/futurenestit/harness/session/memstore"
)

// BenchmarkStoredValues folds the store writes of a Path, as every script
// run does: the cost grows with all writes of the session, not with the
// keys stored.
func BenchmarkStoredValues(b *testing.B) {
	for _, writes := range []int{1_000, 10_000} {
		sess, err := session.Open(b.Context(), memstore.New(), "", ext(func(b *session.Builder) error {
			b.AddModel("m", Script())
			return nil
		}))
		if err != nil {
			b.Fatal(err)
		}
		for i := range writes {
			data := fmt.Appendf(nil, `{"set":{"k%d":{"v":%d,"blob":"0123456789012345678901234567890123456789"}}}`, i%50, i)
			if err := sess.Do(b.Context(), session.AppendCustom{Type: codemode.StoreCustomType, Data: data}); err != nil {
				b.Fatal(err)
			}
		}
		st := sess.State()
		b.Run(fmt.Sprintf("writes=%d", writes), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = codemode.StoredValues(st)
			}
		})
	}
}
