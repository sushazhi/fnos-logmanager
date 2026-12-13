package services

import (
	"sync"
	"testing"

	"github.com/gorilla/websocket"
)

func TestNotifyClientSubscriptionStateConcurrent(t *testing.T) {
	hub := NewNotifyHub()
	conn := &websocket.Conn{}
	client := &NotifyClient{
		hub:           hub,
		ws:            conn,
		subscriptions: make(map[string]bool),
		send:          make(chan []byte, 32),
	}
	hub.clients[conn] = client

	const workers = 12
	const iterations = 1000
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				channel := []string{"monitor", "history", "rules"}[(worker+i)%3]
				client.setSubscription(channel, i%2 == 0)
				_ = client.subscribed(channel)
				_ = client.subscriptionSnapshot()
				_ = hub.GetNotifyHubStats()
				hub.Broadcast(channel, i)
			}
		}(worker)
	}
	wg.Wait()
	hub.CloseAll()
}

func TestNotifyClientQueueCloseConcurrent(t *testing.T) {
	client := &NotifyClient{send: make(chan []byte, 8)}
	const workers = 12
	const iterations = 1000
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		client.closeSend()
	}()

	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				client.queueMessage([]byte{byte(worker), byte(i)})
			}
		}(worker)
	}
	wg.Wait()

	// closeSend is idempotent and queueMessage must remain safe after closure.
	client.closeSend()
	client.queueMessage([]byte("after-close"))
	for range client.send {
	}
}
