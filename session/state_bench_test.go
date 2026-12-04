package session_test

import (
	"fmt"
	"testing"

	"github.com/xlanstar/harness/session"
)

// BenchmarkProject folds a Path of tool iterations into State, as every
// Open and Checkout does.
func BenchmarkProject(b *testing.B) {
	for _, steps := range []int{100, 1600} {
		path := toolLoopPath(b, steps)
		defaults := session.Defaults{Model: "main", Tools: []string{"echo"}}
		b.Run(fmt.Sprintf("steps=%d", len(path)), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				session.Project(path, defaults)
			}
		})
	}
}
