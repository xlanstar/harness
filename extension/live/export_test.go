package live

import (
	"time"

	"github.com/futurenestit/harness/agent"
)

// Observer returns the observer Install registers, timing with after.
func Observer(b *Bridge, after func(time.Duration, func()) func() bool) agent.Observer {
	return b.observer(after)
}
