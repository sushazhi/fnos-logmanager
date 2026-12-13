package services

import "testing"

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
