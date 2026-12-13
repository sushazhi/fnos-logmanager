package services

import (
	"context"
	"testing"
)

func TestWSConnCountRejectDoesNotLeakSlot(t *testing.T) {
	tracker := newWSConnCount(1)
	if !tracker.inc("192.0.2.1") {
		t.Fatal("first connection should be accepted")
	}
	if tracker.inc("192.0.2.1") {
		t.Fatal("connection over limit should be rejected")
	}
	tracker.dec("192.0.2.1")
	if !tracker.inc("192.0.2.1") {
		t.Fatal("rejected connection must not leave a leaked slot")
	}
	tracker.dec("192.0.2.1")
}

func TestWSConnCountIsPerIP(t *testing.T) {
	tracker := newWSConnCount(1)
	if !tracker.inc("192.0.2.1") || !tracker.inc("192.0.2.2") {
		t.Fatal("different IPs should have independent limits")
	}
}

func TestStopDockerStreamProcessDoesNotCancelWebSocket(t *testing.T) {
	connectionCancel := make(chan struct{})
	processCtx, processCancel := context.WithCancel(context.Background())
	client := &dockerStreamClient{
		cancel:        connectionCancel,
		processCancel: processCancel,
	}
	client.processGeneration = 7

	stopDockerStreamProcess(client)

	select {
	case <-processCtx.Done():
	default:
		t.Fatal("stopping a subscription must cancel its process context")
	}
	select {
	case <-connectionCancel:
		t.Fatal("stopping a subscription must not cancel the WebSocket connection")
	default:
	}
	if client.processCancel != nil || client.dockerProcess != nil {
		t.Fatal("stopped process references must be cleared")
	}
	if client.processGeneration != 8 {
		t.Fatalf("process generation = %d, want 8", client.processGeneration)
	}
}
