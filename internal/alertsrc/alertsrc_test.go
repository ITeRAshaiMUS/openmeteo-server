package alertsrc

import (
	"testing"

	"openmeteo-server/internal/readstore"
)

type remoteFake struct{ readstore.AlertReader }

func TestFor(t *testing.T) {
	if _, ok := For(nil).(*readstore.Store); !ok {
		t.Fatalf("default: %T", For(nil))
	}
	r := &remoteFake{}
	Set(r)
	defer Set(nil)
	if For(nil) != readstore.AlertReader(r) {
		t.Fatalf("set: %T", For(nil))
	}
	Set(nil)
	if _, ok := For(nil).(*readstore.Store); !ok {
		t.Fatalf("reset: %T", For(nil))
	}
}
