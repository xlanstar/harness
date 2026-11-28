package size_test

import (
	"testing"

	"github.com/futurenestit/harness/extension/internal/size"
)

func TestFormat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    int
		expected string
	}{
		{name: "zero", input: 0, expected: "0B"},
		{name: "below a kilobyte", input: 1023, expected: "1023B"},
		{name: "one kilobyte", input: 1024, expected: "1.0KB"},
		{name: "fractional kilobytes", input: 50 * 1024 / 4 * 3, expected: "37.5KB"},
		{name: "one megabyte", input: 1024 * 1024, expected: "1.0MB"},
		{name: "fractional megabytes", input: 5 * 1024 * 1024 / 2, expected: "2.5MB"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := size.Format(tt.input); got != tt.expected {
				t.Errorf("Format(%d) = %q, expected %q", tt.input, got, tt.expected)
			}
		})
	}
}
