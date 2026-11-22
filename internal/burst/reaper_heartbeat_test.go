package burst

import (
	"context"
	"testing"
)

// AA09: the reaper's heartbeat fires after a clean, non-dry pass only.
func TestReaperHeartbeatOnlyWithoutErrors(t *testing.T) {
	rp, prov, _, _, _ := reaperRig(nil)
	var beats []string
	rp.Heartbeat = func(w string) { beats = append(beats, w) }

	if rep := rp.Pass(context.Background(), true, false); len(rep.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", rep.Errors)
	}
	if len(beats) != 1 || beats[0] != "burst_reaper" {
		t.Fatalf("beats = %v, want [burst_reaper]", beats)
	}

	prov.listErr = ErrDenied
	if rep := rp.Pass(context.Background(), false, false); len(rep.Errors) == 0 {
		t.Fatal("error expected")
	}
	if len(beats) != 1 {
		t.Fatalf("a pass with errors must not beat: %v", beats)
	}

	prov.listErr = nil
	rp.Pass(context.Background(), false, true) // dry run
	if len(beats) != 1 {
		t.Fatalf("a dry pass must not beat: %v", beats)
	}

	rp.Heartbeat = nil
	rp.Pass(context.Background(), false, false) // nil heartbeat never panics
}
