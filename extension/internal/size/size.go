// Package size formats byte counts for the messages local tools show the
// model, so every tool states its limits the same way.
package size

import "fmt"

// Format renders n bytes in binary units with one decimal: 512B, 1.5KB, 2.0MB.
func Format(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	}
	return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
}
