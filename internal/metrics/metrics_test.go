package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestVolumeStateTracksOneVolumeWithoutDoubleCounting(t *testing.T) {
	ResetForTest()
	SetVolumeState("pv-a", "provisioning")
	SetVolumeState("pv-a", "available")
	SetVolumeState("pv-a", "available")
	if got := testutil.ToFloat64(Volumes.WithLabelValues("available")); got != 1 {
		t.Fatalf("available volumes = %v, want 1", got)
	}
	if got := testutil.ToFloat64(Volumes.WithLabelValues("provisioning")); got != 0 {
		t.Fatalf("provisioning volumes = %v, want 0", got)
	}
	ForgetVolume("pv-a")
	if got := testutil.ToFloat64(Volumes.WithLabelValues("available")); got != 0 {
		t.Fatalf("available volumes after delete = %v, want 0", got)
	}
}
