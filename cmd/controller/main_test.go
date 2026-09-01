package main

import (
	"net/http"
	"testing"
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
