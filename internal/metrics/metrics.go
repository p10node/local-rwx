package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	Volumes          = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "local_rwx_volumes", Help: "Current local-rwx volumes by controller state."}, []string{"state"})
	ProvisionLatency = prometheus.NewHistogram(prometheus.HistogramOpts{Name: "local_rwx_provision_duration_seconds", Help: "PVC provisioning latency in seconds.", Buckets: prometheus.DefBuckets})
	DeleteLatency    = prometheus.NewHistogram(prometheus.HistogramOpts{Name: "local_rwx_delete_duration_seconds", Help: "PV backing-data deletion or archive latency in seconds.", Buckets: prometheus.DefBuckets})
	ReconcileErrors  = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "local_rwx_reconcile_errors_total", Help: "Controller errors by operation."}, []string{"operation"})

	statesMu sync.Mutex
	states   = map[string]string{}
)

func init() {
	prometheus.MustRegister(Volumes, ProvisionLatency, DeleteLatency, ReconcileErrors)
}

func SetVolumeState(name, state string) {
	statesMu.Lock()
	defer statesMu.Unlock()
	if previous, found := states[name]; found {
		if previous == state {
			return
		}
		Volumes.WithLabelValues(previous).Dec()
	}
	states[name] = state
	Volumes.WithLabelValues(state).Inc()
}

func ForgetVolume(name string) {
	statesMu.Lock()
	defer statesMu.Unlock()
	if previous, found := states[name]; found {
		Volumes.WithLabelValues(previous).Dec()
		delete(states, name)
	}
}

// ReplaceVolumeStates atomically rebuilds the process-local gauge after a
// controller restart from the authoritative PV inventory.
func ReplaceVolumeStates(next map[string]string) {
	statesMu.Lock()
	defer statesMu.Unlock()
	Volumes.Reset()
	states = make(map[string]string, len(next))
	for name, state := range next {
		states[name] = state
		Volumes.WithLabelValues(state).Inc()
	}
}

func ResetForTest() {
	ReplaceVolumeStates(map[string]string{})
}
