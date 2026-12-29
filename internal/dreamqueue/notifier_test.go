package dreamqueue

import (
	"testing"
	"time"
)

func TestStatusChangesCoalesceAndUnsubscribe(t *testing.T) {
	var changes statusChanges
	status, cancel := changes.subscribe()
	changes.publish()
	changes.publish()

	select {
	case <-status:
	default:
		t.Fatal("published change was not delivered")
	}
	if len(status) != 0 {
		t.Fatal("multiple publishes were not coalesced into one pending refresh")
	}

	cancel()
	cancel()
	changes.publish()
	if len(status) != 0 {
		t.Fatal("cancelled subscriber received a change")
	}
}

func TestStatusChangesNeverWaitForASlowSubscriber(t *testing.T) {
	var changes statusChanges
	status, cancel := changes.subscribe()
	defer cancel()
	changes.publish() // fill the one-slot buffer

	done := make(chan struct{})
	go func() {
		changes.publish()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a full subscriber buffer blocked the publisher")
	}
	if len(status) != 1 {
		t.Fatal("the pending invalidation was lost")
	}
}
