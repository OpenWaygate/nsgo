//go:build ios

package ios

import (
	"errors"
	"testing"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/engine"
)

var (
	_ engine.EngineBinder             = (*surface)(nil)
	_ engine.BarrierReporter          = (*surface)(nil)
	_ engine.SequencedMounter         = (*surface)(nil)
	_ engine.SequencedFallibleMounter = (*surface)(nil)
)

func TestIOSBarrierCapabilitiesAndLostSurfaceMountErr(t *testing.T) {
	s := &surface{tree: 2}
	caps := s.BarrierCapabilities()
	if !caps.Applied || !caps.Presented {
		t.Fatalf("BarrierCapabilities() = %+v, want Applied=true Presented=true", caps)
	}

	s.surfaceLost.Store(true)
	err := s.MountCommitErr(1, &driver.MountBatch{})
	sf, ok := errors.AsType[*engine.SurfaceFault](err)
	if !ok || sf.Surface != 2 {
		t.Fatalf("MountCommitErr on lost secondary scene = %v, want *engine.SurfaceFault for surface 2", err)
	}
	if !sf.RecoverableSurface() {
		t.Fatal("SurfaceFault must be recoverable")
	}

	destroy := &driver.MountBatch{Items: []driver.MountItem{{
		Kind:    driver.ItemWindow,
		Payload: &driver.WindowCommand{Action: driver.WindowDestroy},
	}}}
	if !isWindowDestroyBatch(destroy) {
		t.Fatal("isWindowDestroyBatch did not recognize WindowDestroy")
	}
}
