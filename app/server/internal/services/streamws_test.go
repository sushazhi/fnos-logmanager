package services

import (
	"context"
	"sync"
	"os"
	"path/filepath"

	"github.com/sushazhi/fnos-logmanager/internal/config"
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

func TestNotifySubscriptionsAndQueueAreConcurrencySafe(t *testing.T) {
	hub := NewNotifyHub()
	client := &NotifyClient{subscriptions: make(map[string]bool), send: make(chan []byte, 64)}
	hub.clients[nil] = client
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				client.setSubscription("monitor", j%2 == 0)
				_ = client.subscribed("monitor")
				_ = client.subscriptionSnapshot()
				hub.Broadcast("monitor", map[string]int{"n": j})
				_ = hub.GetNotifyHubStats()
			}
		}()
	}
	wg.Wait()
	client.closeSend()
	client.queueMessage([]byte("after-close"))
}

func TestLogFileOperationsRejectSymlinkLeaf(t *testing.T) {
	root := t.TempDir()
	logDir := filepath.Join(root, "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil { t.Fatal(err) }
	outside := filepath.Join(root, "outside.log")
	if err := os.WriteFile(outside, []byte("must survive"), 0600); err != nil { t.Fatal(err) }
	link := filepath.Join(logDir, "linked.log")
	if err := os.Symlink(outside, link); err != nil { t.Skipf("symlink unavailable: %v", err) }
	cfg := config.Get()
	oldDirs := cfg.LogDirs
	cfg.LogDirs = []string{logDir}
	defer func() { cfg.LogDirs = oldDirs }()
	if err := TruncateLogFile(link, ""); err == nil { t.Fatal("truncate must reject symlink leaf") }
	if err := DeleteLogFile(link, ""); err == nil { t.Fatal("delete must reject symlink leaf") }
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != "must survive" { t.Fatalf("outside target changed: %q, %v", data, err) }
}
