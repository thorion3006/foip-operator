package health

import (
	"testing"
	"time"

	"github.com/thorion3006/foip-operator/internal/engine"
)

func TestHysteresis(t *testing.T) {
	tr := NewTracker()
	th := Thresholds{Success: 2, Failure: 3}
	now := time.Now()
	steps := []struct {
		ok   bool
		want engine.Verdict
	}{
		{true, engine.Unknown}, {true, engine.Healthy},
		{false, engine.Healthy}, {false, engine.Healthy}, {true, engine.Healthy}, // a blip resets
		{false, engine.Healthy}, {false, engine.Healthy}, {false, engine.Failed},
		{true, engine.Failed}, {true, engine.Healthy},
	}
	for i, s := range steps {
		tr.RecordNode("a", "n", s.ok, "down", th, now)
		if v, _ := tr.NodeVerdict("a", "n"); v != s.want {
			t.Fatalf("step %d: verdict %s, want %s", i, v, s.want)
		}
	}
}

func TestTrafficUnknownUntilVerdict(t *testing.T) {
	tr := NewTracker()
	if ok, _ := tr.TrafficOK("a"); ok != nil {
		t.Fatal("expected no verdict")
	}
	tr.RecordTraffic("a", false, "timeout", Thresholds{Success: 1, Failure: 1}, time.Now())
	if ok, r := tr.TrafficOK("a"); ok == nil || *ok || r != "timeout" {
		t.Fatalf("ok=%v reason=%q", ok, r)
	}
	tr.ResetTraffic("a")
	if ok, _ := tr.TrafficOK("a"); ok != nil {
		t.Fatal("reset must clear the verdict")
	}
}
