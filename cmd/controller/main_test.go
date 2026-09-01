package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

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
