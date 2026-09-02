package main

import (
	"context"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestStorageControllersRunOnlyInsideLeaderOwnedRunnable(t *testing.T) {
	steps := []string{}
	gcStarted := make(chan struct{})
	work := &leaderOwnedControllers{
		recover:         func(context.Context) error { steps = append(steps, "recover"); return nil },
		reconcileImages: func(context.Context) error { steps = append(steps, "upgrade"); return nil },
		runGC:           func(context.Context) { close(gcStarted) },
		runProvisioner:  func(context.Context) { steps = append(steps, "provisioner") },
	}
	if !work.NeedLeaderElection() {
		t.Fatal("storage mutation runnable does not require controller-runtime leadership")
	}
	if err := work.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gcStarted:
	case <-time.After(time.Second):
		t.Fatal("leader-owned GC did not start")
	}
	if want := []string{"recover", "upgrade", "provisioner"}; !reflect.DeepEqual(steps, want) {
		t.Fatalf("leader steps=%v, want %v", steps, want)
	}
}

func TestProvisionerReadinessRequiresActiveLeader(t *testing.T) {
	request := &http.Request{}
	if err := provisionerReadiness(func() bool { return false }, func() bool { return true })(request); err == nil {
		t.Fatal("standby provisioner reported Ready")
	}
	if err := provisionerReadiness(func() bool { return true }, func() bool { return false })(request); err == nil {
		t.Fatal("provisioner with unsynchronized informer caches reported Ready")
	}
	if err := provisionerReadiness(func() bool { return true }, func() bool { return true })(request); err != nil {
		t.Fatalf("active provisioner not Ready: %v", err)
	}
}

type countingGC struct{ calls atomic.Int32 }

func (g *countingGC) GarbageCollectShared(context.Context, time.Duration, time.Time) error {
	g.calls.Add(1)
	return nil
}

func TestSharedServerGCIsWiredAndRunsImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	collector := &countingGC{}
	done := make(chan struct{})
	go func() {
		runSharedServerGC(ctx, time.Hour, 10*time.Minute, collector, time.Now, func(error) {})
		close(done)
	}()
	deadline := time.Now().Add(time.Second)
	for collector.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if collector.calls.Load() != 1 {
		t.Fatalf("GC calls=%d, want immediate controller scan", collector.calls.Load())
	}
}

func TestSharedServerGCRejectsNonPositiveConfiguration(t *testing.T) {
	if validateGCDurations(0, time.Minute) == nil || validateGCDurations(time.Minute, 0) == nil {
		t.Fatal("accepted non-positive shared server GC duration")
	}
}

func TestValidateKubernetesVersionEnforcesMinimum(t *testing.T) {
	if err := validateKubernetesVersion("v1.35.0"); err != nil {
		t.Fatalf("minimum supported version rejected: %v", err)
	}
	if err := validateKubernetesVersion("v1.37.2"); err != nil {
		t.Fatalf("newer supported version rejected: %v", err)
	}
	for _, value := range []string{"v1.34.9", "not-a-version"} {
		if err := validateKubernetesVersion(value); err == nil {
			t.Fatalf("unsupported Kubernetes version %q accepted", value)
		}
	}
}
