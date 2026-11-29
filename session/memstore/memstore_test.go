package memstore_test

import (
	"testing"

	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	"github.com/xlanstar/harness/session/sessiontest"
)

func TestStore(t *testing.T) {
	sessiontest.CheckStore(t, func(*testing.T) session.Store { return memstore.New() })
}
