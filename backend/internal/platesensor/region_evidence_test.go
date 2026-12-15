package platesensor

import "testing"

func TestSummedRegionNeedsMarginOverRunnerUp(t *testing.T) {
	var sum map[string]float64
	addRegionEvidence(&sum, map[string]float64{"品川": 9, "足立": 2})
	if got := summedRegion(sum); got != "" {
		t.Fatalf("one frame filled %q", got)
	}
	addRegionEvidence(&sum, map[string]float64{"品川": 8})
	if got := summedRegion(sum); got != "品川" {
		t.Fatalf("got %q, want 品川", got)
	}
	addRegionEvidence(&sum, map[string]float64{"足立": 10})
	if got := summedRegion(sum); got != "" {
		t.Fatalf("contested evidence filled %q", got)
	}
}

func TestSummedRegionCountsUnlistedAsZero(t *testing.T) {
	if got := summedRegion(map[string]float64{"品川": regionEvidenceMargin}); got != "品川" {
		t.Fatalf("got %q", got)
	}
	if got := summedRegion(nil); got != "" {
		t.Fatalf("got %q", got)
	}
}
