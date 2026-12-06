package app

import (
	"sync"
	"testing"
)

func TestConversationChangesAreScopedAndCoalesced(t *testing.T) {
	changes := NewConversationChanges()
	first, unsubscribe, err := changes.Subscribe("u1234567", "c1234567")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	same, unsubscribeSame, err := changes.Subscribe("u1234567", "c1234567")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribeSame()
	otherConversation, unsubscribeConversation, err := changes.Subscribe("u1234567", "c7654321")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribeConversation()
	otherOwner, unsubscribeOwner, err := changes.Subscribe("u7654321", "c1234567")
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribeOwner()

	changes.Notify("u1234567", "c1234567")
	changes.Notify("u1234567", "c1234567")
	for _, subscriber := range []<-chan struct{}{first, same} {
		select {
		case <-subscriber:
		default:
			t.Fatal("authorized subscriber missed the change")
		}
		select {
		case <-subscriber:
			t.Fatal("repeated hints were not coalesced")
		default:
		}
	}
	for _, subscriber := range []<-chan struct{}{otherConversation, otherOwner} {
		select {
		case <-subscriber:
			t.Fatal("change leaked to another conversation or owner")
		default:
		}
	}
	unsubscribe()
	changes.Notify("u1234567", "c1234567")
	select {
	case <-first:
		t.Fatal("unsubscribed listener received a change")
	default:
	}
}

func TestConversationChangesConcurrentUnsubscribe(t *testing.T) {
	changes := NewConversationChanges()
	_, unsubscribe, err := changes.Subscribe("u1234567", "c1234567")
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for i := 0; i < 50; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			changes.Notify("u1234567", "c1234567")
			unsubscribe()
		}()
	}
	group.Wait()
}

func TestConversationChangesLimitAndReleaseAccountCapacity(t *testing.T) {
	changes := NewConversationChanges()
	var unsubscribes []func()
	for i := 0; i < HubMaxConnectionsPerAccount; i++ {
		_, unsubscribe, err := changes.Subscribe("u1234567", "c1234567")
		if err != nil {
			t.Fatal(err)
		}
		unsubscribes = append(unsubscribes, unsubscribe)
	}
	defer func() {
		for _, unsubscribe := range unsubscribes {
			unsubscribe()
		}
	}()
	if _, _, err := changes.Subscribe("u1234567", "c7654321"); err == nil {
		t.Fatal("account stream limit was not enforced")
	}
	unsubscribes[0]()
	_, unsubscribe, err := changes.Subscribe("u1234567", "c7654321")
	if err != nil {
		t.Fatalf("closed stream did not release its account capacity: %v", err)
	}
	unsubscribe()
}
