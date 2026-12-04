package openaiwire

import "testing"

// BenchmarkSanitizeID sanitizes a Responses API call ID, which needs no
// change, as each request does for every call of its history.
func BenchmarkSanitizeID(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = SanitizeID("call_8KmZ2c4XoQe7Vh1Rk0pLs3Tn")
	}
}
